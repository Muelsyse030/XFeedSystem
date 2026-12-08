package cache

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

func TestFeedSessionRedis(t *testing.T) {
	addr := os.Getenv("XFEED_V2_TEST_REDIS")
	if addr == "" {
		t.Skip("set XFEED_V2_TEST_REDIS to a disposable Redis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := NewRedisCache(addr, "", 14)
	defer c.Close()
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	userID := time.Now().UnixNano()
	firstID, secondID := "0123456789abcdef", "fedcba9876543210"
	firstKey, secondKey, lastKey := FeedSessionKey(userID, firstID), FeedSessionKey(userID, secondID), FeedSessionLastKey(userID)
	defer c.Delete(ctx, firstKey, secondKey, lastKey, FeedSeenKey(userID))
	ttl := 20 * time.Second
	got, err := c.SetFeedSession(ctx, userID, firstID, []int64{257, 513, 769}, ttl, ttl, true)
	if err != nil || got != firstID {
		t.Fatalf("publish: %q, %v", got, err)
	}
	got, err = c.SetFeedSession(ctx, userID, secondID, []int64{10}, ttl, ttl, true)
	if err != nil || got != firstID {
		t.Fatalf("concurrent publish did not reuse: %q, %v", got, err)
	}
	if err := c.Expire(ctx, firstKey, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	rows, total, err := c.GetFeedSessionRange(ctx, userID, firstID, 1, 1, ttl)
	if err != nil || total != 3 || !slices.Equal(rows, []int64{513}) {
		t.Fatalf("slice: %v, %d, %v", rows, total, err)
	}
	if renewed := c.client.TTL(ctx, firstKey).Val(); renewed <= 3*time.Second {
		t.Fatalf("TTL not renewed: %v", renewed)
	}
	if _, _, err := c.GetFeedSessionRange(ctx, userID+1, firstID, 0, 1, ttl); !errors.Is(err, ErrRedisMiss) {
		t.Fatalf("private snapshot lookup: %v", err)
	}
	if _, err := c.SetFeedSession(ctx, userID, secondID, nil, ttl, 0, false); err != nil {
		t.Fatal(err)
	}
	if rows, n, err := c.GetFeedSessionRange(ctx, userID, secondID, 0, 1, ttl); err != nil || n != 0 || len(rows) != 0 {
		t.Fatalf("empty snapshot reported as a miss: %v, %d, %v", rows, n, err)
	}

	now := time.Now().Truncate(time.Second)
	const reset = 7 * 24 * time.Hour
	record := func(when time.Time, ids ...int64) {
		t.Helper()
		if err := c.RecordFeedSeen(ctx, userID, ids, when, reset, 2, ttl); err != nil {
			t.Fatal(err)
		}
	}
	record(now, 1)
	tick := now.Add(time.Second)
	for i := 0; i < 17; i++ {
		record(tick, 2)
	}
	if err := c.Expire(ctx, FeedSeenKey(userID), 3*time.Second); err != nil {
		t.Fatal(err)
	}
	record(now.Add(2*time.Second), 3)
	scores, err := c.GetFeedSeen(ctx, userID)
	if err != nil || len(scores) != 2 || scores[2] != tick.Unix()*16+15 || scores[3]%16 != 1 {
		t.Fatalf("invalid seen scores: %v, %v", scores, err)
	}
	if renewed := c.client.TTL(ctx, FeedSeenKey(userID)).Val(); renewed <= 3*time.Second {
		t.Fatalf("seen TTL not renewed: %v", renewed)
	}
	record(tick.Add(reset+time.Second), 2)
	scores, err = c.GetFeedSeen(ctx, userID)
	if err != nil || scores[2]%16 != 1 {
		t.Fatalf("seen count not reset: %v, %v", scores, err)
	}
}
