package domain

import (
	"encoding/json"
	"slices"
)

// WorkflowEventResponseSnapshots projects only the diagnostic envelope of
// locally generated image failure events. Historical event strings are not
// trusted error classifications. Keep stored events and other payloads intact.
func WorkflowEventResponseSnapshots(events []*WorkflowRunEvent) []*WorkflowRunEvent {
	result := slices.Clone(events)
	for i, event := range result {
		if event == nil {
			continue
		}
		var code, message string
		switch event.EventType {
		case "image_generation_outcome_uncertain":
			code, message = "outcome_uncertain", "provider outcome unconfirmed; manual reconciliation required"
		case "image_generation_timed_out":
			code, message = "image_generation_timeout", "image generation timed out; inspect server diagnostics"
		case "image_generation_failed":
			code, message = "image_generation_failed", "image generation failed; inspect server diagnostics"
		default:
			continue
		}
		if len(event.Payload) == 0 {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			// A historical scalar or array is not the known diagnostic envelope.
			// Withhold it rather than exposing an arbitrary stored string.
			snapshot := *event
			snapshot.Payload = json.RawMessage("{}")
			result[i] = &snapshot
			continue
		}
		if fields == nil {
			continue
		}
		changed := false
		if _, ok := fields["error_code"]; ok {
			fields["error_code"], _ = json.Marshal(code)
			changed = true
		}
		if _, ok := fields["error_message"]; ok {
			fields["error_message"], _ = json.Marshal(message)
			changed = true
		}
		if !changed {
			continue
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			// Do not return the original diagnostic if encoding fails.
			raw = json.RawMessage("{}")
		}
		snapshot := *event
		snapshot.Payload = raw
		result[i] = &snapshot
	}
	return result
}
