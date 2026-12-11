package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
)

type ChatRequest struct {
	Model          string
	SystemPrompt   string
	UserPrompt     string
	JSONSchemaName string
	JSONSchema     map[string]any
	Temperature    float32
}

type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

type Client interface {
	ChatJSON(ctx context.Context, req ChatRequest) (rawJSON string, usage Usage, err error)
}

type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("llm api error (status=%d): %s", e.StatusCode, e.Message)
}

func (e *APIError) IsRetryable() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= http.StatusInternalServerError && e.StatusCode < 600)
}

func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	// 调用方主动取消
	if errors.Is(err, context.Canceled) {
		return false
	}
	// 单次请求超时
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// 上游 HTTP
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsRetryable()
	}
	// 底层网络超时等瞬时网络错
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
