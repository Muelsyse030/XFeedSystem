package llm

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

type ResilientClient struct {
	base    Client                                     // 底层客户端（如 *OpenAIClient），存接口方便套装饰器和单测注入
	cfg     ResilientConfig                            // 单次超时、最大重试次数、退避上下界等配置
	limiter *tokenBucket                               // 令牌桶限流器（RPS <= 0 时可为 nil 表示不限流）
	breaker *circuitBreaker                            // 三态熔断器（Closed / Open / Half-Open）
	sleep   func(context.Context, time.Duration) error // 可选：退避等待函数，默认用 time.NewTimer + ctx.Done()，单测可替换避免真等
}

type ResilientConfig struct {
	// 令牌桶限流
	RPS   float64 // 每秒补充令牌数（<= 0 表示不限流）
	Burst int     // 桶容量上限（允许的最大瞬间并发）

	// 单次超时与指数退避重试
	PerAttemptTimeout time.Duration // 单次调用超时（默认 8s）
	MaxRetries        int           // 最大重试次数（默认 3，总尝试最多 4 次）
	BaseBackoff       time.Duration // 初始退避时长（默认 200ms）
	MaxBackoff        time.Duration // 退避封顶时长（默认 3s）

	// 三态熔断器
	BreakerWindow       time.Duration // Closed 统计窗口（默认 60s）
	BreakerMinRequests  uint32        // 窗口内最小样本数（默认 20）
	BreakerFailureRatio float64       // 失败率阈值（默认 0.50）
	BreakerOpenTimeout  time.Duration // Open 冷却时间（默认 30s）
	BreakerHalfOpenMax  uint32        // Half-Open 探针上限（默认 3）
}

type tokenBucket struct {
	mu     sync.Mutex
	rps    float64          // 每秒生成的令牌数
	burst  float64          // 桶容量上限（存 float64 方便和 tokens 直接计算）
	tokens float64          // 当前剩余令牌数，初始化为 burst，始终保持在 [0, burst]
	last   time.Time        // 上次补充令牌的时间
	now    func() time.Time // 时钟函数，默认 time.Now（单测可注入假时间）
}

type breakerState int

const (
	stateClosed breakerState = iota
	stateOpen
	stateHalfOpen
)

type circuitBreaker struct {
	mu sync.Mutex

	// 规则参数
	window       time.Duration
	minRequests  uint32
	failureRatio float64
	openTimeout  time.Duration
	halfOpenMax  uint32

	// 运行时状态
	state           breakerState // 当前状态，初始 stateClosed
	generation      uint64       // 代际号：每次切状态或窗口重置时 ++，防旧请求回写串台
	windowStart     time.Time    // Closed 统计窗口起点
	requests        uint32       // Closed 窗口内已完成请求数
	failures        uint32       // Closed 窗口内上游失败数
	openedAt        time.Time    // 进入 Open 的时间点（用于判断 30s 冷却是否到期）
	halfOpenProbes  uint32       // Half-Open 本轮已放行的探针数（达到 halfOpenMax 后拒绝后续请求）
	halfOpenSuccess uint32       // Half-Open 本轮已成功的探针数（达到 halfOpenMax 时切回 Closed）

	now func() time.Time
}

var _ Client = (*ResilientClient)(nil)

var ErrCircuitOpen = errors.New("llm circuit breaker is open")

func (c *ResilientClient) ChatJSON(ctx context.Context, req ChatRequest) (rawJSON string, usage Usage, err error) {
	if c.base == nil {
		return "", Usage{}, errors.New("llm base client is nil")
	}
	if ctx.Err() != nil {
		return "", Usage{}, ctx.Err()
	}

	var lastErr error
	for attempt := 0; attempt <= c.cfg.MaxRetries; attempt++ {
		if c.breaker != nil && c.breaker.IsOpen() {
			return "", Usage{}, ErrCircuitOpen
		}
		if c.limiter != nil {
			if err := c.limiter.Wait(ctx); err != nil {
				return "", Usage{}, err
			}
		}

		var gen uint64
		if c.breaker != nil {
			var allowErr error
			gen, allowErr = c.breaker.Allow()
			if allowErr != nil {
				return "", Usage{}, allowErr
			}
		}

		var callRaw string
		var callUsage Usage
		var callErr error
		if c.cfg.PerAttemptTimeout > 0 {
			attemptCtx, cancel := context.WithTimeout(ctx, c.cfg.PerAttemptTimeout)
			callRaw, callUsage, callErr = c.base.ChatJSON(attemptCtx, req)
			cancel()
		} else {
			callRaw, callUsage, callErr = c.base.ChatJSON(ctx, req)
		}

		if c.breaker != nil {
			c.breaker.Report(gen, callErr != nil && IsRetryableError(callErr), errors.Is(callErr, context.Canceled))
		}
		if callErr == nil {
			return callRaw, callUsage, nil
		}

		lastErr = callErr
		if attempt == c.cfg.MaxRetries || !IsRetryableError(callErr) || ctx.Err() != nil {
			return "", Usage{}, callErr
		}

		wait := backoffDelay(c.cfg.BaseBackoff, c.cfg.MaxBackoff, attempt)
		if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
			return "", Usage{}, sleepErr
		}
	}
	return "", Usage{}, lastErr
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	ticker := time.NewTimer(d)
	defer ticker.Stop()

	select {
	case <-ticker.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func backoffDelay(base, maxDelay time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	delay := base
	for i := 0; i < attempt; i++ {
		if maxDelay > 0 && delay >= maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if maxDelay > 0 && delay > maxDelay {
		delay = maxDelay
	}
	half := delay / 2
	return half + time.Duration(rand.Int64N(int64(delay-half)+1))
}

func DefaultResilientConfig() ResilientConfig {
	return ResilientConfig{
		RPS:                 10,
		Burst:               20,
		PerAttemptTimeout:   8 * time.Second,
		MaxRetries:          3,
		BaseBackoff:         200 * time.Millisecond,
		MaxBackoff:          3 * time.Second,
		BreakerWindow:       60 * time.Second,
		BreakerMinRequests:  20,
		BreakerFailureRatio: 0.50,
		BreakerOpenTimeout:  30 * time.Second,
		BreakerHalfOpenMax:  3,
	}
}

func NewResilientClient(base Client, cfg ResilientConfig) *ResilientClient {
	if cfg.PerAttemptTimeout <= 0 {
		cfg.PerAttemptTimeout = 8 * time.Second
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 200 * time.Millisecond
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 3 * time.Second
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.BreakerWindow <= 0 {
		cfg.BreakerWindow = 60 * time.Second
	}
	if cfg.BreakerMinRequests <= 0 {
		cfg.BreakerMinRequests = 20
	}
	if cfg.BreakerFailureRatio <= 0 {
		cfg.BreakerFailureRatio = 0.50
	}
	if cfg.BreakerOpenTimeout <= 0 {
		cfg.BreakerOpenTimeout = 30 * time.Second
	}
	if cfg.BreakerHalfOpenMax <= 0 {
		cfg.BreakerHalfOpenMax = 3
	}
	if cfg.RPS > 0 && cfg.Burst <= 0 {
		cfg.Burst = max(1, int(math.Ceil(cfg.RPS)))
	}

	var limiter *tokenBucket
	if cfg.RPS > 0 {
		limiter = &tokenBucket{
			rps:    cfg.RPS,
			burst:  float64(cfg.Burst),
			tokens: float64(cfg.Burst),
			last:   time.Now(),
			now:    time.Now,
		}
	}

	breaker := &circuitBreaker{
		window:       cfg.BreakerWindow,
		minRequests:  cfg.BreakerMinRequests,
		failureRatio: cfg.BreakerFailureRatio,
		openTimeout:  cfg.BreakerOpenTimeout,
		halfOpenMax:  cfg.BreakerHalfOpenMax,
		state:        stateClosed,
		windowStart:  time.Now(),
		now:          time.Now,
	}

	return &ResilientClient{
		base:    base,
		cfg:     cfg,
		limiter: limiter,
		breaker: breaker,
		sleep:   sleepWithContext,
	}
}

func (tb *tokenBucket) Wait(ctx context.Context) error {
	for {
		tb.mu.Lock()
		now := tb.now()
		if elapsed := now.Sub(tb.last).Seconds(); elapsed > 0 {
			tb.tokens = min(tb.burst, tb.tokens+elapsed*tb.rps)
			tb.last = now
		}
		if tb.tokens >= 1 {
			tb.tokens -= 1
			tb.mu.Unlock()
			return nil
		}
		need := 1 - tb.tokens
		wait := time.Duration(need / tb.rps * float64(time.Second))
		if wait <= 0 {
			wait = time.Millisecond
		}
		tb.mu.Unlock()
		err := sleepWithContext(ctx, wait)
		if err != nil {
			return err
		}
	}
}

func (cb *circuitBreaker) IsOpen() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == stateOpen && cb.now().Sub(cb.openedAt) < cb.openTimeout {
		return true
	}
	return false
}

func (cb *circuitBreaker) Allow() (uint64, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	switch cb.state {
	case stateClosed:
		if now.Sub(cb.windowStart) >= cb.window {
			cb.windowStart = now
			cb.requests = 0
			cb.failures = 0
			cb.generation++
		}
		return cb.generation, nil
	case stateOpen:
		if now.Sub(cb.openedAt) < cb.openTimeout {
			return 0, ErrCircuitOpen
		}
		cb.state = stateHalfOpen
		cb.generation++
		cb.halfOpenProbes = 1
		cb.halfOpenSuccess = 0
		return cb.generation, nil
	case stateHalfOpen:
		if cb.halfOpenProbes >= cb.halfOpenMax {
			return 0, ErrCircuitOpen
		}
		cb.halfOpenProbes++
		return cb.generation, nil
	}
	return 0, ErrCircuitOpen
}

func (cb *circuitBreaker) Report(gen uint64, upstreamFailed bool, canceled bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if gen != cb.generation {
		return
	}
	if canceled {
		if cb.state == stateHalfOpen && cb.halfOpenProbes > 0 {
			cb.halfOpenProbes--
		}
		return
	}
	switch cb.state {
	case stateClosed:
		cb.requests++
		if upstreamFailed {
			cb.failures++
		}
		if cb.requests >= cb.minRequests && float64(cb.failures)/float64(cb.requests) > cb.failureRatio {
			cb.state = stateOpen
			cb.openedAt = cb.now()
			cb.generation++
		}
	case stateHalfOpen:
		if upstreamFailed {
			cb.state = stateOpen
			cb.openedAt = cb.now()
			cb.generation++
			cb.halfOpenProbes = 0
			cb.halfOpenSuccess = 0
			return
		}
		cb.halfOpenSuccess++
		if cb.halfOpenSuccess >= cb.halfOpenMax {
			cb.state = stateClosed
			cb.generation++
			cb.windowStart = cb.now()
			cb.requests = 0
			cb.failures = 0
			cb.halfOpenProbes = 0
			cb.halfOpenSuccess = 0
		}
	}
}
