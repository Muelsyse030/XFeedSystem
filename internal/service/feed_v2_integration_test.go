package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"XFeedSystem/internal/cache"
	"XFeedSystem/internal/model"
	"XFeedSystem/internal/pkg/cursor"
	"XFeedSystem/internal/repo"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestForYouV2Integration(t *testing.T) {
	addr, dsn := os.Getenv("XFEED_V2_TEST_REDIS"), os.Getenv("XFEED_V2_TEST_MYSQL_DSN")
	if addr == "" || dsn == "" {
		t.Skip("set XFEED_V2_TEST_REDIS and XFEED_V2_TEST_MYSQL_DSN to a disposable Redis and migrated MySQL")
	}
	t.Setenv("XFEED_FORYOU_V2", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	const redisDB = 15
	rc := cache.NewRedisCache(addr, "", redisDB)
	defer rc.Close()
	if err := rc.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if err := db.WithContext(ctx).Exec(query, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.Topic{}, &model.NoteTopic{}); err != nil {
		t.Fatal(err)
	}
	var existing int64
	if err := db.Model(&model.Note{}).Count(&existing).Error; err != nil || existing != 0 {
		t.Fatalf("integration test requires an empty migrated notes table (rows=%d, err=%v)", existing, err)
	}
	if keys, err := rc.ScanKeys(ctx, "*", 50); err != nil || len(keys) > 0 {
		t.Fatalf("integration test requires an empty Redis DB %d (keys=%d, err=%v)", redisDB, len(keys), err)
	}
	const viewer, other int64 = 77, 78
	exec("INSERT INTO users (id, username, password_hash) VALUES (?, 'feed-v2-viewer', ''), (?, 'feed-v2-other', '')", viewer, other)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		freshRedis := cache.NewRedisCache(addr, "", redisDB)
		defer freshRedis.Close()
		if keys, err := freshRedis.ScanKeys(cleanup, "*", 100); err == nil {
			_ = freshRedis.Delete(cleanup, keys...)
		}
	})
	defer func() {
		db.Exec("DELETE FROM blocks WHERE user_id = ? OR blocked_id = ?", viewer, viewer)
		db.Exec("DELETE FROM feed_hides WHERE user_id = ?", viewer)
		db.Exec("DELETE FROM notes WHERE id BETWEEN 1 AND 100")
		db.Exec("DELETE FROM users WHERE id IN (?, ?)", viewer, other)
	}()
	for id := 1; id <= 24; id++ {
		exec("INSERT INTO notes (id, author_id, title, content, images, published_at) VALUES (?, ?, ?, '', '[]', UTC_TIMESTAMP() - INTERVAL 1 HOUR)", id, 100+id, fmt.Sprintf("note-%d", id))
	}
	// A 30-hour note must be rescored by the worker's widened time window.
	exec("UPDATE notes SET published_at = UTC_TIMESTAMP() - INTERVAL 30 HOUR WHERE id = 24")
	fr, ur := repo.NewGormFeedRepo(db), repo.NewGormUserRepo(db, nil)
	blocks := NewBlockService(repo.NewGormBlockRepo(db), ur, rc)
	feed := NewFeedService(fr, ur, rc, nil, blocks, NewStatsService(nil, rc))
	get := func(uid int64, next string) *FeedListResponse {
		t.Helper()
		response, err := feed.ListForYou(ctx, next, 6, uid)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	pos := func(next string) cursor.ForYouCursor {
		t.Helper()
		position, ok := cursor.ParseForYouCursor(next)
		if !ok {
			t.Fatalf("invalid returned cursor %q", next)
		}
		return position
	}
	first := get(viewer, "legacy-not-a-v2-cursor")
	if len(first.Items) != 6 {
		t.Fatalf("first page: %d items", len(first.Items))
	}
	if reused := get(viewer, ""); reused.NextCursor != first.NextCursor || !slices.Equal(feedResponseIDs(reused), feedResponseIDs(first)) {
		t.Fatal("immediate first-page request did not reuse the session")
	}
	getSeen := func(uid int64) map[int64]int64 {
		t.Helper()
		seen, err := rc.GetFeedSeen(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}
	seenOnReuse := getSeen(viewer)
	for _, id := range feedResponseIDs(first) {
		if seenOnReuse[id]%16 != 2 {
			t.Fatalf("expected two impressions for note %d", id)
		}
	}
	explicit := get(viewer, "u1.new.1.0")
	if pos(explicit.NextCursor).SessionID == pos(first.NextCursor).SessionID {
		t.Fatal("explicit refresh reused the old session")
	}
	if reused := get(viewer, ""); reused.NextCursor != explicit.NextCursor {
		t.Fatal("explicit refresh did not become the latest homepage snapshot")
	}
	for _, id := range feedResponseIDs(explicit) {
		if slices.Contains(feedResponseIDs(first), id) {
			t.Fatal("fresh candidates were not preferred")
		}
	}
	if cross := get(other, explicit.NextCursor); pos(cross.NextCursor).SessionID == pos(explicit.NextCursor).SessionID {
		t.Fatal("another user was able to load a private snapshot")
	}
	start := pos(first.NextCursor)
	future, _, err := rc.GetFeedSessionRange(ctx, viewer, start.SessionID, 6, 6, SessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	// Remove all items of a snapshot page; it must still advance by six.
	for _, id := range future {
		exec("INSERT INTO blocks (user_id, blocked_id) VALUES (?, ?)", 100+id, viewer)
	}
	page := get(viewer, first.NextCursor)
	if len(page.Items) != 0 || pos(page.NextCursor).Offset != 12 {
		t.Fatalf("filtered page: %+v", page)
	}
	exec("DELETE FROM blocks WHERE blocked_id = ?", viewer)
	remaining := []int64{}
	for next := page.NextCursor; next != "" && !strings.HasPrefix(next, "u1.new."); {
		page = get(viewer, next)
		remaining = append(remaining, feedResponseIDs(page)...)
		next = page.NextCursor
	}
	for _, id := range remaining {
		if slices.Contains(feedResponseIDs(first), id) || slices.Contains(future, id) {
			t.Fatalf("repeated note in snapshot: %d", id)
		}
	}
	if len(remaining) != 12 {
		t.Fatalf("remaining count: %d", len(remaining))
	}
	roundTwo := get(viewer, page.NextCursor)
	if pos(roundTwo.NextCursor).Round != 2 {
		t.Fatalf("round 2: %s", roundTwo.NextCursor)
	}
	for next := roundTwo.NextCursor; next != ""; {
		page = get(viewer, next)
		next = page.NextCursor
	}
	if err := rc.Delete(ctx, cache.FeedSessionKey(viewer, start.SessionID)); err != nil {
		t.Fatal(err)
	}
	if restarted := get(viewer, first.NextCursor); pos(restarted.NextCursor).SessionID == start.SessionID {
		t.Fatal("expired session did not restart")
	}
	if err := feed.Hide(ctx, viewer, 24); err != nil {
		t.Fatal(err)
	}
	hidden := get(viewer, "u1.new.1.0")
	hiddenPos := pos(hidden.NextCursor)
	snapshot, _, err := rc.GetFeedSessionRange(ctx, viewer, hiddenPos.SessionID, 0, FeedCandidateLimit, SessionTTL)
	if err != nil || slices.Contains(snapshot, int64(24)) {
		t.Fatalf("hidden note was kept in a new snapshot: %v", err)
	}
	staleScore := foldScore(1, 24)
	engine := cache.FeedEngineKey(0)
	if err := rc.PutGlobalFeedScores(ctx, engine, map[int64]int64{24: staleScore}); err != nil {
		t.Fatal(err)
	}
	if err := feed.RescoreRecentNotes(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := rc.ZRevRangeByScore(ctx, engine, "+inf", "-inf", 0, 24)
	if err != nil || len(entries) != 24 {
		t.Fatalf("load rescored notes: %v", err)
	}
	for _, entry := range entries {
		if entry.Member == "24" && int64(entry.Score) >= staleScore {
			t.Fatal("30-hour note retained its stale score")
		}
	}
	anon := get(0, explicit.NextCursor)
	if pos(anon.NextCursor).SessionID != "" {
		t.Fatalf("anonymous cursor: %s", anon.NextCursor)
	}
	pageCursor := pos(anon.NextCursor)
	anon = get(0, anon.NextCursor)
	anonID := anon.Items[0].ID
	key := cache.NoteImpKey(anonID)
	before, _ := rc.Get(ctx, key)
	check := get(0, cursor.EncodeForYouCursor(pageCursor))
	after, _ := rc.Get(ctx, key)
	a, _ := strconv.Atoi(before)
	b, _ := strconv.Atoi(after)
	if !slices.Equal(feedResponseIDs(check), feedResponseIDs(anon)) || b != a+1 || len(getSeen(0)) != 0 {
		t.Fatal("anonymous cached page did not preserve exposure semantics")
	}
	t.Setenv("XFEED_FORYOU_V2", "0")
	if legacy := get(viewer, explicit.NextCursor); len(legacy.Items) == 0 || legacy.NextCursor == "" {
		t.Fatal("rollback did not handle a V2 cursor")
	}
}
