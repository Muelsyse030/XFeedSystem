package service

import (
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"testing"
	"time"

	"XFeedSystem/internal/model"
	"XFeedSystem/internal/pkg/cursor"
)

func TestFatigue(t *testing.T) {
	if got := fatigue(0, 0); got != 1 {
		t.Fatalf("unseen: %v", got)
	}
	for _, c := range []struct {
		hours          time.Duration
		once, repeated float64
	}{
		{2, .24, .14}, {6, .45, .21}, {12, .67, .30}, {24, .88, .45}, {48, .98, .67}, {96, 1, .88},
	} {
		if got := fatigue(c.hours*time.Hour, 1); math.Abs(got-c.once) >= .01 {
			t.Errorf("%dh, once: %.3f", c.hours, got)
		}
		if got := fatigue(c.hours*time.Hour, 15); math.Abs(got-c.repeated) >= .01 || got != fatigue(c.hours*time.Hour, 4) {
			t.Errorf("%dh, repeated: %.3f", c.hours, got)
		}
	}
	now := time.Now().Truncate(time.Second)
	if exposure := decodeFeedExposure(now.Unix()*16 + 15); !exposure.lastSeen.Equal(now) || exposure.count != 15 {
		t.Fatalf("bad exposure: %+v", exposure)
	}
}

func TestNextSessionCursor(t *testing.T) {
	position := cursor.ForYouCursor{SessionID: "0123456789abcdef", Round: 1}
	for _, c := range []struct {
		count, limit int
		want         string
	}{
		{0, 12, ""}, {12, 12, "u1.new.2.0"}, {13, 12, "u1.0123456789abcdef.1.12"},
	} {
		if got := nextSessionCursor(position, c.count, c.limit); got != c.want {
			t.Errorf("length=%d: got %q, want %q", c.count, got, c.want)
		}
	}
	position.Round = SessionMaxRounds
	if got := nextSessionCursor(position, 12, 12); got != "" {
		t.Fatalf("final round returned %q", got)
	}
}

func TestAnonymousFeedPage(t *testing.T) {
	pool := make([]int64, 24)
	for i := range pool {
		pool[i] = int64(i + 1)
	}
	position := cursor.ForYouCursor{Seed: uint64(5), Round: SessionMaxRounds}
	all, _ := anonymousFeedPage(pool, position, len(pool))
	collected := []int64{}
	for {
		page, next := anonymousFeedPage(pool, position, 6)
		collected = append(collected, page...)
		if next == "" {
			break
		}
		parsed, valid := cursor.ParseForYouCursor(next)
		if !valid || parsed == position {
			t.Fatalf("invalid or repeated cursor %q", next)
		}
		position = parsed
	}
	// An input of -gamma is mapped to zero before the start-sentinel adjustment.
	zeroOutputInput := ^uint64(0x9e3779b97f4a7c15) + 1
	zeroSeed := uint64(5) ^ zeroOutputInput
	if got, _ := anonymousFeedPage(pool, cursor.ForYouCursor{Seed: zeroSeed, Round: SessionMaxRounds}, len(pool)); len(got) != len(pool) {
		t.Fatal("hash zero must not omit a note")
	}
	if !slices.Equal(collected, all) || len(collected) != len(pool) {
		t.Fatalf("paged results %v != full order %v", collected, all)
	}
	position = cursor.ForYouCursor{Seed: 5, Round: 1}
	first, cursorStr := anonymousFeedPage(pool, position, 6)
	position, _ = cursor.ParseForYouCursor(cursorStr)
	remaining, _ := anonymousFeedPage(append(slices.Clone(pool[1:]), 30), position, len(pool))
	for _, id := range remaining {
		if slices.Contains(first, id) || id == 1 {
			t.Fatalf("unexpected ID after pool change: %d", id)
		}
	}
	other, _ := anonymousFeedPage(pool, cursor.ForYouCursor{Seed: 8, Round: 1}, 6)
	if slices.Equal(first, other) {
		t.Fatal("different seeds produced the same first page")
	}
	if _, next := anonymousFeedPage(nil, cursor.ForYouCursor{Round: 1}, 6); next != "" {
		t.Fatal("empty pool must end")
	}
}

func TestDiverseRankMatchesFullScan(t *testing.T) {
	rng := rand.New(rand.NewPCG(17, 42))
	p := DiversityParams{Window: DivWindow, TopicPenalty: DivTopicPenalty, TypePenalty: DivTypePenalty, CurrentUserID: 1}
	for trial := 0; trial < 80; trial++ {
		items := randomFeedItems(rng, 70, 12)
		got := diverseRank(items, p)
		want := diverseRankFullScan(slices.Clone(items), p)
		if !slices.EqualFunc(got, want, func(a, b scoredFeedItem) bool { return a.ID == b.ID }) {
			t.Fatalf("trial %d: early-exit ranking differed from full scan", trial)
		}
	}
	sameAuthor := randomFeedItems(rng, 20, 1)
	p.CurrentUserID = 2
	if !slices.EqualFunc(diverseRank(sameAuthor, p), sameAuthor, func(a, b scoredFeedItem) bool { return a.ID == b.ID }) {
		t.Fatal("fallback should preserve score order for a single author")
	}
}

func TestExploreSlots(t *testing.T) {
	rng := rand.New(rand.NewPCG(33, 44))
	ranked := make([]scoredFeedItem, 100)
	for i := range ranked {
		ranked[i] = scoredFeedItem{ID: int64(i + 1), AuthorID: int64(i%13 + 1)}
	}
	original := slices.Clone(ranked)
	seen := map[int64]int64{60: 1, 61: 1}
	insertExploreSlots(ranked, seen, 0, rng)
	if id := ranked[ExploreSlot].ID; id < ExploreMinRank || seen[id] != 0 {
		t.Fatalf("ineligible first exploration result: %d", id)
	}
	for i, item := range ranked {
		for _, preceding := range ranked[max(0, i-DivWindow+1):i] {
			if preceding.AuthorID == item.AuthorID {
				t.Fatalf("exploration introduced neighboring author %d", item.AuthorID)
			}
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].ID < ranked[j].ID })
	if !slices.EqualFunc(ranked, original, func(a, b scoredFeedItem) bool { return a.ID == b.ID }) {
		t.Fatal("exploration lost or duplicated a note")
	}
}

func TestNewNoteBoostAtThirtyHours(t *testing.T) {
	note := &model.Note{PublishedAt: time.Now().Add(-30 * time.Hour)}
	now := note.PublishedAt.Add(30 * time.Hour)
	initial := baseScore(note, now, nil)
	if next := baseScore(note, now.Add(time.Hour), nil); initial <= 0 || next >= initial {
		t.Fatalf("boost did not decay: %v -> %v", initial, next)
	}
}

func TestQualityBoostFactor(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{"negative clamped", -10, 0.5},
		{"zero", 0, 0.5},
		{"default 50", 50, 1.0},
		{"max 100", 100, 1.5},
		{"above 100 clamped", 150, 1.5},
		{"nan fallback", math.NaN(), 1.0},
	}
	for _, tc := range cases {
		if got := qualityBoostFactor(tc.in); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("%s: qualityBoostFactor(%v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestBaseScoreAIQualityColdStart(t *testing.T) {
	publishedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := publishedAt.Add(1 * time.Hour)

	low := baseScore(&model.Note{PublishedAt: publishedAt, AIQualityScore: 10}, now, nil)
	mid := baseScore(&model.Note{PublishedAt: publishedAt, AIQualityScore: 50}, now, nil)
	high := baseScore(&model.Note{PublishedAt: publishedAt, AIQualityScore: 90}, now, nil)
	if !(high > mid && mid > low && low > 0) {
		t.Fatalf("expected high > mid > low > 0, got high=%v mid=%v low=%v", high, mid, low)
	}

	// 默认 50 分与原保底公式保持一致
	wantMid := NewNoteBoost * (1 - 1.0/NewNoteBoostHours)
	if math.Abs(mid-wantMid) > 1e-9 {
		t.Fatalf("mid score = %v, want %v", mid, wantMid)
	}

	// 超过 48h 后冷启动加权归零
	afterCutoff := publishedAt.Add(NewNoteBoostHours * time.Hour)
	if s := baseScore(&model.Note{PublishedAt: publishedAt, AIQualityScore: 95}, afterCutoff, nil); s != 0 {
		t.Fatalf("score after cutoff = %v, want 0", s)
	}
}

func randomFeedItems(rng *rand.Rand, size, authors int) []scoredFeedItem {
	items := make([]scoredFeedItem, size)
	for i := range items {
		items[i] = scoredFeedItem{ID: int64(i + 1), Score: float64(rng.IntN(13) - 3), AuthorID: int64(rng.IntN(authors) + 1), Type: int8(rng.IntN(3) + 1), Topics: []int64{int64(rng.IntN(4) + 1)}}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Score > items[j].Score })
	return items
}

func diverseRankFullScan(items []scoredFeedItem, p DiversityParams) []scoredFeedItem {
	out := make([]scoredFeedItem, 0, len(items))
	for len(items) > 0 {
		best := -1
		bestScore := 0.0
		for i, item := range items {
			var typeMatches int
			topicMatches := make(map[int64]int)
			blocked := false
			for _, previous := range out[max(0, len(out)-p.Window+1):] {
				blocked = blocked || item.AuthorID == previous.AuthorID && item.AuthorID != p.CurrentUserID
				if item.Type == previous.Type {
					typeMatches++
				}
				for _, topic := range previous.Topics {
					topicMatches[topic]++
				}
			}
			if blocked {
				continue
			}
			score := item.Score * powf(p.TypePenalty, typeMatches)
			for _, topic := range item.Topics {
				score *= powf(p.TopicPenalty, topicMatches[topic])
			}
			if best < 0 || score > bestScore {
				best, bestScore = i, score
			}
		}
		if best < 0 {
			best = 0
		}
		out = append(out, items[best])
		items = slices.Delete(items, best, best+1)
	}
	return out
}
