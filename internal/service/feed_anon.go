package service

import (
	"context"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"XFeedSystem/internal/cache"
	"XFeedSystem/internal/pkg/cursor"
)

type anonFeedPool struct {
	mu        sync.Mutex
	ids       []int64
	expiresAt time.Time
}

func (s *FeedService) anonymousFeedPool(ctx context.Context) ([]int64, error) {
	s.anonPool.mu.Lock()
	defer s.anonPool.mu.Unlock()
	if time.Now().Before(s.anonPool.expiresAt) {
		return s.anonPool.ids, nil
	}
	candidates, err := s.loadFeedCandidates(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(candidates))
	for _, item := range candidates {
		ids = append(ids, item.ID)
	}
	s.anonPool.ids = ids
	s.anonPool.expiresAt = time.Now().Add(PoolLocalCacheTTL)
	return ids, nil
}

func splitmix64(value uint64) uint64 {
	value += 0x9e3779b97f4a7c15
	value = (value ^ (value >> 30)) * 0xbf58476d1ce4e5b9
	value = (value ^ (value >> 27)) * 0x94d049bb133111eb
	return value ^ (value >> 31)
}

func newAnonFeedCursor(now time.Time) cursor.ForYouCursor {
	bucket := uint64(now.Unix()/int64(AnonSeedRotate.Seconds())) * AnonSeedBuckets
	return cursor.ForYouCursor{Seed: splitmix64(bucket + uint64(rand.IntN(AnonSeedBuckets))), Round: 1}
}

func anonymousFeedPage(pool []int64, position cursor.ForYouCursor, limit int) ([]int64, string) {
	type rankedID struct {
		hash uint64
		id   int64
	}
	ranked := make([]rankedID, 0, len(pool))
	for _, id := range pool {
		hash := splitmix64(position.Seed ^ uint64(id))
		if hash == 0 {
			// Reserve zero for the start cursor. ID zero is outside the pool.
			hash = splitmix64(position.Seed)
		}
		if hash > position.After {
			ranked = append(ranked, rankedID{hash, id})
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].hash < ranked[j].hash })
	count := min(limit, len(ranked))
	ids := make([]int64, 0, count)
	for _, item := range ranked[:count] {
		ids = append(ids, item.id)
	}
	if count < len(ranked) {
		position.After = ranked[count-1].hash
	} else if len(pool) > 0 && position.Round < SessionMaxRounds {
		position.Round++
		position.Seed = splitmix64(position.Seed ^ uint64(position.Round))
		position.After = 0
	} else {
		return ids, ""
	}
	return ids, cursor.EncodeForYouCursor(position)
}

func (s *FeedService) listForYouAnon(ctx context.Context, position cursor.ForYouCursor, limit int) (*FeedListResponse, error) {
	key := cache.FeedAnonPageKey(position.Seed, position.Round, position.After, limit)
	var response FeedListResponse
	if err := s.cache.GetJSON(ctx, key, &response); err == nil {
		if s.stats != nil {
			s.stats.RecordImpressions(ctx, feedResponseIDs(&response))
		}
		return &response, nil
	}
	pool, err := s.anonymousFeedPool(ctx)
	if err != nil {
		return nil, err
	}
	ids, next := anonymousFeedPage(pool, position, limit)
	page, err := s.hydrateForYou(ctx, ids, 0)
	if err != nil {
		return nil, err
	}
	page.NextCursor = next
	_ = s.cache.SetJSON(ctx, key, page, AnonPageCacheTTL)
	if s.stats != nil {
		s.stats.RecordImpressions(ctx, feedResponseIDs(page))
	}
	return page, nil
}
