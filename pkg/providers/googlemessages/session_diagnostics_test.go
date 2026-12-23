package googlemessages

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func TestSessionDiagnosticsNeverContainCredentials(t *testing.T) {
	p := sessionTestProvider(t)
	p.auth.TachyonAuthToken = []byte("secret-token")
	p.auth.Browser.SourceID = "private-email@example.com"
	p.auth.SetCookies(map[string]string{"SAPISID": "secret-cookie"})
	summary := sessionStateSummary(p.auth)
	for _, secret := range []string{"secret-token", "secret-cookie", "private-email", "SAPISID"} {
		if strings.Contains(summary, secret) {
			t.Fatalf("diagnostic exposed credential or identity: %q", summary)
		}
	}
	if !strings.Contains(summary, "cookie_count=1") || !strings.Contains(summary, "token_present=true") {
		t.Fatalf("diagnostic lost useful state: %q", summary)
	}
	p.auth.SetCookies(nil)
	if !strings.Contains(sessionStateSummary(p.auth), "cookie_count=0") {
		t.Fatal("missing-cookie state not visible in diagnostics")
	}
}

func TestSessionErrorDiagnosticsDoNotLogRemoteResponseData(t *testing.T) {
	err := fmt.Errorf("secret-wrapper: %w", events.HTTPError{
		Action: "polling", Resp: &http.Response{StatusCode: 401}, Body: []byte("secret-response"),
	})
	if got := sessionErrorSummary(err); got != "polling_http_401" {
		t.Fatalf("unexpected error diagnostic: %q", got)
	}
	// Action is controlled by the external library, so do not log arbitrary
	// action strings in case they start including URLs or response data.
	err = events.HTTPError{Action: "secret-action", Resp: &http.Response{StatusCode: 401}}
	if got := sessionErrorSummary(err); got != "request_http_401" {
		t.Fatalf("unexpected error diagnostic: %q", got)
	}
}
