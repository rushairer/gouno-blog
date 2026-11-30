package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

type interactionStoreStub struct {
	task      *workflowdomain.WorkflowInteractionTask
	cancelled bool
}

func (s *interactionStoreStub) GetInteraction(context.Context, int64) (*workflowdomain.WorkflowInteractionTask, error) {
	return s.task, nil
}
func (s *interactionStoreStub) ListInteractions(context.Context, int64) ([]*workflowdomain.WorkflowInteractionTask, error) {
	return []*workflowdomain.WorkflowInteractionTask{s.task}, nil
}
func (s *interactionStoreStub) ListPendingInteractions(context.Context) ([]*workflowdomain.WorkflowInteractionTask, error) {
	return []*workflowdomain.WorkflowInteractionTask{s.task}, nil
}
func (s *interactionStoreStub) ResolveInteraction(context.Context, int64, string, json.RawMessage, int64) (*workflowdomain.WorkflowInteractionTask, error) {
	return s.task, nil
}
func (s *interactionStoreStub) CancelInteraction(context.Context, int64, string, int64) error {
	s.cancelled = true
	return nil
}
func (s *interactionStoreStub) ListWorkflowRunEvents(context.Context, int64) ([]*workflowdomain.WorkflowRunEvent, error) {
	return []*workflowdomain.WorkflowRunEvent{}, nil
}

type interactionLifecycleStub struct {
	resumed   int64
	cancelled int64
	resumeErr error
	cancelErr error
}

func (s *interactionLifecycleStub) Resume(_ context.Context, id int64) error {
	s.resumed = id
	return s.resumeErr
}
func (s *interactionLifecycleStub) Cancel(_ context.Context, id int64) error {
	s.cancelled = id
	return s.cancelErr
}

func TestInteractionServiceOwnsResolveAndResumeOrchestration(t *testing.T) {
	runID := int64(77)
	store := &interactionStoreStub{task: &workflowdomain.WorkflowInteractionTask{WorkflowRunID: &runID}}
	lifecycle := &interactionLifecycleStub{resumeErr: sql.ErrNoRows}
	service := NewInteractionService(store, lifecycle)
	item, err := service.ResolveInteraction(context.Background(), 1, "token", json.RawMessage(`{"answer":true}`), 42)
	if err != nil || item != store.task || lifecycle.resumed != runID {
		t.Fatalf("item=%#v resumed=%d err=%v", item, lifecycle.resumed, err)
	}
}

func TestInteractionServiceOwnsCancelAndRunCancellation(t *testing.T) {
	runID := int64(88)
	store := &interactionStoreStub{task: &workflowdomain.WorkflowInteractionTask{WorkflowRunID: &runID}}
	lifecycle := &interactionLifecycleStub{cancelErr: sql.ErrNoRows}
	service := NewInteractionService(store, lifecycle)
	if err := service.CancelInteraction(context.Background(), 2, "token", 42); err != nil {
		t.Fatal(err)
	}
	if !store.cancelled || lifecycle.cancelled != runID {
		t.Fatalf("store.cancelled=%v lifecycle.cancelled=%d", store.cancelled, lifecycle.cancelled)
	}
}

type historicalEventStore struct {
	InteractionStore
	events []*workflowdomain.WorkflowRunEvent
	err    error
}

func (s historicalEventStore) ListWorkflowRunEvents(context.Context, int64) ([]*workflowdomain.WorkflowRunEvent, error) {
	return s.events, s.err
}

func TestWorkflowEventReadProjectsOnlyImageFailureDiagnostics(t *testing.T) {
	const private = "PRIVATE_FIXTURE_PROVIDER_CAUSE"
	business := json.RawMessage(`{"error_message":"business text","instruction":"keep this"}`)
	events := []*workflowdomain.WorkflowRunEvent{
		{ID: 9007199254740993, EventType: "image_generation_outcome_uncertain", Payload: json.RawMessage(`{"candidate_id":9007199254740993,"error_code":"PRIVATE_FIXTURE_PROVIDER_CAUSE","error_message":"PRIVATE_FIXTURE_PROVIDER_CAUSE","metadata":{"error_message":"business text"}}`)},
		{EventType: "image_generation_timed_out", Payload: json.RawMessage(`{"error_code":"unknown","error_message":"PRIVATE_FIXTURE_PROVIDER_CAUSE"}`)},
		{EventType: "image_generation_failed", Payload: json.RawMessage(`{"error_code":"outcome_uncertain","error_message":"PRIVATE_FIXTURE_PROVIDER_CAUSE"}`)},
		{EventType: "image_generation_failed", Payload: json.RawMessage(`"PRIVATE_FIXTURE_PROVIDER_CAUSE"`)},
		{EventType: "regeneration_requested", Payload: business},
		nil,
	}
	svc := NewInteractionService(historicalEventStore{events: events}, &interactionLifecycleStub{})
	got, err := svc.ListWorkflowRunEvents(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(events) || got[0].ID != events[0].ID || got[5] != nil {
		t.Fatalf("unexpected event identities: %#v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), private) {
		t.Fatalf("historical diagnostic exposed: %s", raw)
	}
	for _, want := range []string{
		`"candidate_id":9007199254740993`, `"error_code":"outcome_uncertain"`,
		"provider outcome unconfirmed; manual reconciliation required",
		`"error_code":"image_generation_timeout"`, `"error_code":"image_generation_failed"`,
		`"metadata":{"error_message":"business text"}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %q in %s", want, raw)
		}
	}
	if got[0] == events[0] || !strings.Contains(string(events[0].Payload), private) ||
		string(got[3].Payload) != "{}" || got[4] != events[4] || string(got[4].Payload) != string(business) {
		t.Fatal("source evidence or unrelated event changed")
	}
	empty := NewInteractionService(historicalEventStore{}, &interactionLifecycleStub{})
	if items, err := empty.ListWorkflowRunEvents(context.Background(), 1); err != nil || items != nil {
		t.Fatalf("nil collection changed: %#v %v", items, err)
	}
}
