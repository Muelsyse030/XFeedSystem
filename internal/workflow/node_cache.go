package workflow

import (
	"XFeedSystem/internal/pkg/cursor"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

type cachedAIResult struct {
	AIStatus     string   `json:"ai_status"`
	Tags         []string `json:"tags,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	QualityScore float64  `json:"quality_score"`
	AuditRoute   string   `json:"audit_route"`
}

const aiCacheKeyPrefix = "xfeed:ai:cache:"

func aiCacheKey(hash string) string {
	return aiCacheKeyPrefix + hash
}
func normalizePlainText(content string, isRich bool) string {
	text := content
	if isRich {
		text = cursor.StripHTML(content)
	}
	return strings.Join(strings.Fields(text), " ")
}

func computeContentHash(title, plainText string) string {
	title = strings.TrimSpace(title)
	raw := title + "\n" + plainText
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (e *Engine) matchSensitiveWord(title, plainText string) (string, bool) {
	if len(e.cfg.SensitiveWords) == 0 {
		return "", false
	}
	combind := strings.ToLower(strings.TrimSpace(title) + "\n" + plainText)
	for _, word := range e.cfg.SensitiveWords {
		w := strings.TrimSpace(word)
		if w == "" {
			continue
		}
		if strings.Contains(combind, strings.ToLower(w)) {
			return w, true
		}
	}
	return "", false
}
func (e *Engine) getCachedResult(ctx context.Context, hash string) (*cachedAIResult, bool) {
	if e.cache == nil || hash == "" {
		return nil, false
	}
	raw, err := e.cache.Get(ctx, aiCacheKey(hash))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	var cached cachedAIResult
	Unmarshalerr := json.Unmarshal([]byte(raw), &cached)
	if Unmarshalerr != nil {
		return nil, false
	}
	if cached.AIStatus == AIStatusPassed || cached.AIStatus == AIStatusRejected {
		return &cached, true
	}
	return nil, false
}
func (e *Engine) setCachedResult(ctx context.Context, hash string, res *Result) {
	if e.cache == nil || hash == "" || res == nil {
		return
	}
	if res.AIStatus == AIStatusPassed || res.AIStatus == AIStatusRejected {
		result := &cachedAIResult{
			AIStatus:     res.AIStatus,
			Tags:         res.Tags,
			Summary:      res.Summary,
			QualityScore: res.QualityScore,
			AuditRoute:   res.AuditRoute,
		}
		j, err := json.Marshal(result)
		if err != nil {
			return
		}
		ttl := e.cfg.CacheTTL
		if ttl <= 0 {
			ttl = 24 * time.Hour
		}
		_ = e.cache.Set(ctx, aiCacheKey(hash), string(j), ttl)
		return
	}
	return
}
