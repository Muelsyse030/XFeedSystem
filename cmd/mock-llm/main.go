package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatJSONSchema struct {
	Name string `json:"name"`
}

type chatResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *chatJSONSchema `json:"json_schema,omitempty"`
}

type chatReq struct {
	Model          string              `json:"model"`
	Messages       []chatMessage       `json:"messages"`
	ResponseFormat *chatResponseFormat `json:"response_format,omitempty"`
}

type mockConfig struct {
	Addr        string
	Down        bool
	MinLatency  time.Duration
	MaxLatency  time.Duration
	ErrorRate   float64
	BadJSONRate float64
}

type chatResp struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func loadConfig() mockConfig {
	minLat, maxLat := parseLatencyEnv("MOCK_LATENCY_MS")
	return mockConfig{
		Addr:        envOrDefault("MOCK_LLM_ADDR", ":18081"),
		Down:        parseBoolEnv("MOCK_DOWN"),
		MinLatency:  minLat,
		MaxLatency:  maxLat,
		ErrorRate:   parseRateEnv("MOCK_ERROR_RATE"),
		BadJSONRate: parseRateEnv("MOCK_BAD_JSON_RATE"),
	}
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseBoolEnv(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

func parseRateEnv(key string) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

func parseLatencyEnv(key string) (time.Duration, time.Duration) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, 0
	}
	parts := strings.Split(v, ",")
	minMs, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || minMs < 0 {
		minMs = 0
	}
	maxMs := minMs
	if len(parts) >= 2 {
		if parsed, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
			maxMs = parsed
		}
	}
	if maxMs < minMs {
		maxMs = minMs
	}
	return time.Duration(minMs) * time.Millisecond, time.Duration(maxMs) * time.Millisecond
}

func main() {
	cfg := loadConfig()
	srv := &http.Server{
		Addr:    cfg.Addr,
		Handler: newMux(cfg),
	}

	go func() {
		log.Printf("mock-llm listening on %s (down=%v latency=%s..%s error_rate=%.2f bad_json_rate=%.2f)",
			cfg.Addr, cfg.Down, cfg.MinLatency, cfg.MaxLatency, cfg.ErrorRate, cfg.BadJSONRate)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("mock-llm listen failed: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	log.Printf("mock-llm received signal %v, shutting down...", sig)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("mock-llm shutdown error: %v", err)
	}
	log.Printf("mock-llm stopped")
}

func newMux(cfg mockConfig) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()

		var req chatReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request json: "+err.Error())
			return
		}
		if !sleepWithContext(r.Context(), cfg.MinLatency, cfg.MaxLatency) {
			return
		}
		if cfg.Down {
			writeError(w, http.StatusServiceUnavailable, "mock upstream down")
			return
		}
		if cfg.ErrorRate > 0 && rand.Float64() < cfg.ErrorRate {
			if rand.IntN(2) == 0 {
				writeError(w, http.StatusTooManyRequests, "too many requests")
				return
			}
			writeError(w, http.StatusBadGateway, "502 bad gateway")
			return
		}
		userText := extractUserText(req.Messages)
		promptTokens := estimateTokens(userText)
		if cfg.BadJSONRate > 0 && rand.Float64() < cfg.BadJSONRate {
			badContent := "{broken json"
			if rand.IntN(2) == 0 {
				badContent = `{"decision":"INVALID","confidence":2.5,"tags":[],"summary":"","quality_score":999}`
			}
			writeChatResponse(w, badContent, promptTokens, 8)
			return
		}
		schemaName := ""
		if req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil {
			schemaName = req.ResponseFormat.JSONSchema.Name
		}
		content := buildMockContent(schemaName, userText)
		writeChatResponse(w, content, promptTokens, estimateTokens(content))
	})

	return mux
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": msg},
	})
}

func sleepWithContext(ctx context.Context, minLat, maxLat time.Duration) bool {
	if minLat < 0 {
		minLat = 0
	}
	if maxLat < minLat {
		maxLat = minLat
	}
	if maxLat == 0 {
		return true
	}
	delay := minLat
	if maxLat > minLat {
		delay += time.Duration(rand.Int64N(int64(maxLat-minLat) + 1))
	}
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}

}

func writeChatResponse(w http.ResponseWriter, content string, promptTokens, completionTokens int) {
	var resp chatResp
	resp.Choices = []struct {
		Message chatMessage `json:"message"`
	}{
		{Message: chatMessage{Role: "assistant", Content: content}},
	}
	resp.Usage.PromptTokens = promptTokens
	resp.Usage.CompletionTokens = completionTokens
	writeJSON(w, http.StatusOK, resp)
}

func extractUserText(msgs []chatMessage) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n")
}

func estimateTokens(text string) int {
	n := len([]rune(strings.TrimSpace(text))) / 2
	if n < 1 {
		return 1
	}
	return n
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func buildMockContent(schemaName, userText string) string {
	var out any

	switch strings.ToLower(strings.TrimSpace(schemaName)) {
	case "audit":
		switch {
		case strings.Contains(userText, "[mock:reject]"):
			out = map[string]any{
				"decision":   "REJECT",
				"confidence": 0.96,
				"reason":     "mock rule reject",
			}
		case strings.Contains(userText, "[mock:uncertain]"):
			out = map[string]any{
				"decision":   "UNCERTAIN",
				"confidence": 0.55,
				"reason":     "mock uncertain",
			}
		default:
			out = map[string]any{
				"decision":   "PASS",
				"confidence": 0.95,
				"reason":     "ok",
			}
		}

	case "tags":
		out = map[string]any{
			"tags": []string{"mock", "go"},
		}

	case "summary_score":
		summary := strings.Join(strings.Fields(userText), " ")
		if runes := []rune(summary); len(runes) > 47 {
			summary = string(runes[:47]) + "..."
		}
		if summary == "" {
			summary = "mock summary"
		}
		out = map[string]any{
			"summary":       summary,
			"quality_score": 75.0,
		}

	default:
		out = map[string]any{"ok": true}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return `{"ok":false}`
	}
	return string(raw)
}
