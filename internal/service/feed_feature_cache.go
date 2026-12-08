package service

import (
	"context"
	"sync"
	"time"
)

type feedNoteFeature struct {
	authorID  int64
	noteType  int8
	topics    []int64
	expiresAt time.Time
}

type feedFeatureCache struct {
	mu        sync.RWMutex
	entries   map[int64]feedNoteFeature
	nextSweep time.Time
}

func (s *FeedService) getFeedNoteFeatures(ctx context.Context, candidates []scoredFeedItem) (map[int64]feedNoteFeature, error) {
	now := time.Now()
	features := make(map[int64]feedNoteFeature, len(candidates))
	var misses []int64
	s.features.mu.RLock()
	for _, candidate := range candidates {
		if feature := s.features.entries[candidate.ID]; now.Before(feature.expiresAt) {
			features[candidate.ID] = feature
		} else {
			misses = append(misses, candidate.ID)
		}
	}
	s.features.mu.RUnlock()
	if len(misses) == 0 {
		return features, nil
	}

	authors, err := s.repo.GetNoteAuthorIDs(ctx, misses)
	if err != nil {
		return nil, err
	}
	types, err := s.repo.GetNoteTypes(ctx, misses)
	if err != nil {
		return nil, err
	}
	topics, err := s.repo.ListTopicIDsByNoteIDs(ctx, misses)
	if err != nil {
		return nil, err
	}

	s.features.mu.Lock()
	defer s.features.mu.Unlock()
	if s.features.entries == nil {
		s.features.entries = make(map[int64]feedNoteFeature, len(misses))
	}
	now = time.Now()
	if !now.Before(s.features.nextSweep) {
		for id, feature := range s.features.entries {
			if !now.Before(feature.expiresAt) {
				delete(s.features.entries, id)
			}
		}
		s.features.nextSweep = now.Add(FeatureCacheTTL)
	}
	for _, id := range misses {
		authorID, exists := authors[id]
		if !exists {
			continue
		}
		feature := feedNoteFeature{authorID, types[id], topics[id], now.Add(FeatureCacheTTL)}
		s.features.entries[id] = feature
		features[id] = feature
	}
	return features, nil
}
