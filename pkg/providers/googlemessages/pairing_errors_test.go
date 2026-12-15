package googlemessages

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func TestPairingStartErrorDistinguishesSecurityCheckFromPermissionDenial(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"attestation", events.ErrAttestationRequired, "additional security check"},
		{"account permission", events.ErrCallerNoPermission, "Google refused to associate"},
		{"HTTP forbidden", events.HTTPError{Resp: &http.Response{StatusCode: 403}}, "Google refused to associate"},
		{"network", errors.New("connection reset"), "start Google account pairing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := fmt.Errorf("failed to prepare gaia pairing: %w", tt.err)
			err := pairingStartError(original)
			if !strings.Contains(err.Error(), tt.want) || !errors.Is(err, original) {
				t.Fatalf("unexpected pairing error: %v", err)
			}
			if tt.name == "attestation" && strings.Contains(err.Error(), "Workspace") {
				t.Fatal("security check was misreported as an account restriction")
			}
		})
	}
}
