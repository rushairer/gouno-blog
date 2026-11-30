package domain

// FailureResponseBody projects only the two locally emitted AI failure
// notification types. Stored text has no provenance proving that it was
// generated after diagnostic hardening, so even a plausible prefix is not
// authority to disclose it. Detailed, typed diagnostics remain on Run reads.
func FailureResponseBody(eventType, body string) string {
	if body == "" {
		return body
	}
	switch eventType {
	case "ai_run_failed":
		return "Agent run failed; inspect run details for diagnostics."
	case "ai_workflow_failed":
		return "Workflow run failed; inspect run details for diagnostics."
	default:
		return body
	}
}
