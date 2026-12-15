package googlemessages

import (
	"errors"
	"net/http"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func (*Provider) RequiresReauthentication(err error) bool {
	if errors.Is(err, events.ErrInvalidCredentials) || errors.Is(err, events.ErrRequestedEntityNotFound) ||
		errors.Is(err, libgm.ErrPairingKeysRejected) || errors.Is(err, libgm.ErrPairingPermissionDenied) ||
		errors.Is(err, libgm.ErrNoCookies) {
		return true
	}
	var httpErr events.HTTPError
	return errors.As(err, &httpErr) && httpErr.Resp != nil &&
		httpErr.Resp.StatusCode == http.StatusUnauthorized
}
