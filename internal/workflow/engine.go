package workflow

import (
	"XFeedSystem/internal/llm"
	"context"
	"errors"
	"strings"
	"time"
)

const (
	AIStatusPassed   = "PASSED"
	AIStatusRejected = "REJECTED"
	AIStatusDegraded = "DEGRADED"

	RunStatusSuccess  = "SUCCESS"
	RunStatusReject   = "REJECTED"
	RunStatusDegraded = "DEGRADED"

	AuditRouteRule       = "RULE"
	AuditRouteSmallModel = "SMALL_MODEL"
	AuditRouteLargeModel = "LARGE_MODEL"
)

type CacheStore interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key string, value string, ttl time.Duration) error
}

type NoteInput struct {
	NoteID     int64
	TraceID    string
	Title      string
	Content    string
	IsRichText bool
}

type Result struct {
	ContentHash  string   `json:"content_hash"`
	AIStatus     string   `json:"ai_status"` // PASSED / REJECTED / DEGRADED
	Tags         []string `json:"tags"`
	Summary      string   `json:"summary"`
	QualityScore float64  `json:"quality_score"`

	RunStatus     string    `json:"run_status"`     // SUCCESS / REJECTED / DEGRADED
	CacheHit      bool      `json:"cache_hit"`      // 是否命中 content_hash 缓存
	AuditRoute    string    `json:"audit_route"`    // RULE / SMALL_MODEL / LARGE_MODEL
	Usage         llm.Usage `json:"usage"`          // 所有节点累计 Token（PromptTokens + CompletionTokens）
	LatencyMs     int       `json:"latency_ms"`     // 本次 DAG 总耗时（毫秒）
	DegradeReason string    `json:"degrade_reason"` // 仅 DEGRADED 时非空，如 circuit_open / timeout
	ErrorMessage  string    `json:"error_message"`  // 失败或规则命中时的简要原因
}

type Config struct {
	SmallModel               string
	LargeModel               string
	AuditConfidenceThreshold float64
	CacheTTL                 time.Duration
	SensitiveWords           []string
}

type Engine struct {
	client llm.Client
	cache  CacheStore
	cfg    Config
}

func DefaultConfig() Config {
	return Config{
		SmallModel:               "mock-small",
		LargeModel:               "mock-large",
		AuditConfidenceThreshold: 0.80,
		CacheTTL:                 24 * time.Hour,
		SensitiveWords:           []string{"[rule:reject]", "违禁词"},
	}
}

func NewEngine(client llm.Client, cache CacheStore, cfg Config) *Engine {
	if strings.TrimSpace(cfg.SmallModel) == "" {
		cfg.SmallModel = "mock-small"
	}
	if strings.TrimSpace(cfg.LargeModel) == "" {
		cfg.LargeModel = "mock-large"
	}
	if cfg.AuditConfidenceThreshold <= 0 || cfg.AuditConfidenceThreshold > 1 {
		cfg.AuditConfidenceThreshold = 0.80
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 24 * time.Hour
	}

	if len(cfg.SensitiveWords) > 0 {
		words := make([]string, 0, len(cfg.SensitiveWords))
		for _, w := range cfg.SensitiveWords {
			if cleaned := strings.ToLower(strings.TrimSpace(w)); cleaned != "" {
				words = append(words, cleaned)
			}
		}
		cfg.SensitiveWords = words
	}

	return &Engine{
		client: client,
		cache:  cache,
		cfg:    cfg,
	}
}

func (e *Engine) Run(ctx context.Context, input NoteInput) (res *Result, err error) {
	start := time.Now()
	defer func() {
		if res != nil {
			res.LatencyMs = int(time.Since(start).Milliseconds())
		}
	}()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	res = &Result{}
	//节点1
	title := strings.TrimSpace(input.Title)
	plainText := normalizePlainText(input.Content, input.IsRichText)
	res.ContentHash = computeContentHash(title, plainText)

	hitWord, hit := e.matchSensitiveWord(title, plainText)
	if hit {
		res.AIStatus = AIStatusRejected
		res.RunStatus = RunStatusReject
		res.AuditRoute = AuditRouteRule
		res.ErrorMessage = "hit sensitive word:" + hitWord
		return res, nil
	}

	cached, ok := e.getCachedResult(ctx, res.ContentHash)
	if ok {
		res.AIStatus = cached.AIStatus
		res.Tags = cached.Tags
		res.Summary = cached.Summary
		res.QualityScore = cached.QualityScore
		res.AuditRoute = cached.AuditRoute
		res.CacheHit = true
		if cached.AIStatus == AIStatusRejected {
			res.RunStatus = RunStatusReject
		} else {
			res.RunStatus = RunStatusSuccess
		}
		return res, nil
	}

	//节点2
	if e.client == nil {
		applyFallback(res, title, plainText, errors.New("llm client is nil"))
		return res, nil
	}
	decision, route, auditUsage, auditErr := e.runAudit(ctx, title, plainText)
	res.AuditRoute = route
	res.Usage = auditUsage
	if auditErr != nil {
		if errors.Is(auditErr, context.Canceled) {
			return nil, auditErr
		}
		applyFallback(res, title, plainText, auditErr)
		return res, nil
	}
	if decision == "REJECT" {
		res.AIStatus = AIStatusRejected
		res.RunStatus = RunStatusReject
		e.setCachedResult(ctx, res.ContentHash, res)
		return res, nil
	}

	//节点3
	enrichOut, enrichUsage, enrichErr := e.runEnrich(ctx, title, plainText)
	res.Usage.PromptTokens += enrichUsage.PromptTokens
	res.Usage.CompletionTokens += enrichUsage.CompletionTokens
	if enrichErr != nil {
		if errors.Is(enrichErr, context.Canceled) {
			return nil, enrichErr
		}
		applyFallback(res, title, plainText, enrichErr)
		return res, nil
	}

	//节点4
	res.AIStatus = AIStatusPassed
	res.RunStatus = RunStatusSuccess
	res.Tags = enrichOut.Tags
	res.Summary = enrichOut.Summary
	res.QualityScore = enrichOut.QualityScore
	e.setCachedResult(ctx, res.ContentHash, res)
	return res, nil
}
