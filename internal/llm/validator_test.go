package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type sampleScoreOutput struct {
	Summary      string  `json:"summary"`
	QualityScore float64 `json:"quality_score"`
}

func validateSampleScore(v sampleScoreOutput) error {
	if strings.TrimSpace(v.Summary) == "" {
		return errors.New("summary must not be empty")
	}
	if v.QualityScore < 0 || v.QualityScore > 100 {
		return fmt.Errorf("quality_score %.2f out of [0,100]", v.QualityScore)
	}
	return nil
}

func TestChatTyped_FirstAttemptSuccessAndCodeFence(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			return "```json\n{\"summary\":\"Go workflow\",\"quality_score\":82}\n```",
				Usage{PromptTokens: 40, CompletionTokens: 15}, nil
		},
	}

	got, usage, err := ChatTyped(context.Background(), fake, ChatRequest{Model: "m", UserPrompt: "u"}, validateSampleScore)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got.Summary != "Go workflow" || got.QualityScore != 82 {
		t.Fatalf("unexpected result: %+v", got)
	}
	if usage.PromptTokens != 40 || usage.CompletionTokens != 15 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	if fake.n.Load() != 1 {
		t.Fatalf("expected 1 call without repair, got %d", fake.n.Load())
	}
}

func TestChatTyped_RepairAfterBrokenJSON(t *testing.T) {
	var secondPrompt string
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			if call == 1 {
				return "{broken json", Usage{PromptTokens: 50, CompletionTokens: 10}, nil
			}
			secondPrompt = req.UserPrompt
			return `{"summary":"repaired summary","quality_score":75}`, Usage{PromptTokens: 80, CompletionTokens: 18}, nil
		},
	}

	got, usage, err := ChatTyped(context.Background(), fake, ChatRequest{Model: "m", UserPrompt: "summarize note"}, validateSampleScore)
	if err != nil {
		t.Fatalf("expected repair success, got err: %v", err)
	}
	if got.Summary != "repaired summary" || got.QualityScore != 75 {
		t.Fatalf("unexpected repaired output: %+v", got)
	}
	if usage.PromptTokens != 130 || usage.CompletionTokens != 28 {
		t.Fatalf("expected accumulated usage {130 28}, got %+v", usage)
	}
	if fake.n.Load() != 2 {
		t.Fatalf("expected 2 calls, got %d", fake.n.Load())
	}
	if !strings.Contains(secondPrompt, "{broken json") || !strings.Contains(secondPrompt, "invalid json") {
		t.Fatalf("repair prompt missing bad output or error reason: %q", secondPrompt)
	}
}

func TestChatTyped_RepairAfterBusinessRuleError(t *testing.T) {
	var secondPrompt string
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			if call == 1 {
				return `{"summary":"ok","quality_score":999}`, Usage{PromptTokens: 30, CompletionTokens: 10}, nil
			}
			secondPrompt = req.UserPrompt
			return `{"summary":"ok","quality_score":88}`, Usage{PromptTokens: 60, CompletionTokens: 12}, nil
		},
	}

	got, usage, err := ChatTyped(context.Background(), fake, ChatRequest{Model: "m", UserPrompt: "score note"}, validateSampleScore)
	if err != nil {
		t.Fatalf("expected repair success, got err: %v", err)
	}
	if got.QualityScore != 88 || usage.PromptTokens != 90 || usage.CompletionTokens != 22 {
		t.Fatalf("unexpected got=%+v usage=%+v", got, usage)
	}
	if !strings.Contains(secondPrompt, "out of [0,100]") {
		t.Fatalf("repair prompt missing business error detail: %q", secondPrompt)
	}
}

func TestChatTyped_FailsAfterSingleRepair(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			return `{"summary":"","quality_score":50}`, Usage{PromptTokens: 20, CompletionTokens: 5}, nil
		},
	}

	_, usage, err := ChatTyped(context.Background(), fake, ChatRequest{Model: "m", UserPrompt: "u"}, validateSampleScore)
	if !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed, got %v", err)
	}
	if fake.n.Load() != 2 {
		t.Fatalf("must cap at 1 repair (2 total calls), got %d", fake.n.Load())
	}
	if usage.PromptTokens != 40 || usage.CompletionTokens != 10 {
		t.Fatalf("expected accumulated usage {40 10}, got %+v", usage)
	}
}

func TestChatTyped_ClientErrorDoesNotTriggerRepair(t *testing.T) {
	fake := &fakeClient{
		fn: func(ctx context.Context, req ChatRequest, call int) (string, Usage, error) {
			return "", Usage{}, ErrCircuitOpen
		},
	}

	_, _, err := ChatTyped(context.Background(), fake, ChatRequest{Model: "m", UserPrompt: "u"}, validateSampleScore)
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen passthrough, got %v", err)
	}
	if fake.n.Load() != 1 {
		t.Fatalf("underlying client error must not trigger repair, got %d calls", fake.n.Load())
	}
}
