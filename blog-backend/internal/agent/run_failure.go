package agent

import "github.com/rushairer/blog-backend/internal/provider"

func runFailureDetails(err error) (string, string) {
	code := provider.TextFailureCode(err)
	if message := provider.TextFailureMessage(code); message != "" {
		return code, message
	}
	return "agent_run_failed", safeError(err)
}
