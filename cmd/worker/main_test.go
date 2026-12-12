package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"XFeedSystem/internal/events"
	"XFeedSystem/internal/llm"
	"XFeedSystem/internal/model"
	"XFeedSystem/internal/pkg/logger"
	"XFeedSystem/internal/repo"
	"XFeedSystem/internal/service"
	"XFeedSystem/internal/workflow"
)

func init() {
	logger.Init("error")
}

type fakeNoteRepo struct {
	repo.NoteRepo // embed interface for uncalled methods
	notes         map[int64]*model.Note

	updatedStatus string
	updatedResult *model.AiReviewResult
	updateCalls   int
	runs          []*model.AIWorkflowRun
}

func (f *fakeNoteRepo) GetByID(ctx context.Context, id int64) (*model.Note, error) {
	n, ok := f.notes[id]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *n
	return &cp, nil
}

func (f *fakeNoteRepo) UpdateAIStatusAndPublishi(ctx context.Context, noteID int64, authorID int64, aistatus string, airesult *model.AiReviewResult) (bool, error) {
	f.updateCalls++
	f.updatedStatus = aistatus
	f.updatedResult = airesult
	if n, ok := f.notes[noteID]; ok {
		n.AIStatus = aistatus
	}
	return true, nil
}

func (f *fakeNoteRepo) CreateAIWorkflowRun(ctx context.Context, run *model.AIWorkflowRun) error {
	cp := *run
	f.runs = append(f.runs, &cp)
	return nil
}

type fakeLocker struct {
	mu   sync.Mutex
	keys map[string]bool
}

func newFakeLocker() *fakeLocker {
	return &fakeLocker{keys: make(map[string]bool)}
}

func (l *fakeLocker) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys[key] {
		return false, nil
	}
	l.keys[key] = true
	return true, nil
}

func (l *fakeLocker) Delete(ctx context.Context, keys ...string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.keys, k)
	}
	return nil
}

type fakeDLQ struct {
	entries []map[string]any
}

func (d *fakeDLQ) Push(ctx context.Context, values map[string]any) error {
	d.entries = append(d.entries, values)
	return nil
}

type stubLLMClient struct {
	fn func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error)
}

func (s *stubLLMClient) ChatJSON(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
	return s.fn(ctx, req)
}

func TestAiHandler_PassedAndIdempotentDuplicateSkip(t *testing.T) {
	nr := &fakeNoteRepo{
		notes: map[int64]*model.Note{
			101: {
				ID:            101,
				AuthorID:      7,
				Title:         "Go 并发实践",
				Content:       "<p>  Redis Stream + Outbox  </p>",
				ContentFormat: service.ContentFormatRich,
				Status:        model.NoteStatusPublished,
				AIStatus:      model.NoteAIStatusPending,
			},
		},
	}
	locker := newFakeLocker()
	dlq := &fakeDLQ{}
	client := &stubLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			switch req.JSONSchemaName {
			case "audit":
				return `{"decision":"PASS","confidence":0.95,"reason":"ok"}`, llm.Usage{PromptTokens: 20, CompletionTokens: 5}, nil
			case "tags":
				return `{"tags":["go","redis"]}`, llm.Usage{PromptTokens: 15, CompletionTokens: 4}, nil
			case "summary_score":
				return `{"summary":"Go 与 Redis 异步实战","quality_score":86}`, llm.Usage{PromptTokens: 18, CompletionTokens: 6}, nil
			default:
				return "", llm.Usage{}, errors.New("unexpected schema")
			}
		},
	}

	eng := workflow.NewEngine(client, nil, workflow.DefaultConfig())
	h := AiHandler(nr, locker, dlq, eng)

	payload := events.Payload{EventID: 555, NoteID: 101, AuthorID: 7}
	if err := h(context.Background(), events.NoteCreated, payload); err != nil {
		t.Fatalf("AiHandler err: %v", err)
	}
	if nr.updatedStatus != model.NoteAIStatusPassed || nr.updatedResult == nil {
		t.Fatalf("expected PASSED update, got status=%s res=%+v", nr.updatedStatus, nr.updatedResult)
	}
	if nr.updatedResult.QualityScore != 86 || nr.updatedResult.ContentHash == "" {
		t.Fatalf("unexpected updatedResult: %+v", nr.updatedResult)
	}
	if len(nr.runs) != 1 || nr.runs[0].TraceID != "evt-555" || nr.runs[0].PromptTokens != 53 || nr.runs[0].CompletionTokens != 15 {
		t.Fatalf("unexpected runs: %+v", nr.runs)
	}
	if len(dlq.entries) != 0 {
		t.Fatalf("PASSED must not push to DLQ, got %+v", dlq.entries)
	}

	// Simulate duplicate redelivery while note still looks pending in DB -> Redis idem lock skips
	nr.notes[101].AIStatus = model.NoteAIStatusPending
	if err := h(context.Background(), events.NoteCreated, payload); err != nil {
		t.Fatalf("duplicate delivery err: %v", err)
	}
	if nr.updateCalls != 1 {
		t.Fatalf("expected duplicate delivery skipped by idem lock, got %d updates", nr.updateCalls)
	}
}

func TestAiHandler_DegradedPublishesAndPushesDLQ(t *testing.T) {
	nr := &fakeNoteRepo{
		notes: map[int64]*model.Note{
			102: {
				ID:            102,
				AuthorID:      8,
				Title:         "Golang 熔断降级",
				Content:       "当上游大模型不可用时走降级兜底",
				ContentFormat: service.ContentFormatPlain,
				Status:        model.NoteStatusPublished,
				AIStatus:      model.NoteAIStatusPending,
			},
		},
	}
	locker := newFakeLocker()
	dlq := &fakeDLQ{}
	client := &stubLLMClient{
		fn: func(ctx context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			return "", llm.Usage{}, llm.ErrCircuitOpen
		},
	}

	eng := workflow.NewEngine(client, nil, workflow.DefaultConfig())
	h := AiHandler(nr, locker, dlq, eng)

	if err := h(context.Background(), events.NoteCreated, events.Payload{EventID: 777, NoteID: 102, AuthorID: 8}); err != nil {
		t.Fatalf("degraded flow should succeed without error: %v", err)
	}
	if nr.updatedStatus != model.NoteAIStatusDegraded || nr.updatedResult == nil || nr.updatedResult.QualityScore != 50 {
		t.Fatalf("expected DEGRADED update with score 50, got status=%s res=%+v", nr.updatedStatus, nr.updatedResult)
	}
	if len(nr.runs) != 1 || nr.runs[0].Status != workflow.RunStatusDegraded || nr.runs[0].DegradeReason != "circuit_open" {
		t.Fatalf("unexpected run record: %+v", nr.runs)
	}
	if len(dlq.entries) != 1 || dlq.entries[0]["degrade_reason"] != "circuit_open" {
		t.Fatalf("expected 1 DLQ entry with circuit_open, got %+v", dlq.entries)
	}
}

func TestAiHandler_ContextCanceledReleasesLockAndReturnsErr(t *testing.T) {
	nr := &fakeNoteRepo{
		notes: map[int64]*model.Note{
			103: {
				ID:            103,
				AuthorID:      9,
				Title:         "Exit Test",
				Content:       "Worker shutting down",
				ContentFormat: service.ContentFormatPlain,
				Status:        model.NoteStatusPublished,
				AIStatus:      model.NoteAIStatusPending,
			},
		},
	}
	locker := newFakeLocker()
	dlq := &fakeDLQ{}
	ctx, cancel := context.WithCancel(context.Background())
	client := &stubLLMClient{
		fn: func(c context.Context, req llm.ChatRequest) (string, llm.Usage, error) {
			cancel()
			return "", llm.Usage{}, c.Err()
		},
	}

	eng := workflow.NewEngine(client, nil, workflow.DefaultConfig())
	h := AiHandler(nr, locker, dlq, eng)

	err := h(ctx, events.NoteCreated, events.Payload{EventID: 888, NoteID: 103, AuthorID: 9})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if nr.updateCalls != 0 || len(dlq.entries) != 0 {
		t.Fatalf("canceled execution must not update DB or push DLQ")
	}
	if locker.keys[aiIdemKey(103, 888)] {
		t.Fatal("expected idem lock to be released on canceled error")
	}
}
