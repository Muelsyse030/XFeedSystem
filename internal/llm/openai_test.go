package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAIClient_ChatJSON_SuccessWithSchema(t *testing.T) {
	var gotPath, gotMethod, gotContentType, gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{"message": {"role": "assistant", "content": "{\"decision\":\"PASS\",\"confidence\":0.95}"}}],
			"usage": {"prompt_tokens": 120, "completion_tokens": 25}
		}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL+"/", "test-api-key", srv.Client())
	raw, usage, err := client.ChatJSON(context.Background(), ChatRequest{
		Model:          "deepseek-chat",
		SystemPrompt:   "You are an auditor.",
		UserPrompt:     "hello world",
		JSONSchemaName: "audit_result",
		JSONSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"decision": map[string]any{"type": "string"},
			},
		},
		Temperature: 0.2,
	})
	if err != nil {
		t.Fatalf("ChatJSON returned unexpected error: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotAuth != "Bearer test-api-key" {
		t.Fatalf("Authorization = %q, want Bearer test-api-key", gotAuth)
	}
	if gotBody["model"] != "deepseek-chat" {
		t.Fatalf("model = %v, want deepseek-chat", gotBody["model"])
	}
	msgs, ok := gotBody["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages = %#v, want 2 items", gotBody["messages"])
	}
	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_schema" {
		t.Fatalf("response_format = %#v, want json_schema", gotBody["response_format"])
	}
	js, ok := rf["json_schema"].(map[string]any)
	if !ok || js["name"] != "audit_result" || js["strict"] != true {
		t.Fatalf("json_schema = %#v, want name=audit_result strict=true", rf["json_schema"])
	}
	if raw != `{"decision":"PASS","confidence":0.95}` {
		t.Fatalf("raw = %q", raw)
	}
	if usage.PromptTokens != 120 || usage.CompletionTokens != 25 {
		t.Fatalf("usage = %+v, want {120 25}", usage)
	}
}

func TestOpenAIClient_ChatJSON_BaseURLWithV1AndJSONObject(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL+"/v1/", "", srv.Client())
	raw, _, err := client.ChatJSON(context.Background(), ChatRequest{
		Model:      "mock-model",
		UserPrompt: "ping",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization header, got %q", gotAuth)
	}
	msgs, ok := gotBody["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages = %#v, want 1 user message", gotBody["messages"])
	}
	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Fatalf("response_format = %#v, want json_object", gotBody["response_format"])
	}
	if raw != `{"ok":true}` {
		t.Fatalf("raw = %q", raw)
	}
}

func TestOpenAIClient_ChatJSON_DisableJSONSchemaFallsBackToJSONObject(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL, "key", srv.Client())
	client.SetUseJSONSchema(false)
	_, _, err := client.ChatJSON(context.Background(), ChatRequest{
		Model:          "deepseek-chat",
		UserPrompt:     "test",
		JSONSchemaName: "audit",
		JSONSchema:     map[string]any{"type": "object"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Fatalf("expected json_object fallback when UseJSONSchema=false, got %#v", gotBody["response_format"])
	}
}

func TestOpenAIClient_ChatJSON_APIErrorRetryability(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		body          string
		wantMsg       string
		wantRetryable bool
	}{
		{
			name:          "429 openai json error",
			status:        http.StatusTooManyRequests,
			body:          `{"error":{"message":"rate limit exceeded"}}`,
			wantMsg:       "rate limit exceeded",
			wantRetryable: true,
		},
		{
			name:          "502 plain text error",
			status:        http.StatusBadGateway,
			body:          "upstream bad gateway",
			wantMsg:       "upstream bad gateway",
			wantRetryable: true,
		},
		{
			name:          "400 client error not retryable",
			status:        http.StatusBadRequest,
			body:          `{"error":{"message":"invalid model"}}`,
			wantMsg:       "invalid model",
			wantRetryable: false,
		},
		{
			name:          "401 unauthorized not retryable",
			status:        http.StatusUnauthorized,
			body:          `{"error":{"message":"invalid api key"}}`,
			wantMsg:       "invalid api key",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := NewOpenAIClient(srv.URL, "key", srv.Client())
			_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
			if err == nil {
				t.Fatalf("expected error for status %d, got nil", tc.status)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %T (%v)", err, err)
			}
			if apiErr.StatusCode != tc.status {
				t.Fatalf("StatusCode = %d, want %d", apiErr.StatusCode, tc.status)
			}
			if apiErr.Message != tc.wantMsg {
				t.Fatalf("Message = %q, want %q", apiErr.Message, tc.wantMsg)
			}
			if got := IsRetryableError(err); got != tc.wantRetryable {
				t.Fatalf("IsRetryableError = %v, want %v", got, tc.wantRetryable)
			}
		})
	}
}

func TestOpenAIClient_ChatJSON_EmptyAndInvalidResponse(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty choices", `{"choices":[]}`},
		{"blank content", `{"choices":[{"message":{"role":"assistant","content":"   "}}]}`},
		{"invalid json", `not-json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := NewOpenAIClient(srv.URL, "", srv.Client())
			_, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m", UserPrompt: "u"})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if strings.Contains(err.Error(), "%!w") {
				t.Fatalf("malformed error string: %v", err)
			}
			if IsRetryableError(err) {
				t.Fatalf("expected non-retryable error for %s, got retryable (%v)", tc.name, err)
			}
		})
	}
}

func TestOpenAIClient_ChatJSON_ValidationAndContext(t *testing.T) {
	client := NewOpenAIClient("", "", nil)
	if _, _, err := client.ChatJSON(context.Background(), ChatRequest{Model: "m"}); err == nil {
		t.Fatal("expected error when baseURL is empty")
	}

	client = NewOpenAIClient("http://127.0.0.1:1", "", nil)
	if _, _, err := client.ChatJSON(context.Background(), ChatRequest{}); err == nil {
		t.Fatal("expected error when model is empty")
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	slowClient := NewOpenAIClient(slowSrv.URL, "", slowSrv.Client())

	// 超时应可重试
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelTimeout()
	_, _, err := slowClient.ChatJSON(timeoutCtx, ChatRequest{Model: "m", UserPrompt: "u"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if !IsRetryableError(err) {
		t.Fatalf("timeout error should be retryable: %v", err)
	}

	// 主动取消不可重试
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = slowClient.ChatJSON(cancelCtx, ChatRequest{Model: "m", UserPrompt: "u"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected Canceled, got %v", err)
	}
	if IsRetryableError(err) {
		t.Fatalf("canceled error must not be retryable: %v", err)
	}
}
