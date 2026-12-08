package cursor

import (
	"errors"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"

	"XFeedSystem/internal/model"
)

var tagRe = regexp.MustCompile(`<[^>]*>`)

func EncodeFeedCursor(t time.Time, id int64) string {
	// 使用纳秒精度，避免 published_at 带毫秒/微秒时游标截断导致翻页漏数据
	return fmt.Sprintf("%d_%d", t.UnixNano(), id)
}
func EncodeScoreCursor(score float64, id int64) string {
	return fmt.Sprintf("%.4f_%d", score, id)
}

func ParseFeedCursor(s string) (*model.FeedCursor, error) {
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, "_")
	if len(parts) != 2 {
		return nil, errors.New("invalid cursor")
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, err
	}
	return &model.FeedCursor{
		PublishedAt: time.Unix(0, ts),
		ID:          id,
	}, nil
}
func ParseScoreCursor(s string) (float64, int64, error) {
	if s == "" {
		return 0, 0, nil
	}
	parts := strings.SplitN(s, "_", 2)
	if len(parts) != 2 {
		return 0, 0, errors.New("invalid score cursor")
	}
	score, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0, 0, err
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return score, id, nil
}

// ForYouCursor is a position in either a user snapshot or an anonymous hash order.
// An empty SessionID distinguishes anonymous cursors from logged-in cursors.
type ForYouCursor struct {
	SessionID string
	Round     int
	Offset    int
	Seed      uint64
	After     uint64
}

func EncodeForYouCursor(c ForYouCursor) string {
	if c.SessionID == "" {
		return fmt.Sprintf("a1.%x.%d.%x", c.Seed, c.Round, c.After)
	}
	return fmt.Sprintf("u1.%s.%d.%d", c.SessionID, c.Round, c.Offset)
}

func ParseForYouCursor(s string) (ForYouCursor, bool) {
	parts := strings.SplitN(s, ".", 5)
	if len(parts) != 4 {
		return ForYouCursor{}, false
	}
	round, err := strconv.ParseUint(parts[2], 10, 8)
	if err != nil || round == 0 {
		return ForYouCursor{}, false
	}
	c := ForYouCursor{Round: int(round)}
	switch parts[0] {
	case "u1":
		c.SessionID = parts[1]
		offset, err := strconv.ParseUint(parts[3], 10, 31)
		if err != nil {
			return ForYouCursor{}, false
		}
		c.Offset = int(offset)
		if c.SessionID == "new" {
			return c, c.Offset == 0
		}
		_, err = strconv.ParseUint(c.SessionID, 16, 64)
		return c, len(c.SessionID) == 16 && err == nil
	case "a1":
		seed, seedErr := strconv.ParseUint(parts[1], 16, 64)
		after, afterErr := strconv.ParseUint(parts[3], 16, 64)
		c.Seed, c.After = seed, after
		return c, seedErr == nil && afterErr == nil
	default:
		return ForYouCursor{}, false
	}
}

func BuildSummary(content string, max int) string {
	content = strings.TrimSpace(content)
	content = strings.ReplaceAll(content, "\n", " ")

	runes := []rune(content)
	if len(runes) <= max {
		return content
	}
	return string(runes[:max]) + "..."
}

func StripHTML(src string) string {
	s := tagRe.ReplaceAllString(src, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}
