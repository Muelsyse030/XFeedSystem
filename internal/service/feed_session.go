package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	randv2 "math/rand/v2"
	"sort"
	"strconv"
	"time"

	"XFeedSystem/internal/cache"
	"XFeedSystem/internal/model"
	"XFeedSystem/internal/pkg/cursor"
)

func (s *FeedService) ListForYou(ctx context.Context, cursorStr string, limit int, userID int64) (*FeedListResponse, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	position, valid := cursor.ParseForYouCursor(cursorStr)
	if !ForYouV2Enabled() {
		if valid {
			cursorStr = ""
		}
		return s.listForYouLegacy(ctx, cursorStr, limit, userID)
	}
	if userID <= 0 {
		if !valid || position.SessionID != "" || position.Round > SessionMaxRounds {
			position = newAnonFeedCursor(time.Now())
		}
		return s.listForYouAnon(ctx, position, limit)
	}
	if !valid || position.SessionID == "" || position.Round > SessionMaxRounds || position.Offset >= FeedCandidateLimit {
		position = cursor.ForYouCursor{Round: 1}
	}
	return s.listForYouSession(ctx, userID, position, limit)
}

func (s *FeedService) loadFeedCandidates(ctx context.Context) ([]scoredFeedItem, error) {
	key := cache.FeedEngineKey(0)
	if err := s.ensureFeedEngine(ctx, key); err != nil {
		return nil, err
	}
	entries, err := s.cache.ZRevRangeByScore(ctx, key, "+inf", "-inf", 0, FeedCandidateLimit)
	if err != nil {
		return nil, err
	}
	candidates := make([]scoredFeedItem, 0, len(entries))
	for _, entry := range entries {
		member, ok := entry.Member.(string)
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(member, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		score, _ := unfoldScore(int64(entry.Score))
		candidates = append(candidates, scoredFeedItem{ID: id, Score: score, BaseScore: score})
	}
	return candidates, nil
}

func (s *FeedService) listForYouSession(ctx context.Context, userID int64, position cursor.ForYouCursor, limit int) (*FeedListResponse, error) {
	reuse := position.SessionID == ""
	var reuseWindow time.Duration
	if reuse || (position.SessionID == "new" && position.Round == 1) {
		reuseWindow = SessionReuseWindow
	}
	if reuse {
		latest, err := s.cache.Get(ctx, cache.FeedSessionLastKey(userID))
		if err != nil && !errors.Is(err, cache.ErrRedisMiss) {
			return nil, err
		}
		position.SessionID = latest
	}

	var ids []int64
	var total int
	var err error
	if position.SessionID != "" && position.SessionID != "new" {
		ids, total, err = s.cache.GetFeedSessionRange(ctx, userID, position.SessionID, position.Offset, limit, SessionTTL)
		if err != nil && !errors.Is(err, cache.ErrRedisMiss) {
			return nil, err
		}
	}
	if position.SessionID == "" || position.SessionID == "new" || errors.Is(err, cache.ErrRedisMiss) || (position.Offset > 0 && position.Offset >= total) {
		position.Offset = 0
		if errors.Is(err, cache.ErrRedisMiss) && position.SessionID != "" {
			reuse = false
		}
		position.SessionID, err = s.buildSession(ctx, userID, reuseWindow, reuse)
		if err != nil {
			return nil, err
		}
		ids, total, err = s.cache.GetFeedSessionRange(ctx, userID, position.SessionID, 0, limit, SessionTTL)
		if err != nil {
			return nil, err
		}
	}

	response, err := s.hydrateForYou(ctx, ids, userID)
	if err != nil {
		return nil, err
	}
	response.NextCursor = nextSessionCursor(position, total, limit)
	shown := feedResponseIDs(response)
	if err := s.cache.RecordFeedSeen(ctx, userID, shown, time.Now(), SeenCountResetAfter, SeenMaxSize, SeenTTL); err != nil {
		return nil, err
	}
	if s.stats != nil {
		s.stats.RecordImpressions(ctx, shown)
	}
	return response, nil
}

func nextSessionCursor(position cursor.ForYouCursor, length, limit int) string {
	if length == 0 {
		return ""
	}
	position.Offset += limit
	if position.Offset < length {
		return cursor.EncodeForYouCursor(position)
	}
	if position.Round < SessionMaxRounds {
		return cursor.EncodeForYouCursor(cursor.ForYouCursor{SessionID: "new", Round: position.Round + 1})
	}
	return ""
}

func (s *FeedService) buildSession(ctx context.Context, userID int64, reuseWindow time.Duration, reuse bool) (string, error) {
	candidates, err := s.loadFeedCandidates(ctx)
	if err != nil {
		return "", err
	}
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	sid := hex.EncodeToString(entropy[:])
	rng := randv2.New(randv2.NewPCG(binary.BigEndian.Uint64(entropy[:]), uint64(userID)))
	var ids []int64
	if len(candidates) > 0 {
		ids, err = s.rankSessionCandidates(ctx, userID, candidates, rng)
		if err != nil {
			return "", err
		}
	}
	return s.cache.SetFeedSession(ctx, userID, sid, ids, SessionTTL, reuseWindow, reuse)
}

func (s *FeedService) rankSessionCandidates(ctx context.Context, userID int64, candidates []scoredFeedItem, rng *randv2.Rand) ([]int64, error) {
	features, err := s.getFeedNoteFeatures(ctx, candidates)
	if err != nil {
		return nil, err
	}
	authorIDs := make(map[int64]bool, len(features))
	for _, feature := range features {
		authorIDs[feature.authorID] = true
	}
	blocked, err := s.forYouBlockedAuthors(ctx, userID, authorIDs)
	if err != nil {
		return nil, err
	}

	followingIDs, _ := s.getFollowingIDs(ctx, userID)
	following := make(map[int64]bool, len(followingIDs))
	for _, id := range followingIDs {
		following[id] = true
	}
	followedTopics := make(map[int64]bool)
	for _, id := range s.getFollowedTopicIDs(ctx, userID) {
		followedTopics[id] = true
	}
	typePref := s.getTypePref(ctx, userID)
	hides, err := s.repo.ListFeedHides(ctx, userID)
	if err != nil {
		return nil, err
	}
	hidden := make(map[int64]bool, len(hides))
	hideCounts := make(map[int8]int64)
	for _, hide := range hides {
		hidden[hide.NoteID] = true
		hideCounts[hide.Type]++
	}
	if typePref == nil {
		typePref = make(map[int8]float64, len(hideCounts))
	}
	for noteType, count := range hideCounts {
		typePref[noteType] = max(MinTypePref, typePref[noteType]-float64(count)*HideTypePenalty)
	}
	seen, err := s.cache.GetFeedSeen(ctx, userID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	fresh := make([]scoredFeedItem, 0, len(candidates))
	var cooling []scoredFeedItem
	for _, candidate := range candidates {
		feature, exists := features[candidate.ID]
		if hidden[candidate.ID] || !exists || blocked[feature.authorID] {
			continue
		}
		candidate.AuthorID, candidate.Type, candidate.Topics = feature.authorID, feature.noteType, feature.topics
		exposure := decodeFeedExposure(seen[candidate.ID])
		age := now.Sub(exposure.lastSeen)
		if exposure.count > 0 && age < CooldownWindow {
			cooling = append(cooling, candidate)
			continue
		}
		topicHit := false
		for _, topicID := range candidate.Topics {
			if followedTopics[topicID] {
				topicHit = true
				break
			}
		}
		candidate.Score = personalizedScore(candidate.BaseScore, candidate.AuthorID, candidate.Type, following, typePref, topicHit) *
			fatigue(age, exposure.count) * math.Exp(JitterSigma*rng.NormFloat64())
		fresh = append(fresh, candidate)
	}
	rng.Shuffle(len(fresh), func(i, j int) { fresh[i], fresh[j] = fresh[j], fresh[i] })
	sort.SliceStable(fresh, func(i, j int) bool { return fresh[i].Score > fresh[j].Score })
	sort.SliceStable(cooling, func(i, j int) bool {
		left := seen[cooling[i].ID] / 16
		right := seen[cooling[j].ID] / 16
		if left != right {
			return left < right
		}
		return cooling[i].BaseScore > cooling[j].BaseScore
	})
	fresh = diverseRank(fresh, DiversityParams{Window: DivWindow, TopicPenalty: DivTopicPenalty, TypePenalty: DivTypePenalty, CurrentUserID: userID})
	insertExploreSlots(fresh, seen, userID, rng)
	ids := make([]int64, 0, len(fresh)+len(cooling))
	for _, candidate := range fresh {
		ids = append(ids, candidate.ID)
	}
	for _, candidate := range cooling {
		ids = append(ids, candidate.ID)
	}
	return ids, nil
}

func insertExploreSlots(ranked []scoredFeedItem, seen map[int64]int64, userID int64, rng *randv2.Rand) {
	if len(ranked) < ExploreMinRank {
		return
	}
	eligible := make(map[int64]bool)
	for _, item := range ranked[ExploreMinRank-1:] {
		if _, exposed := seen[item.ID]; !exposed {
			eligible[item.ID] = true
		}
	}
	for slot := ExploreSlot; slot < len(ranked) && len(eligible) > 0; slot += ExploreEvery {
		pick, choices := -1, 0
		for i := slot; i < len(ranked); i++ {
			if !eligible[ranked[i].ID] || !canMoveToExploreSlot(ranked, i, slot, userID) {
				continue
			}
			choices++
			if rng.IntN(choices) == 0 {
				pick = i
			}
		}
		if pick >= 0 {
			item := ranked[pick]
			copy(ranked[slot+1:pick+1], ranked[slot:pick])
			ranked[slot] = item
			delete(eligible, item.ID)
		}
	}
}

func canMoveToExploreSlot(ranked []scoredFeedItem, from, to int, userID int64) bool {
	if from == to {
		return true
	}
	// Only the moved item and pairs crossing the removal can become closer.
	author := ranked[from].AuthorID
	if author != userID {
		for i := max(0, to-DivWindow+1); i < min(len(ranked), to+DivWindow); i++ {
			if i == from {
				continue
			}
			position := i
			if i >= to && i < from {
				position++
			}
			if ranked[i].AuthorID == author && position-to < DivWindow {
				return false
			}
		}
	}
	for left := max(to, from-DivWindow+1); left < from; left++ {
		right := left + DivWindow
		if right < len(ranked) && ranked[left].AuthorID != userID && ranked[left].AuthorID == ranked[right].AuthorID {
			return false
		}
	}
	return true
}

func (s *FeedService) forYouBlockedAuthors(ctx context.Context, userID int64, authors map[int64]bool) (map[int64]bool, error) {
	if userID <= 0 || s.block == nil || len(authors) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(authors))
	for id := range authors {
		ids = append(ids, id)
	}
	blocked, err := s.block.FilterBlockedAuthors(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	blockedSet := make(map[int64]bool, len(blocked))
	for _, id := range blocked {
		blockedSet[id] = true
	}
	return blockedSet, nil
}

func (s *FeedService) hydrateForYou(ctx context.Context, ids []int64, userID int64) (*FeedListResponse, error) {
	notes, err := s.loadNotesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*model.Note, len(notes))
	authors := make(map[int64]bool, len(notes))
	for _, note := range notes {
		byID[note.ID] = note
		authors[note.AuthorID] = true
	}
	blocked, err := s.forYouBlockedAuthors(ctx, userID, authors)
	if err != nil {
		return nil, err
	}
	ordered := make([]*model.Note, 0, len(notes))
	for _, id := range ids {
		if note := byID[id]; note != nil && !blocked[note.AuthorID] {
			ordered = append(ordered, note)
		}
	}
	return s.buildFeedResponse(ctx, ordered)
}

func feedResponseIDs(response *FeedListResponse) []int64 {
	ids := make([]int64, 0, len(response.Items))
	for _, item := range response.Items {
		ids = append(ids, item.ID)
	}
	return ids
}
