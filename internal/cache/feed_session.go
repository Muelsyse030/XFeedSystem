package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const sessionIDBytes = 8

func FeedSeenKey(userID int64) string {
	return fmt.Sprintf("feed:seen:{%d}", userID)
}

func FeedSessionKey(userID int64, sid string) string {
	return fmt.Sprintf("feed:sess:{%d}:%s", userID, sid)
}

func FeedSessionLastKey(userID int64) string {
	return fmt.Sprintf("feed:sess:last:{%d}", userID)
}

func FeedAnonPageKey(seed uint64, round int, after uint64, limit int) string {
	return fmt.Sprintf("feed:anon:page:%x:%d:%x:%d", seed, round, after, limit)
}

var recordFeedSeenScript = redis.NewScript(`
local now, resetAfter = tonumber(ARGV[1]), tonumber(ARGV[2])
for i = 5, #ARGV do
    local ts, cnt = now, 1
    local old = tonumber(redis.call('ZSCORE', KEYS[1], ARGV[i]))
    if old then
        local previous = math.floor(old / 16)
        ts = math.max(now, previous)
        if ts - previous <= resetAfter then
            cnt = math.min(old % 16 + 1, 15)
        end
    end
    redis.call('ZADD', KEYS[1], ts * 16 + cnt, ARGV[i])
end
local overflow = redis.call('ZCARD', KEYS[1]) - tonumber(ARGV[3])
if overflow > 0 then
    redis.call('ZREMRANGEBYRANK', KEYS[1], 0, overflow - 1)
end
redis.call('EXPIRE', KEYS[1], ARGV[4])
return 1
`)

func (c *RedisCache) RecordFeedSeen(ctx context.Context, userID int64, ids []int64, now time.Time, resetAfter time.Duration, maxSize int, ttl time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, 0, 4+len(ids))
	args = append(args, now.Unix(), int64(resetAfter.Seconds()), maxSize, int64(ttl.Seconds()))
	for _, id := range ids {
		args = append(args, id)
	}
	return recordFeedSeenScript.Run(ctx, c.client, []string{FeedSeenKey(userID)}, args...).Err()
}

func (c *RedisCache) GetFeedSeen(ctx context.Context, userID int64) (map[int64]int64, error) {
	entries, err := c.client.ZRangeWithScores(ctx, FeedSeenKey(userID), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]int64, len(entries))
	for _, entry := range entries {
		if member, ok := entry.Member.(string); ok {
			if id, err := strconv.ParseInt(member, 10, 64); err == nil {
				seen[id] = int64(entry.Score)
			}
		}
	}
	return seen, nil
}

// Publish the snapshot and its reuse pointer together. Concurrent first-page
// requests on different API instances receive the same winning session ID.
var publishFeedSessionScript = redis.NewScript(`
if ARGV[5] == '1' then
    local existing = redis.call('GET', KEYS[2])
    if existing then
        return existing
    end
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('SET', KEYS[2], ARGV[3], 'PX', ARGV[4])
return ARGV[3]
`)

func (c *RedisCache) SetFeedSession(ctx context.Context, userID int64, sid string, ids []int64, ttl, reuseWindow time.Duration, reuse bool) (string, error) {
	buf := make([]byte, 0, len(ids)*sessionIDBytes)
	for _, id := range ids {
		buf = binary.BigEndian.AppendUint64(buf, uint64(id))
	}
	key := FeedSessionKey(userID, sid)
	if reuseWindow <= 0 {
		return sid, c.client.Set(ctx, key, buf, ttl).Err()
	}
	keys := []string{key, FeedSessionLastKey(userID)}
	return publishFeedSessionScript.Run(ctx, c.client, keys, buf, ttl.Milliseconds(), sid, reuseWindow.Milliseconds(), reuse).Text()
}

func (c *RedisCache) GetFeedSessionRange(ctx context.Context, userID int64, sid string, offset, limit int, ttl time.Duration) ([]int64, int, error) {
	key := FeedSessionKey(userID, sid)
	// A transaction keeps the length, selected IDs, and renewal on the same snapshot.
	pipe := c.client.TxPipeline()
	page := pipe.GetRange(ctx, key, int64(offset)*sessionIDBytes, int64(offset+limit)*sessionIDBytes-1)
	size := pipe.StrLen(ctx, key)
	renewed := pipe.Expire(ctx, key, ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, 0, err
	}
	if !renewed.Val() {
		return nil, 0, ErrRedisMiss
	}
	data := []byte(page.Val())
	if len(data)%sessionIDBytes != 0 || size.Val()%sessionIDBytes != 0 {
		return nil, 0, errors.New("invalid feed session snapshot")
	}
	ids := make([]int64, 0, len(data)/sessionIDBytes)
	for chunk := range slices.Chunk(data, sessionIDBytes) {
		ids = append(ids, int64(binary.BigEndian.Uint64(chunk)))
	}
	return ids, int(size.Val() / sessionIDBytes), nil
}
