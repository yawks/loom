package slack

import (
	"fmt"
	"testing"

	"github.com/slack-go/slack"
)

func TestRequiresReauthentication(t *testing.T) {
	p := &SlackProvider{}
	for _, code := range []string{"not_authed", "invalid_auth", "token_revoked", "token_expired", "account_inactive", "missing_scope", "ratelimited", "internal_error"} {
		t.Run(code, func(t *testing.T) {
			want := code != "missing_scope" && code != "ratelimited" && code != "internal_error"
			err := fmt.Errorf("auth test: %w", slack.SlackErrorResponse{Err: code})
			if got := p.RequiresReauthentication(err); got != want {
				t.Fatalf("RequiresReauthentication = %v, want %v", got, want)
			}
		})
	}
	for _, status := range []int{401, 403, 429, 503} {
		if got := p.RequiresReauthentication(slack.StatusCodeError{Code: status}); got != (status == 401) {
			t.Errorf("HTTP %d: RequiresReauthentication = %v", status, got)
		}
	}
}
