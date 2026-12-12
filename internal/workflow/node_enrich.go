package workflow

import (
	"XFeedSystem/internal/llm"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"unicode/utf8"
)

type enrichOutput struct {
	Tags         []string
	Summary      string
	QualityScore float64
}

type tagsOutput struct {
	Tags []string `json:"tags"`
}
type summaryScoreOutput struct {
	Summary      string  `json:"summary"`
	QualityScore float64 `json:"quality_score"`
}

const (
	minTagCount   = 1
	maxTagCount   = 5
	maxTagRuneLen = 20
)

const tagsSystemPrompt = `You are a content tagging assistant for a community platform.
Extract 1 to 5 concise topic tags from the note's title and content.
Return ONLY a single valid JSON object with no markdown fences and no extra text:
{
  "tags": ["tag1", "tag2"]
}
Rules:
- Provide 1 to 5 unique tags.
- Each tag must be concise (no "#" prefix, at most 20 characters).`

const summaryScoreSystemPrompt = `You are a content editor for a community platform.
Generate a concise summary (within 50 Chinese characters or 200 characters) and a cold-start quality score from 0 to 100.
Return ONLY a single valid JSON object with no markdown fences and no extra text:
{
  "summary": "brief summary",
  "quality_score": 75.0
}
Rules:
- "summary" must be non-empty.
- "quality_score" must be a number between 0 and 100.`

func tagsJSONSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"tags"},
		"properties": map[string]any{
			"tags": map[string]any{
				"type":     "array",
				"minItems": minTagCount,
				"maxItems": maxTagCount,
				"items":    map[string]any{"type": "string"},
			},
		},
	}
}

func summaryScoreJSONSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"summary", "quality_score"},
		"properties": map[string]any{
			"summary": map[string]any{
				"type": "string",
			},
			"quality_score": map[string]any{
				"type":    "number",
				"minimum": 0,
				"maximum": 100,
			},
		},
	}
}

func buildEnrichUserPrompt(title, plainText string) string {
	return fmt.Sprintf("Title: %s\nContent: %s", strings.TrimSpace(title), truncateRunes(plainText, 2000))
}

func buildTagsRequest(model, title, plainText string) llm.ChatRequest {
	return llm.ChatRequest{
		Model:          model,
		Temperature:    0.2,
		JSONSchemaName: "tags",
		JSONSchema:     tagsJSONSchema(),
		SystemPrompt:   tagsSystemPrompt,
		UserPrompt:     buildEnrichUserPrompt(title, plainText),
	}
}

func buildSummaryScoreRequest(model, title, plainText string) llm.ChatRequest {
	return llm.ChatRequest{
		Model:          model,
		Temperature:    0.2,
		JSONSchemaName: "summary_score",
		JSONSchema:     summaryScoreJSONSchema(),
		SystemPrompt:   summaryScoreSystemPrompt,
		UserPrompt:     buildEnrichUserPrompt(title, plainText),
	}
}

func normalizeTags(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		t := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(item), "#"))
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

func validateTagsOutput(out tagsOutput) error {
	tags := normalizeTags(out.Tags)
	if len(tags) < minTagCount || len(tags) > maxTagCount {
		return fmt.Errorf("tags count %d out of [%d,%d]", len(tags), minTagCount, maxTagCount)
	}
	for _, t := range tags {
		if utf8.RuneCountInString(t) > maxTagRuneLen {
			return fmt.Errorf("tag %q exceeds %d runes", t, maxTagRuneLen)
		}
	}
	return nil
}
func validateSummaryScoreOutput(out summaryScoreOutput) error {
	if strings.TrimSpace(out.Summary) == "" {
		return errors.New("summary must not be empty")
	}
	if math.IsInf(out.QualityScore, 0) || math.IsNaN(out.QualityScore) || out.QualityScore > 100 || out.QualityScore < 0 {
		return fmt.Errorf("quality_score %v out of [0,100]", out.QualityScore)
	}
	return nil
}

func (e *Engine) runEnrich(ctx context.Context, title, plainText string) (enrichOutput, llm.Usage, error) {
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var errOnce sync.Once
	var firstErr error

	recordErr := func(err error) {
		errOnce.Do(func() { firstErr = err; cancel() })
	}

	var (
		tagsOut   tagsOutput
		tagsUsage llm.Usage
		sumOut    summaryScoreOutput
		sumUsage  llm.Usage
	)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		req := buildTagsRequest(e.cfg.SmallModel, title, plainText)
		out, usage, err := llm.ChatTyped(subCtx, e.client, req, validateTagsOutput)
		tagsUsage = usage
		if err != nil {
			recordErr(err)
			return
		}
		tagsOut = out
	}()
	go func() {
		defer wg.Done()
		req := buildSummaryScoreRequest(e.cfg.SmallModel, title, plainText)
		out, usage, err := llm.ChatTyped(subCtx, e.client, req, validateSummaryScoreOutput)
		sumUsage = usage
		if err != nil {
			recordErr(err)
			return
		}
		sumOut = out
	}()

	wg.Wait()

	totalUsage := llm.Usage{
		PromptTokens:     tagsUsage.PromptTokens + sumUsage.PromptTokens,
		CompletionTokens: tagsUsage.CompletionTokens + sumUsage.CompletionTokens,
	}

	if firstErr != nil {
		if ctx.Err() != nil {
			return enrichOutput{}, totalUsage, ctx.Err()
		}
		return enrichOutput{}, totalUsage, firstErr
	}
	return enrichOutput{
		Tags:         normalizeTags(tagsOut.Tags),
		Summary:      truncateRunes(sumOut.Summary, 250),
		QualityScore: sumOut.QualityScore,
	}, totalUsage, nil
}
