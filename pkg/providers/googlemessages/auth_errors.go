package googlemessages

import (
	"errors"
	"net/http"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

var (
	errGooglePairingRequired = errors.New("Google account pairing is required")
	errGoogleLoginRequired   = errors.New("Google sign-in is required")
)

func (*Provider) RequiresReauthentication(err error) bool {
	if errors.Is(err, errGooglePairingRequired) || errors.Is(err, errGoogleLoginRequired) {
		return true
	}
	if errors.Is(err, events.ErrInvalidCredentials) || errors.Is(err, events.ErrRequestedEntityNotFound) ||
		errors.Is(err, libgm.ErrPairingKeysRejected) || errors.Is(err, libgm.ErrPairingPermissionDenied) ||
		errors.Is(err, libgm.ErrNoCookies) {
		return true
	}
	var httpErr events.HTTPError
	return errors.As(err, &httpErr) && httpErr.Resp != nil &&
		httpErr.Resp.StatusCode == http.StatusUnauthorized
}

func pairingWasRevoked(err error) bool {
	return errors.Is(err, events.ErrRequestedEntityNotFound) ||
		errors.Is(err, libgm.ErrPairingKeysRejected) ||
		errors.Is(err, libgm.ErrPairingPermissionDenied)
}

func isPollingUnauthorized(err error) bool {
	var httpErr events.HTTPError
	return errors.As(err, &httpErr) && httpErr.Action == "polling" &&
		httpErr.Resp != nil && httpErr.Resp.StatusCode == http.StatusUnauthorized
}
