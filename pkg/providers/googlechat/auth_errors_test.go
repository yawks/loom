package googlechat

import (
	"fmt"
	"testing"

	"golang.org/x/oauth2"
)

func TestRequiresReauthentication(t *testing.T) {
	p := &GoogleChatProvider{}
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{&googleChatHTTPError{StatusCode: 401}, true},
		{&googleChatHTTPError{StatusCode: 403}, false},
		{&googleChatHTTPError{StatusCode: 503}, false},
		{&oauth2.RetrieveError{ErrorCode: "invalid_grant"}, true},
		{&oauth2.RetrieveError{ErrorCode: "temporarily_unavailable"}, false},
	} {
		if got := p.RequiresReauthentication(fmt.Errorf("sync: %w", tt.err)); got != tt.want {
			t.Errorf("%v: RequiresReauthentication = %v, want %v", tt.err, got, tt.want)
		}
	}
}
