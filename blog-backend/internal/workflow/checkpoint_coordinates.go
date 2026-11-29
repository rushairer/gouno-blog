package workflow

import (
	"fmt"

	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

// The durable checkpoint key has one step ID and one iteration index, not
// an ancestor path. Two batches sharing a child ID, or nested iterations,
// can otherwise read or overwrite another logical execution's evidence.
// Hold those graph shapes until the persisted coordinate is redesigned.
func validateCheckpointCoordinates(steps []workflowdomain.WorkflowStep) error {
	seen := make(map[string]bool)
	var visit func([]workflowdomain.WorkflowStep, bool) error
	visit = func(current []workflowdomain.WorkflowStep, inBatch bool) error {
		for _, step := range current {
			if step.ID == "" || seen[step.ID] {
				return fmt.Errorf("%w: Workflow step IDs must be globally unique and non-empty", ErrInvalid)
			}
			seen[step.ID] = true
			if step.Type == "for_each" {
				if inBatch {
					return fmt.Errorf("%w: nested for_each is not supported by the current checkpoint identity", ErrInvalid)
				}
				if err := visit(step.Steps, true); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visit(steps, false)
}
