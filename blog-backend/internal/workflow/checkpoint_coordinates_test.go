package workflow

import (
	"context"
	"errors"
	"testing"

	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

func ambiguousCheckpointGraphs() map[string][]workflowdomain.WorkflowStep {
	child := workflowdomain.WorkflowStep{ID: "child", Type: "model", AgentID: 1}
	batch := func(id string, steps ...workflowdomain.WorkflowStep) workflowdomain.WorkflowStep {
		return workflowdomain.WorkflowStep{ID: id, Type: "for_each", CollectionPointer: "/input/items", MaxItems: 2, Steps: steps}
	}
	return map[string][]workflowdomain.WorkflowStep{
		"cross_batch_child": {batch("first", child), batch("second", child)},
		"nested_batch":      {batch("outer", batch("inner", child))},
		"root_child_alias":  {child, batch("first", child)},
	}
}

func TestWorkflowCheckpointCoordinatesRejectAmbiguousGraphs(t *testing.T) {
	s := &Service{}
	for name, steps := range ambiguousCheckpointGraphs() {
		t.Run(name, func(t *testing.T) {
			if err := s.validateSteps(steps, 0); !errors.Is(err, ErrInvalid) {
				t.Fatalf("authoring validation: %v", err)
			}
			// No Agent service is installed. Admission must reject the graph
			// before reading Agent bindings.
			if err := s.validateRunnableSteps(context.Background(), steps, nil); !errors.Is(err, ErrInvalid) {
				t.Fatalf("admission validation: %v", err)
			}
		})
	}
}

func TestWorkflowCheckpointCoordinatesAllowDistinctSingleLevelBatches(t *testing.T) {
	steps := []workflowdomain.WorkflowStep{
		{ID: "first", Type: "for_each", CollectionPointer: "/input/items", MaxItems: 2,
			Steps: []workflowdomain.WorkflowStep{{ID: "first_output", Type: "output", OutputPointer: "/item"}}},
		{ID: "second", Type: "for_each", CollectionPointer: "/input/items", MaxItems: 2,
			Steps: []workflowdomain.WorkflowStep{{ID: "second_output", Type: "output", OutputPointer: "/item"}}},
	}
	s := &Service{}
	if err := s.validateSteps(steps, 0); err != nil {
		t.Fatalf("valid authoring: %v", err)
	}
	if err := s.validateRunnableSteps(context.Background(), steps, nil); err != nil {
		t.Fatalf("valid admission: %v", err)
	}
}
