package googlemessages

import (
	"errors"
	"fmt"
	"net/http"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func pairingStartError(err error) error {
	// Check the specific Tachyon code before the generic permission error:
	// both have status 403/type 7 and the same Google error message.
	switch {
	case errors.Is(err, events.ErrAttestationRequired):
		return fmt.Errorf("%s: Google requires an additional security check that Loom cannot complete. Open Google Messages on your phone and try again later: %w", providerID, err)
	case pairingPermissionDenied(err):
		return fmt.Errorf("%s: Google refused to associate this account with Google Messages for Web. Verify that your phone uses the same Google account and try pairing at https://messages.google.com/web/. Workspace or supervised account restrictions may apply: %w", providerID, err)
	default:
		return fmt.Errorf("%s: start Google account pairing: %w", providerID, err)
	}
}

func pairingPermissionDenied(err error) bool {
	if errors.Is(err, events.ErrCallerNoPermission) {
		return true
	}
	var httpErr events.HTTPError
	return errors.As(err, &httpErr) && httpErr.Resp != nil && httpErr.Resp.StatusCode == http.StatusForbidden
}
