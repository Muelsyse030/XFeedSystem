package workflow

import (
	"XFeedSystem/internal/llm"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memCache struct {
	mu   sync.RWMutex
	data map[string]string
	sets atomic.Int32
}

func newMemCache() *memCache {
	return &memCache{data: make(map[string]string)}
}

func (m *memCache) Get(ctx context.Context, key string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	if !ok {
		return "", errors.New("cache miss")
	}
	return v, nil
}

func (m *memCache) Set(ctx context.Context, key string, value string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	m.sets.Add(1)
	return nil
}

type mockLLMClient struct {
	fn    func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error)
	calls atomic.Int32
}

func (m *mockLLMClient) ChatJSON(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
	m.calls.Add(1)
	return m.fn(ctx, req)
}

func TestEngine_SensitiveWordRuleShortCircuit(t *testing.T) {
	cache := newMemCache()
	client := &mockLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			t.Fatal("LLM must not be called when rule sensitive word hits")
			return "", llm.Usage{}, nil
		},
	}

	eng := NewEngine(client, cache, DefaultConfig())
	res, err := eng.Run(context.Background(), NoteInput{
		NoteID:  1,
		Title:   "这是一篇测试 [RULE:REJECT]",
		Content: "正文内容",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.AIStatus != AIStatusRejected || res.RunStatus != RunStatusReject || res.AuditRoute != AuditRouteRule {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.CacheHit || client.calls.Load() != 0 || cache.sets.Load() != 0 {
		t.Fatalf("expected 0 llm calls and 0 cache writes: calls=%d sets=%d cacheHit=%v",
			client.calls.Load(), cache.sets.Load(), res.CacheHit)
	}
}

func TestEngine_HappyPathAndContentHashCacheHit(t *testing.T) {
	cache := newMemCache()
	client := &mockLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			switch req.JSONSchemaName {
			case "audit":
				return `{"decision":"PASS","confidence":1.0,"reason":"clean"}`, llm.Usage{PromptTokens: 100, CompletionTokens: 10}, nil
			case "tags":
				return `{"tags":["#Go"," go ","Redis","Backend"]}`, llm.Usage{PromptTokens: 60, CompletionTokens: 12}, nil
			case "summary_score":
				return `{"summary":"一篇高质量的 Go 与 Redis 实战分享","quality_score":88.5}`, llm.Usage{PromptTokens: 70, CompletionTokens: 20}, nil
			default:
				t.Fatalf("unexpected schema %q", req.JSONSchemaName)
				return "", llm.Usage{}, nil
			}
		},
	}

	eng := NewEngine(client, cache, DefaultConfig())

	// 1st run: rich HTML text
	res1, err := eng.Run(context.Background(), NoteInput{
		NoteID:     10,
		Title:      "  Go 实战  ",
		Content:    "<p>Go   Redis\n实战教程</p>",
		IsRichText: true,
	})
	if err != nil {
		t.Fatalf("run 1 err: %v", err)
	}
	if res1.AIStatus != AIStatusPassed || res1.RunStatus != RunStatusSuccess || res1.AuditRoute != AuditRouteSmallModel {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if res1.CacheHit {
		t.Fatalf("first run should not hit cache")
	}
	if len(res1.Tags) != 3 || res1.Tags[0] != "Go" || res1.Tags[1] != "Redis" || res1.Tags[2] != "Backend" {
		t.Fatalf("unexpected normalized tags: %v", res1.Tags)
	}
	if res1.QualityScore != 88.5 || res1.Summary == "" {
		t.Fatalf("unexpected summary/score: %+v", res1)
	}
	// Usage must accumulate audit + tags + summary_score
	if res1.Usage.PromptTokens != 230 || res1.Usage.CompletionTokens != 42 {
		t.Fatalf("expected accumulated usage {230 42}, got %+v", res1.Usage)
	}
	if client.calls.Load() != 3 || cache.sets.Load() != 1 {
		t.Fatalf("expected 3 llm calls and 1 cache set, got calls=%d sets=%d", client.calls.Load(), cache.sets.Load())
	}

	// 2nd run: equivalent plain text -> must hit cache with 0 LLM calls
	res2, err := eng.Run(context.Background(), NoteInput{
		NoteID:     11,
		Title:      "Go 实战",
		Content:    "Go Redis 实战教程",
		IsRichText: false,
	})
	if err != nil {
		t.Fatalf("run 2 err: %v", err)
	}
	if !res2.CacheHit || res2.ContentHash != res1.ContentHash {
		t.Fatalf("expected cache hit with identical hash: res1=%s res2=%s hit=%v", res1.ContentHash, res2.ContentHash, res2.CacheHit)
	}
	if res2.AIStatus != AIStatusPassed || res2.RunStatus != RunStatusSuccess || res2.QualityScore != 88.5 {
		t.Fatalf("unexpected cached result: %+v", res2)
	}
	if client.calls.Load() != 3 || res2.Usage.PromptTokens != 0 || res2.Usage.CompletionTokens != 0 {
		t.Fatalf("cache hit must not call LLM: calls=%d usage=%+v", client.calls.Load(), res2.Usage)
	}
}

func TestEngine_SmallModelRejectSkipsEnrichAndCaches(t *testing.T) {
	cache := newMemCache()
	client := &mockLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			if req.JSONSchemaName != "audit" {
				t.Fatalf("enrich must be skipped after REJECT, got schema=%q", req.JSONSchemaName)
			}
			return `{"decision":"REJECT","confidence":0.95,"reason":"spam"}`, llm.Usage{PromptTokens: 40, CompletionTokens: 8}, nil
		},
	}

	eng := NewEngine(client, cache, DefaultConfig())
	res, err := eng.Run(context.Background(), NoteInput{Title: "Spam", Content: "Buy now"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.AIStatus != AIStatusRejected || res.RunStatus != RunStatusReject || res.AuditRoute != AuditRouteSmallModel {
		t.Fatalf("unexpected res: %+v", res)
	}
	if client.calls.Load() != 1 || cache.sets.Load() != 1 {
		t.Fatalf("expected 1 llm call & 1 cache set, got calls=%d sets=%d", client.calls.Load(), cache.sets.Load())
	}

	// Second call hits REJECT cache
	res2, err := eng.Run(context.Background(), NoteInput{Title: "Spam", Content: "Buy now"})
	if err != nil || !res2.CacheHit || res2.AIStatus != AIStatusRejected || res2.RunStatus != RunStatusReject {
		t.Fatalf("unexpected cached reject: res2=%+v err=%v", res2, err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("expected 0 new llm calls on cached reject, got %d", client.calls.Load())
	}
}

func TestEngine_AuditEscalatesToLargeModel(t *testing.T) {
	t.Run("uncertain_then_large_pass", func(t *testing.T) {
		client := &mockLLMClient{
			fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				switch req.JSONSchemaName {
				case "audit":
					if req.Model == "mock-small" {
						return `{"decision":"UNCERTAIN","confidence":0.55,"reason":"ambiguous"}`, llm.Usage{PromptTokens: 50, CompletionTokens: 5}, nil
					}
					return `{"decision":"PASS","confidence":0.92,"reason":"safe on review"}`, llm.Usage{PromptTokens: 120, CompletionTokens: 15}, nil
				case "tags":
					return `{"tags":["tech"]}`, llm.Usage{PromptTokens: 30, CompletionTokens: 5}, nil
				case "summary_score":
					return `{"summary":"ok summary","quality_score":72}`, llm.Usage{PromptTokens: 40, CompletionTokens: 8}, nil
				default:
					return "", llm.Usage{}, errors.New("unexpected schema")
				}
			},
		}

		eng := NewEngine(client, nil, DefaultConfig())
		res, err := eng.Run(context.Background(), NoteInput{Title: "Borderline", Content: "Content"})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.AIStatus != AIStatusPassed || res.AuditRoute != AuditRouteLargeModel {
			t.Fatalf("expected PASSED via LARGE_MODEL, got %+v", res)
		}
		// 50+120+30+40=240, 5+15+5+8=33
		if res.Usage.PromptTokens != 240 || res.Usage.CompletionTokens != 33 {
			t.Fatalf("expected usage {240 33}, got %+v", res.Usage)
		}
	})

	t.Run("low_confidence_then_large_uncertain_becomes_reject", func(t *testing.T) {
		client := &mockLLMClient{
			fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				if req.JSONSchemaName != "audit" {
					t.Fatalf("enrich must not run when final decision is REJECT")
				}
				if req.Model == "mock-small" {
					return `{"decision":"PASS","confidence":0.0,"reason":"very low confidence"}`, llm.Usage{PromptTokens: 20, CompletionTokens: 5}, nil
				}
				return `{"decision":"UNCERTAIN","confidence":0.50,"reason":"still unsure"}`, llm.Usage{PromptTokens: 80, CompletionTokens: 10}, nil
			},
		}

		eng := NewEngine(client, nil, DefaultConfig())
		res, err := eng.Run(context.Background(), NoteInput{Title: "Edge", Content: "Content"})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.AIStatus != AIStatusRejected || res.RunStatus != RunStatusReject || res.AuditRoute != AuditRouteLargeModel {
			t.Fatalf("expected conservative REJECT via LARGE_MODEL, got %+v", res)
		}
		if res.Usage.PromptTokens != 100 || res.Usage.CompletionTokens != 15 {
			t.Fatalf("expected usage {100 15}, got %+v", res.Usage)
		}
	})
}

func TestEngine_ConcurrentEnrichAndRootCauseCancel(t *testing.T) {
	t.Run("parallel_execution_faster_than_serial", func(t *testing.T) {
		client := &mockLLMClient{
			fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				switch req.JSONSchemaName {
				case "audit":
					return `{"decision":"PASS","confidence":0.95,"reason":"ok"}`, llm.Usage{}, nil
				case "tags":
					time.Sleep(60 * time.Millisecond)
					return `{"tags":["go"]}`, llm.Usage{}, nil
				case "summary_score":
					time.Sleep(60 * time.Millisecond)
					return `{"summary":"parallel ok","quality_score":80}`, llm.Usage{}, nil
				default:
					return "", llm.Usage{}, errors.New("unexpected")
				}
			},
		}

		eng := NewEngine(client, nil, DefaultConfig())
		start := time.Now()
		res, err := eng.Run(context.Background(), NoteInput{Title: "Perf", Content: "Test"})
		elapsed := time.Since(start)
		if err != nil || res.AIStatus != AIStatusPassed {
			t.Fatalf("unexpected res=%+v err=%v", res, err)
		}
		if elapsed >= 110*time.Millisecond {
			t.Fatalf("expected parallel enrich (<110ms), took %v", elapsed)
		}
	})

	t.Run("sibling_canceled_preserves_root_cause_error", func(t *testing.T) {
		cache := newMemCache()
		var siblingCanceled atomic.Bool
		client := &mockLLMClient{
			fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				switch req.JSONSchemaName {
				case "audit":
					return `{"decision":"PASS","confidence":0.95,"reason":"ok"}`, llm.Usage{PromptTokens: 20, CompletionTokens: 5}, nil
				case "tags":
					return "", llm.Usage{}, llm.ErrCircuitOpen
				case "summary_score":
					<-ctx.Done()
					siblingCanceled.Store(true)
					return "", llm.Usage{}, ctx.Err()
				default:
					return "", llm.Usage{}, errors.New("unexpected")
				}
			},
		}

		eng := NewEngine(client, cache, DefaultConfig())
		res, err := eng.Run(context.Background(), NoteInput{Title: "Go Redis", Content: "Async workflow"})
		if err != nil {
			t.Fatalf("circuit open should degrade, not return err: %v", err)
		}
		if !siblingCanceled.Load() {
			t.Fatal("expected sibling enrich goroutine to be canceled")
		}
		if res.AIStatus != AIStatusDegraded || res.RunStatus != RunStatusDegraded || res.DegradeReason != "circuit_open" {
			t.Fatalf("expected DEGRADED with circuit_open (not masked by sibling cancel), got %+v", res)
		}
		if res.QualityScore != 50.0 || res.Usage.PromptTokens != 20 {
			t.Fatalf("expected score=50 and preserved audit tokens=20, got %+v", res)
		}
		if cache.sets.Load() != 0 {
			t.Fatalf("DEGRADED result must NOT be cached, got %d cache writes", cache.sets.Load())
		}
	})
}

func TestEngine_FallbackReasonsAndKeywords(t *testing.T) {
	cases := []struct {
		name       string
		client     llm.Client
		wantReason string
	}{
		{
			name:       "nil client",
			client:     nil,
			wantReason: "llm_error",
		},
		{
			name: "circuit open",
			client: &mockLLMClient{fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				return "", llm.Usage{}, llm.ErrCircuitOpen
			}},
			wantReason: "circuit_open",
		},
		{
			name: "validation failed",
			client: &mockLLMClient{fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				return "{broken", llm.Usage{PromptTokens: 5}, nil
			}},
			wantReason: "validation_failed",
		},
		{
			name: "timeout",
			client: &mockLLMClient{fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				return "", llm.Usage{}, context.DeadlineExceeded
			}},
			wantReason: "timeout",
		},
		{
			name: "api 503",
			client: &mockLLMClient{fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
				return "", llm.Usage{}, &llm.APIError{StatusCode: http.StatusServiceUnavailable, Message: "down"}
			}},
			wantReason: "api_status_503",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newMemCache()
			eng := NewEngine(tc.client, cache, DefaultConfig())
			res, err := eng.Run(context.Background(), NoteInput{
				Title:   "Golang + Redis 架构笔记",
				Content: "",
			})
			if err != nil {
				t.Fatalf("expected degraded result, got err=%v", err)
			}
			if res.AIStatus != AIStatusDegraded || res.DegradeReason != tc.wantReason {
				t.Fatalf("got status=%s reason=%q, want DEGRADED / %q", res.AIStatus, res.DegradeReason, tc.wantReason)
			}
			if res.QualityScore != 50.0 || !strings.Contains(res.Summary, "Golang") {
				t.Fatalf("unexpected fallback summary/score: %+v", res)
			}
			if len(res.Tags) < 2 || res.Tags[0] != "go" || res.Tags[1] != "redis" {
				t.Fatalf("unexpected fallback tags: %v", res.Tags)
			}
			if cache.sets.Load() != 0 {
				t.Fatal("degraded result must never be cached")
			}
		})
	}
}

func TestEngine_ContextCanceledDoesNotDegrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &mockLLMClient{
		fn: func(c context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			cancel()
			return "", llm.Usage{}, c.Err()
		},
	}

	eng := NewEngine(client, nil, DefaultConfig())
	res, err := eng.Run(ctx, NoteInput{Title: "Shutdown", Content: "Worker exiting"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
	}
	if res != nil {
		t.Fatalf("expected nil result on context.Canceled, got %+v", res)
	}
}

func TestEngine_ConcurrentRaceSafety(t *testing.T) {
	cache := newMemCache()
	client := &mockLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			switch req.JSONSchemaName {
			case "audit":
				return `{"decision":"PASS","confidence":0.95,"reason":"ok"}`, llm.Usage{PromptTokens: 10, CompletionTokens: 2}, nil
			case "tags":
				return `{"tags":["go","backend"]}`, llm.Usage{PromptTokens: 10, CompletionTokens: 3}, nil
			case "summary_score":
				return `{"summary":"race test","quality_score":80}`, llm.Usage{PromptTokens: 10, CompletionTokens: 4}, nil
			default:
				return "", llm.Usage{}, errors.New("unexpected")
			}
		},
	}

	eng := NewEngine(client, cache, DefaultConfig())
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				res, err := eng.Run(context.Background(), NoteInput{
					NoteID:  int64(id*10 + i),
					Title:   "Concurrent Note",
					Content: "Shared content for race check",
				})
				if err != nil || res.AIStatus != AIStatusPassed {
					t.Errorf("goroutine %d iter %d failed: res=%+v err=%v", id, i, res, err)
				}
			}
		}(g)
	}
	wg.Wait()
}
