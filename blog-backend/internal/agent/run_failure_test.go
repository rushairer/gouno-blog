package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rushairer/blog-backend/internal/provider"
)

func TestRunFailureDetailsRetainsTypedFinalProviderFailure(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		if calls == 1 {
			_, _ = io.WriteString(w, `{"error":{"message":"Stream must be set to true"}}`)
		} else {
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid tool name /srv/private/provider-fixture","param":"tools[0].name"}}`)
		}
	}))
	defer server.Close()
	client, err := provider.NewHTTPProviderWithConfig("openai", server.URL, "secret", "model", "responses", "auto", []string{"127.0.0.1"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, attempts, err := generateWithRetry(context.Background(), client, provider.Request{})
	if err == nil {
		t.Fatal("expected final Provider rejection")
	}
	code, message := runFailureDetails(err)
	if code != "provider_tool_name_invalid" || message != provider.TextFailureMessage(code) || strings.Contains(message, "provider-fixture") || strings.Contains(message, "Stream must be set to true") {
		t.Fatalf("incorrect stored diagnostic: %q / %q", code, message)
	}
	if attempts != 1 || calls != 2 {
		t.Fatalf("unexpected retries: attempts=%d HTTP=%d", attempts, calls)
	}
}

func TestRunFailureDetailsKeepsNonProviderErrorsRedacted(t *testing.T) {
	code, message := runFailureDetails(errors.New("authorization: bearer secret"))
	if code != "agent_run_failed" || strings.Contains(message, "secret") {
		t.Fatalf("unsafe fallback: %q / %q", code, message)
	}
}

func TestAgentFailureDiagnosticUsesFixedClassification(t *testing.T) {
	const secret = "/srv/private/db.conf postgres://fixture:password@internal"
	raw := errors.New(secret)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{raw, "operation failed; inspect configuration and server diagnostics"},
		{fmt.Errorf("%w: %v", ErrInvalid, raw), "invalid agent configuration; check the input and configured limits"},
		{fmt.Errorf("%w: %v", context.DeadlineExceeded, raw), "operation timed out"},
		{errors.Join(context.Canceled, raw), "operation cancelled"},
		{errors.New("Provider rejected authentication: " + secret), "operation failed; inspect configuration and server diagnostics"},
	} {
		code, message := runFailureDetails(tc.err)
		if code != "agent_run_failed" || message != tc.want || safeError(tc.err) != tc.want {
			t.Fatalf("unexpected diagnostic: %q / %q", code, message)
		}
	}
}
