package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
	"testing"

	"github.com/rushairer/blog-backend/internal/agent/domain"
)

func TestApprovalMutatesExistingPost(t *testing.T) {
	tests := []struct {
		action string
		want   bool
	}{
		{action: "update_post", want: true},
		{action: "update_tags", want: true},
		{action: "create_content_candidates", want: false},
		{action: "create_distribution_draft", want: false},
	}
	for _, test := range tests {
		if got := approvalMutatesExistingPost(test.action); got != test.want {
			t.Fatalf("approvalMutatesExistingPost(%q) = %v, want %v", test.action, got, test.want)
		}
	}
}

func TestValidateMediaCandidateSelections(t *testing.T) {
	assetID := int64(7)
	available := []*domain.MediaCandidate{{ID: 1, GenerationStatus: "generated", MediaAssetID: &assetID}}
	tests := []struct {
		name  string
		input []domain.MediaCandidateSelection
		want  string
	}{
		{name: "normalizes cover", input: []domain.MediaCandidateSelection{{ID: 1}}, want: ""},
		{name: "requires inline anchor", input: []domain.MediaCandidateSelection{{ID: 1, Placement: "inline"}}, want: "inline image requires an anchor"},
		{name: "rejects duplicate", input: []domain.MediaCandidateSelection{{ID: 1}, {ID: 1}}, want: "duplicate image candidate"},
		{name: "rejects unknown candidate", input: []domain.MediaCandidateSelection{{ID: 99}}, want: "image candidate is not ready or does not belong to this run"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := append([]domain.MediaCandidateSelection(nil), test.input...)
			err := validateMediaCandidateSelections(available, input)
			if test.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if input[0].Placement != "cover" {
					t.Fatalf("placement = %q, want cover", input[0].Placement)
				}
			} else if err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestIsImageBriefApproval(t *testing.T) {
	imageBrief := &domain.AgentApproval{ActionType: "create_distribution_draft", ProposedPayload: json.RawMessage(`{"format":"image_brief"}`)}
	if !isImageBriefApproval(imageBrief) {
		t.Fatal("image brief approval should start the run-owned generation")
	}
	for _, approval := range []*domain.AgentApproval{
		{ActionType: "create_distribution_draft", ProposedPayload: json.RawMessage(`{"format":"social"}`)},
		{ActionType: "update_post", ProposedPayload: json.RawMessage(`{"format":"image_brief"}`)},
		{ActionType: "create_distribution_draft", ProposedPayload: json.RawMessage(`invalid`)},
	} {
		if isImageBriefApproval(approval) {
			t.Fatalf("non-image approval %#v should not start generation", approval)
		}
	}
}

type mediaGenerationFailureStub struct {
	workflowRunID *int64
	recordErr     error
	candidateID   int64
	code          string
	message       string
	contextErr    error
}

func (s *mediaGenerationFailureStub) ClaimMediaGeneration(context.Context, int64) (*domain.MediaCandidate, error) {
	return nil, errors.New("unused")
}
func (s *mediaGenerationFailureStub) CompleteMediaGeneration(context.Context, int64, int, int64, bool) error {
	return errors.New("unused")
}
func (s *mediaGenerationFailureStub) CancelMediaGeneration(context.Context, int64) error {
	return errors.New("unused")
}
func (s *mediaGenerationFailureStub) ReleaseMediaGenerationAfterVerifiedReview(context.Context, *domain.MediaGenerationRecoveryDecision) error {
	return errors.New("unused")
}
func (s *mediaGenerationFailureStub) ListMediaGenerationReconciliation(context.Context, int) ([]*domain.MediaGenerationReconciliation, error) {
	return nil, errors.New("unused")
}
func (s *mediaGenerationFailureStub) RecordMediaGenerationError(ctx context.Context, candidateID int64, generationAttempt int, code, message string) (*int64, error) {
	s.candidateID, s.code, s.message = candidateID, code, message
	s.contextErr = ctx.Err()
	return s.workflowRunID, s.recordErr
}

type workflowEventStub struct {
	events        []*workflowdomain.WorkflowRunEvent
	appendErr     error
	listed        []*workflowdomain.WorkflowRunEvent
	listErr       error
	lastListRunID int64
}

func (s *workflowEventStub) AppendWorkflowRunEvent(_ context.Context, event *workflowdomain.WorkflowRunEvent) error {
	s.events = append(s.events, event)
	return s.appendErr
}
func (s *workflowEventStub) ListWorkflowRunEvents(_ context.Context, runID int64) ([]*workflowdomain.WorkflowRunEvent, error) {
	s.lastListRunID = runID
	return s.listed, s.listErr
}

func TestRecordMediaGenerationFailureOwnsWorkflowOrchestration(t *testing.T) {
	runID := int64(41)
	mediaStore := &mediaGenerationFailureStub{workflowRunID: &runID}
	events := &workflowEventStub{appendErr: errors.New("audit unavailable")}
	svc := &ApprovalService{mediaGeneration: mediaStore, workflowEvents: events}

	svc.recordMediaGenerationFailure(context.Background(), 7, 1, "image_generation_timeout", "provider timed out")

	if mediaStore.candidateID != 7 || mediaStore.code != "image_generation_timeout" || mediaStore.message != "provider timed out" {
		t.Fatalf("media failure write = id:%d code:%q message:%q", mediaStore.candidateID, mediaStore.code, mediaStore.message)
	}
	if len(events.events) != 1 {
		t.Fatalf("workflow events = %d, want 1", len(events.events))
	}
	event := events.events[0]
	if event.WorkflowRunID == nil || *event.WorkflowRunID != runID || event.EventType != "image_generation_timed_out" {
		t.Fatalf("workflow event = %#v", event)
	}
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["candidate_id"] != float64(7) || payload["error_code"] != "image_generation_timeout" || payload["error_message"] != "provider timed out" {
		t.Fatalf("workflow payload = %#v", payload)
	}
}

func TestRecordMediaGenerationFailureSkipsWorkflowWhenUnavailable(t *testing.T) {
	for _, test := range []struct {
		name     string
		store    *mediaGenerationFailureStub
		wantSeen int
	}{
		{name: "no workflow run", store: &mediaGenerationFailureStub{}},
		{name: "agent persistence failed", store: &mediaGenerationFailureStub{recordErr: errors.New("write failed")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := &workflowEventStub{}
			svc := &ApprovalService{mediaGeneration: test.store, workflowEvents: events}
			svc.recordMediaGenerationFailure(context.Background(), 9, 1, "image_generation_failed", "failed")
			if len(events.events) != test.wantSeen {
				t.Fatalf("workflow events = %d, want %d", len(events.events), test.wantSeen)
			}
		})
	}
}

func TestGenerationFailureEvent(t *testing.T) {
	if got := generationFailureEvent("image_generation_timeout"); got != "image_generation_timed_out" {
		t.Fatalf("timeout event = %q", got)
	}
	if got := generationFailureEvent("image_generation_failed"); got != "image_generation_failed" {
		t.Fatalf("failure event = %q", got)
	}
}

type mediaCandidateLookupStub struct {
	MediaCandidateStore
	candidate *domain.MediaCandidate
	err       error
}

func (s *mediaCandidateLookupStub) GetMediaCandidate(context.Context, int64) (*domain.MediaCandidate, error) {
	return s.candidate, s.err
}

func TestListMediaCandidateEventsResolvesCandidateThroughAgentStore(t *testing.T) {
	runID := int64(73)
	want := []*workflowdomain.WorkflowRunEvent{{ID: 9}}
	events := &workflowEventStub{listed: want}
	svc := &ApprovalService{
		mediaCandidates: &mediaCandidateLookupStub{candidate: &domain.MediaCandidate{WorkflowRunID: &runID}},
		workflowEvents:  events,
	}
	got, err := svc.ListMediaCandidateEvents(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if events.lastListRunID != runID || len(got) != 1 || got[0].ID != 9 {
		t.Fatalf("run=%d events=%#v", events.lastListRunID, got)
	}
}

func TestListMediaCandidateEventsWithoutWorkflowRunIsEmpty(t *testing.T) {
	events := &workflowEventStub{}
	svc := &ApprovalService{
		mediaCandidates: &mediaCandidateLookupStub{candidate: &domain.MediaCandidate{}},
		workflowEvents:  events,
	}
	got, err := svc.ListMediaCandidateEvents(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || events.lastListRunID != 0 {
		t.Fatalf("run=%d events=%#v", events.lastListRunID, got)
	}
}

func TestApprovalEventReadsProjectHistoricalImageDiagnostics(t *testing.T) {
	runID := int64(73)
	const private = "PRIVATE_FIXTURE_PROVIDER_CAUSE"
	event := &workflowdomain.WorkflowRunEvent{
		ID: 9, EventType: "image_generation_outcome_uncertain",
		Payload: json.RawMessage(`{"candidate_id":9007199254740993,"error_code":"outcome_uncertain","error_message":"PRIVATE_FIXTURE_PROVIDER_CAUSE"}`),
	}
	store := &workflowEventStub{listed: []*workflowdomain.WorkflowRunEvent{event}}
	svc := &ApprovalService{
		mediaCandidates: &mediaCandidateLookupStub{candidate: &domain.MediaCandidate{WorkflowRunID: &runID}},
		workflowEvents: store,
	}
	for _, read := range []func(context.Context) ([]*workflowdomain.WorkflowRunEvent, error){
		func(ctx context.Context) ([]*workflowdomain.WorkflowRunEvent, error) {
			return svc.ListMediaCandidateEvents(ctx, 5)
		},
		func(ctx context.Context) ([]*workflowdomain.WorkflowRunEvent, error) {
			return svc.ListWorkflowRunEvents(ctx, runID)
		},
	} {
		got, err := read(context.Background())
		if err != nil || len(got) != 1 || got[0] == event || store.lastListRunID != runID {
			t.Fatalf("read failed: %#v %v", got, err)
		}
		raw := string(got[0].Payload)
		if strings.Contains(raw, private) || !strings.Contains(raw, `"candidate_id":9007199254740993`) ||
			!strings.Contains(raw, "provider outcome unconfirmed; manual reconciliation required") {
			t.Fatalf("unsafe or incomplete projected event: %s", raw)
		}
	}
	if !strings.Contains(string(event.Payload), private) {
		t.Fatal("source event was mutated")
	}
}
