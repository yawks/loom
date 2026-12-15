package googlemessages

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func TestRequiresReauthentication(t *testing.T) {
	p := &Provider{}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"refresh 401", events.HTTPError{Resp: &http.Response{StatusCode: 401}}, true},
		{"invalid credentials", events.ErrInvalidCredentials, true},
		{"revoked device", events.ErrRequestedEntityNotFound, true},
		{"rejected pairing keys", libgm.ErrPairingKeysRejected, true},
		{"rejected phone pairing", libgm.ErrPairingPermissionDenied, true},
		{"missing cookies", libgm.ErrNoCookies, true},
		{"permission denied", events.HTTPError{Resp: &http.Response{StatusCode: 403}}, false},
		{"server error", events.HTTPError{Resp: &http.Response{StatusCode: 503}}, false},
		{"network", errors.New("connection reset"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.RequiresReauthentication(fmt.Errorf("connect: failed to refresh auth token: %w", tt.err)); got != tt.want {
				t.Fatalf("RequiresReauthentication = %v, want %v", got, tt.want)
			}
		})
	}
}
