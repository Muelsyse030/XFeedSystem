package llm

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClient struct {
	fn func(ctx context.Context, req ChatRequest, attempt int) (string, Usage, error)
	n  atomic.Int32
}

func (f *fakeClient) ChatJSON(ctx context.Context, req ChatRequest) (string, Usage, error) {
	call := int(f.n.Add(1))
	return f.fn(ctx, req, call)
}

func TestResilientClient_RetryThenSucceed(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			switch call {
			case 1:
				return "", Usage{}, &APIError{StatusCode: http.StatusTooManyRequests, Message: "rate limit"}
			case 2:
				return "", Usage{}, &APIError{StatusCode: http.StatusBadGateway, Message: "bad gateway"}
			default:
				return `{"ok":true}`, Usage{PromptTokens: 10, CompletionTokens: 5}, nil
			}
		},
	}

	cfg := DefaultResilientConfig()
	cfg.RPS = 0
	cfg.MaxRetries = 3
	client := NewResilientClient(fake, cfg)

	var sleeps []time.Duration
	client.sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	raw, usage, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	if err != nil {
		t.Fatalf("expected success after retries, got err: %v", err)
	}
	if raw != `{"ok":true}` || usage.PromptTokens != 10 || usage.CompletionTokens != 5 {
		t.Fatalf("unexpected response: raw=%q usage=%+v", raw, usage)
	}
	if fake.n.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", fake.n.Load())
	}
	if len(sleeps) != 2 {
		t.Fatalf("expected 2 backoff sleeps, got %d (%v)", len(sleeps), sleeps)
	}
}

func TestResilientClient_RetryExhausted(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			return "", Usage{}, &APIError{StatusCode: http.StatusBadGateway, Message: "still failing"}
		},
	}

	cfg := DefaultResilientConfig()
	cfg.RPS = 0
	cfg.MaxRetries = 2
	client := NewResilientClient(fake, cfg)
	client.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 *APIError, got %v", err)
	}
	if fake.n.Load() != 3 {
		t.Fatalf("expected 3 total attempts (1 + 2 retries), got %d", fake.n.Load())
	}
}

func TestResilientClient_NonRetryable4xxDoesNotRetryOrTripBreaker(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			return "", Usage{}, &APIError{StatusCode: http.StatusBadRequest, Message: "bad request"}
		},
	}

	cfg := DefaultResilientConfig()
	cfg.RPS = 0
	cfg.MaxRetries = 3
	cfg.BreakerMinRequests = 5
	cfg.BreakerFailureRatio = 0.5
	client := NewResilientClient(fake, cfg)
	client.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	for i := 0; i < 10; i++ {
		_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
		if errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("iter %d: 4xx client errors must not trip circuit breaker", i)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("iter %d: expected 400 *APIError, got %v", i, err)
		}
	}
	if fake.n.Load() != 10 {
		t.Fatalf("4xx must not retry: expected 10 calls, got %d", fake.n.Load())
	}
}

func TestResilientClient_PerAttemptTimeoutVsParentTimeout(t *testing.T) {
	// Case A: first attempt times out under per-attempt timeout, second succeeds
	fakeA := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			if call == 1 {
				<-ctx.Done()
				return "", Usage{}, ctx.Err()
			}
			return `{"recovered":true}`, Usage{}, nil
		},
	}
	cfgA := DefaultResilientConfig()
	cfgA.RPS = 0
	cfgA.MaxRetries = 2
	cfgA.PerAttemptTimeout = 25 * time.Millisecond
	clientA := NewResilientClient(fakeA, cfgA)
	clientA.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	raw, _, err := clientA.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	if err != nil || raw != `{"recovered":true}` {
		t.Fatalf("expected recovery after per-attempt timeout, got raw=%q err=%v", raw, err)
	}
	if fakeA.n.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", fakeA.n.Load())
	}

	// Case B: parent context itself expires -> must NOT retry
	fakeB := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			<-ctx.Done()
			return "", Usage{}, ctx.Err()
		},
	}
	cfgB := DefaultResilientConfig()
	cfgB.RPS = 0
	cfgB.MaxRetries = 3
	cfgB.PerAttemptTimeout = 2 * time.Second
	clientB := NewResilientClient(fakeB, cfgB)
	clientB.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	parentCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, _, err = clientB.ChatJSON(parentCtx, ChatRequest{Model: "m", UserPrompt: "u"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if fakeB.n.Load() != 1 {
		t.Fatalf("parent timeout must stop retrying: expected 1 attempt, got %d", fakeB.n.Load())
	}
}

func TestResilientClient_CircuitBreakerLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	var failUpstream atomic.Bool
	failUpstream.Store(true)

	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			if failUpstream.Load() {
				return "", Usage{}, &APIError{StatusCode: http.StatusServiceUnavailable, Message: "down"}
			}
			return `{"ok":true}`, Usage{}, nil
		},
	}

	cfg := DefaultResilientConfig()
	cfg.RPS = 0
	cfg.MaxRetries = 0
	cfg.BreakerWindow = 60 * time.Second
	cfg.BreakerMinRequests = 5
	cfg.BreakerFailureRatio = 0.50
	cfg.BreakerOpenTimeout = 30 * time.Second
	cfg.BreakerHalfOpenMax = 3

	client := NewResilientClient(fake, cfg)
	client.breaker.now = func() time.Time { return now }
	client.breaker.windowStart = now

	// 1) 5 failures reach minRequests (5) & ratio (100% > 50%) -> trips to Open
	for i := 0; i < 5; i++ {
		_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
		if errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("call %d should not be circuit-open yet", i+1)
		}
	}

	// 2) Next call must fail fast without hitting base client
	callsBeforeOpen := fake.n.Load()
	_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	if fake.n.Load() != callsBeforeOpen {
		t.Fatalf("Open breaker must not call base client")
	}

	// 3) Advance past OpenTimeout -> Half-Open probe fails -> immediately returns to Open
	now = now.Add(31 * time.Second)
	_, _, err = client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	if errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("first probe after cooldown should pass, got ErrCircuitOpen")
	}
	// Immediately open again
	_, _, err = client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("failed probe should trip breaker back to Open, got %v", err)
	}

	// 4) Advance cooldown again, upstream recovers -> 3 probes succeed -> Closed!
	now = now.Add(31 * time.Second)
	failUpstream.Store(false)

	// Verify canceled probe in Half-Open returns its slot rather than wedging Half-Open
	gen1, allowErr := client.breaker.Allow()
	if allowErr != nil {
		t.Fatalf("expected first half-open probe allowed, got %v", allowErr)
	}
	client.breaker.Report(gen1, false, true) // canceled -> slot returned

	// Also verify stale generation report is ignored
	client.breaker.Report(gen1-1, true, false)

	for i := 0; i < 3; i++ {
		raw, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
		if err != nil || raw != `{"ok":true}` {
			t.Fatalf("half-open probe %d failed: raw=%q err=%v", i+1, raw, err)
		}
	}
	if client.breaker.state != stateClosed {
		t.Fatalf("expected breaker stateClosed after 3 successful probes, got %v", client.breaker.state)
	}
}

func TestBackoffDelay_BoundsAndOverflowSafety(t *testing.T) {
	base := 100 * time.Millisecond
	maxD := 1 * time.Second
	for _, attempt := range []int{0, 1, 2, 3, 10, 62, 100} {
		got := backoffDelay(base, maxD, attempt)
		if got < base/2 || got > maxD {
			t.Fatalf("attempt=%d: backoffDelay=%v out of [%v, %v]", attempt, got, base/2, maxD)
		}
	}
	if got := backoffDelay(0, maxD, 1); got != 0 {
		t.Fatalf("expected 0 when base=0, got %v", got)
	}
}

func TestTokenBucket_RateLimitAndCancel(t *testing.T) {
	tb := &tokenBucket{
		rps:    10,
		burst:  1,
		tokens: 1,
		last:   time.Now(),
		now:    time.Now,
	}

	// First token available immediately
	if err := tb.Wait(context.Background()); err != nil {
		t.Fatalf("first Wait failed: %v", err)
	}

	// Second Wait should block ~100ms; canceling after 15ms must return DeadlineExceeded promptly
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := tb.Wait(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if time.Since(start) > 80*time.Millisecond {
		t.Fatalf("Wait did not respect ctx cancellation promptly: %v", time.Since(start))
	}
}

func TestResilientClient_ConcurrentRaceSafety(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			switch call % 3 {
			case 0:
				return "", Usage{}, &APIError{StatusCode: http.StatusTooManyRequests, Message: "429"}
			case 1:
				return "", Usage{}, &APIError{StatusCode: http.StatusBadRequest, Message: "400"}
			default:
				return `{"ok":true}`, Usage{PromptTokens: 1, CompletionTokens: 1}, nil
			}
		},
	}

	cfg := DefaultResilientConfig()
	cfg.RPS = 1000
	cfg.Burst = 50
	cfg.MaxRetries = 1
	cfg.BreakerMinRequests = 10
	client := NewResilientClient(fake, cfg)
	client.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_, _, _ = client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
			}
		}()
	}
	wg.Wait()
}
