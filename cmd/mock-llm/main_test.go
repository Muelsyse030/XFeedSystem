package main

import (
	"XFeedSystem/internal/llm"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMockLLM_Health(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{}))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health err: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode health body err: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("body = %v, want status=ok", body)
	}
}

func TestMockLLM_WithOpenAIClient_NormalFlows(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{}))
	defer srv.Close()

	client := llm.NewOpenAIClient(srv.URL, "mock-key", srv.Client())
	dummySchema := map[string]any{"type": "object"}

	// 1) audit PASS
	raw, usage, err := client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:          "mock-small",
		UserPrompt:     "normal tech post",
		JSONSchemaName: "audit",
		JSONSchema:     dummySchema,
	})
	if err != nil {
		t.Fatalf("audit PASS err: %v", err)
	}
	var auditRes struct {
		Decision   string  `json:"decision"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(raw), &auditRes); err != nil {
		t.Fatalf("unmarshal audit PASS: %v (raw=%q)", err, raw)
	}
	if auditRes.Decision != "PASS" || auditRes.Confidence < 0.8 {
		t.Fatalf("unexpected audit PASS result: %+v", auditRes)
	}
	if usage.PromptTokens <= 0 || usage.CompletionTokens <= 0 {
		t.Fatalf("expected positive usage, got %+v", usage)
	}

	// 2) audit REJECT
	raw, _, err = client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:          "mock-small",
		UserPrompt:     "[mock:reject] bad content",
		JSONSchemaName: "audit",
		JSONSchema:     dummySchema,
	})
	if err != nil {
		t.Fatalf("audit REJECT err: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &auditRes); err != nil || auditRes.Decision != "REJECT" {
		t.Fatalf("expected REJECT, got raw=%q err=%v", raw, err)
	}

	// 3) audit UNCERTAIN
	raw, _, err = client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:          "mock-small",
		UserPrompt:     "[mock:uncertain] borderline",
		JSONSchemaName: "audit",
		JSONSchema:     dummySchema,
	})
	if err != nil {
		t.Fatalf("audit UNCERTAIN err: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &auditRes); err != nil || auditRes.Decision != "UNCERTAIN" || auditRes.Confidence >= 0.8 {
		t.Fatalf("expected UNCERTAIN low confidence, got raw=%q err=%v", raw, err)
	}

	// 4) tags
	raw, _, err = client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:          "mock-small",
		UserPrompt:     "go concurrency tutorial",
		JSONSchemaName: "tags",
		JSONSchema:     dummySchema,
	})
	if err != nil {
		t.Fatalf("tags err: %v", err)
	}
	var tagsRes struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(raw), &tagsRes); err != nil || len(tagsRes.Tags) == 0 {
		t.Fatalf("expected non-empty tags, got raw=%q err=%v", raw, err)
	}

	// 5) summary_score
	raw, _, err = client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:          "mock-small",
		UserPrompt:     "  这是一篇关于 Go 异步工作流的实战笔记  ",
		JSONSchemaName: "summary_score",
		JSONSchema:     dummySchema,
	})
	if err != nil {
		t.Fatalf("summary_score err: %v", err)
	}
	var sumRes struct {
		Summary      string  `json:"summary"`
		QualityScore float64 `json:"quality_score"`
	}
	if err := json.Unmarshal([]byte(raw), &sumRes); err != nil {
		t.Fatalf("unmarshal summary_score err: %v", err)
	}
	if sumRes.Summary == "" || sumRes.QualityScore != 75.0 {
		t.Fatalf("unexpected summary_score: %+v", sumRes)
	}
}

func TestMockLLM_FaultInjection_Down(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{Down: true}))
	defer srv.Close()

	client := llm.NewOpenAIClient(srv.URL, "", srv.Client())
	_, _, err := client.ChatJSON(context.Background(), llm.ChatRequest{
		Model:      "mock-small",
		UserPrompt: "hello",
	})
	if err == nil {
		t.Fatal("expected error when Down=true, got nil")
	}
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected *llm.APIError 503, got %T (%v)", err, err)
	}
	if !llm.IsRetryableError(err) {
		t.Fatalf("503 should be retryable: %v", err)
	}
	// Ensure response wasn't corrupted by falling through after writeError
	if strings.Contains(apiErr.Message, "choices") {
		t.Fatalf("unexpected fallthrough content in error message: %q", apiErr.Message)
	}
}

func TestMockLLM_FaultInjection_ErrorRate(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{ErrorRate: 1.0}))
	defer srv.Close()

	client := llm.NewOpenAIClient(srv.URL, "", srv.Client())
	seen429, seen502 := false, false
	for i := 0; i < 20; i++ {
		_, _, err := client.ChatJSON(context.Background(), llm.ChatRequest{
			Model:      "mock-small",
			UserPrompt: "hello",
		})
		var apiErr *llm.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("iter %d: expected *llm.APIError, got %v", i, err)
		}
		if apiErr.StatusCode != http.StatusTooManyRequests && apiErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("iter %d: status = %d, want 429 or 502", i, apiErr.StatusCode)
		}
		if !llm.IsRetryableError(err) {
			t.Fatalf("iter %d: status %d must be retryable", i, apiErr.StatusCode)
		}
		if apiErr.StatusCode == http.StatusTooManyRequests {
			seen429 = true
		}
		if apiErr.StatusCode == http.StatusBadGateway {
			seen502 = true
		}
	}
	if !seen429 || !seen502 {
		t.Fatalf("expected both 429 and 502 over 20 trials, got seen429=%v seen502=%v", seen429, seen502)
	}
}

func TestMockLLM_FaultInjection_BadJSON(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{BadJSONRate: 1.0}))
	defer srv.Close()

	client := llm.NewOpenAIClient(srv.URL, "", srv.Client())
	for i := 0; i < 10; i++ {
		raw, _, err := client.ChatJSON(context.Background(), llm.ChatRequest{
			Model:          "mock-small",
			UserPrompt:     "hello",
			JSONSchemaName: "audit",
			JSONSchema:     map[string]any{"type": "object"},
		})
		if err != nil {
			t.Fatalf("iter %d: expected HTTP 200 with bad content, got err=%v", i, err)
		}
		if raw != "{broken json" && !strings.Contains(raw, `"decision":"INVALID"`) {
			t.Fatalf("iter %d: unexpected bad json content %q", i, raw)
		}
	}
}

func TestMockLLM_FaultInjection_LatencyAndTimeout(t *testing.T) {
	srv := httptest.NewServer(newMux(mockConfig{
		MinLatency: 300 * time.Millisecond,
		MaxLatency: 300 * time.Millisecond,
	}))
	defer srv.Close()

	client := llm.NewOpenAIClient(srv.URL, "", srv.Client())
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := client.ChatJSON(ctx, llm.ChatRequest{
		Model:      "mock-small",
		UserPrompt: "slow test",
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if !llm.IsRetryableError(err) {
		t.Fatalf("timeout error should be retryable: %v", err)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}
