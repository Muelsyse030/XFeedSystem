package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrValidationFailed = errors.New("llm structured output validation failed")

const maxRepairSampleRunes = 1000

// ChatTyped 调用 LLM 并将返回的 JSON 解析、校验为强类型 T。
// 仅当 JSON 解析失败或 validate 业务校验失败时，自动携带错误信息触发 1 次自修复；
// 网络错误、API 错误、熔断或上下文取消会直接返回，不触发自修复。
func ChatTyped[T any](ctx context.Context, client Client, req ChatRequest, validate func(T) error) (T, Usage, error) {
	var zero T
	if client == nil {
		return zero, Usage{}, errors.New("llm client is nil")
	}

	raw1, usage1, err := client.ChatJSON(ctx, req)
	if err != nil {
		return zero, usage1, err
	}
	out1, parseErr := parseAndValidate(raw1, validate)
	if parseErr == nil {
		return out1, usage1, nil
	}
	repairReq := req
	repairReq.UserPrompt = buildRepairPrompt(req.UserPrompt, raw1, parseErr)

	raw2, usage2, err := client.ChatJSON(ctx, repairReq)
	totalUsage := addUsage(usage1, usage2)
	if err != nil {
		return zero, totalUsage, err
	}
	out2, parseErr2 := parseAndValidate(raw2, validate)
	if parseErr2 != nil {
		return zero, totalUsage, fmt.Errorf("%w: %v", ErrValidationFailed, parseErr2)
	}
	return out2, totalUsage, nil
}

func parseAndValidate[T any](raw string, validate func(T) error) (T, error) {
	var out T
	cleaned := stripCodeFence(raw)
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		var zero T
		return zero, fmt.Errorf("invalid json: %w", err)
	}
	if validate != nil {
		if err := validate(out); err != nil {
			var zero T
			return zero, fmt.Errorf("validation rule failed: %w", err)
		}
	}
	return out, nil
}

func stripCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[idx+1:]
	} else {
		s = strings.TrimPrefix(s, "```")
	}
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSuffix(s, "```")
	}
	return strings.TrimSpace(s)
}

func buildRepairPrompt(originalPrompt, badOutput string, reason error) string {
	sample := strings.TrimSpace(badOutput)
	if runes := []rune(sample); len(runes) > maxRepairSampleRunes {
		sample = string(runes[:maxRepairSampleRunes]) + "...(truncated)"
	}
	return fmt.Sprintf(
		"%s\n\n[FORMAT REPAIR REQUIRED]\nYour previous output failed validation.\nPrevious output:\n%s\n\nValidation error:\n%s\n\nPlease return ONLY a single valid JSON object that strictly satisfies all schema and field constraints. Do not include markdown fences or any extra explanation.",
		originalPrompt,
		sample,
		reason.Error(),
	)
}

func addUsage(a, b Usage) Usage {
	return Usage{
		PromptTokens:     a.PromptTokens + b.PromptTokens,
		CompletionTokens: a.CompletionTokens + b.CompletionTokens,
	}
}
