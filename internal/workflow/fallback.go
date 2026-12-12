package workflow

import (
	"XFeedSystem/internal/llm"
	"XFeedSystem/internal/pkg/cursor"
	"context"
	"errors"
	"fmt"
	"strings"
)

type fallbackTagRule struct {
	tag      string
	keywords []string
}

var fallbackTagRules = []fallbackTagRule{
	{tag: "go", keywords: []string{"golang", "go语言", "gin", "gorm"}},
	{tag: "redis", keywords: []string{"redis", "stream"}},
	{tag: "mysql", keywords: []string{"mysql", "sql"}},
	{tag: "ai", keywords: []string{"llm", "openai", "大模型", "workflow"}},
	{tag: "backend", keywords: []string{"后端", "微服务", "并发", "缓存"}},
}

func applyFallback(res *Result, title, plainText string, err error) {
	if res == nil {
		return
	}
	res.AIStatus = AIStatusDegraded
	res.RunStatus = RunStatusDegraded
	res.QualityScore = 50.0

	summary := cursor.BuildSummary(plainText, 47)
	if summary == "" {
		summary = cursor.BuildSummary(strings.TrimSpace(title), 47)
	}
	res.Summary = summary

	res.Tags = fallbackTags(title, plainText)

	res.DegradeReason = classifyDegradeReason(err)
	if err != nil {
		res.ErrorMessage = truncateRunes(err.Error(), 500)
	}
}

func classifyDegradeReason(err error) string {
	if err == nil {
		return "unknown"
	}
	if errors.Is(err, llm.ErrCircuitOpen) {
		return "circuit_open"
	}
	if errors.Is(err, llm.ErrValidationFailed) {
		return "validation_failed"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("api_status_%d", apiErr.StatusCode)
	}
	return "llm_error"
}

func fallbackTags(title, plainText string) []string {
	text := strings.ToLower(strings.TrimSpace(title) + " " + plainText)
	tags := make([]string, 0, 3)

	for _, rule := range fallbackTagRules {
		for _, kw := range rule.keywords {
			if strings.Contains(text, kw) {
				tags = append(tags, rule.tag)
				break
			}
		}
		if len(tags) >= 3 {
			break
		}
	}
	if len(tags) == 0 {
		return []string{"general"}
	}
	return tags
}

func truncateRunes(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 {
		return ""
	}
	if runes := []rune(s); len(runes) > maxLen {
		return string(runes[:maxLen]) + "..."
	}
	return s
}
