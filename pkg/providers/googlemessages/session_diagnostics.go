package googlemessages

import (
	"errors"
	"fmt"
	"os"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

// Keep diagnostics deliberately separate from libgm's verbose logger: protocol
// traces may contain message bodies, cookies or authentication tokens.
// Call while holding p.mu; stages and reasons must be code-defined labels.
func (p *Provider) traceSessionLocked(stage, reason string) {
	if p.logger != nil {
		p.logger.Log("session pid=%d stage=%s reason=%s %s", os.Getpid(), stage, reason, sessionStateSummary(p.auth))
	}
}

func sessionStateSummary(auth *libgm.AuthData) string {
	if auth == nil {
		return "auth_present=false"
	}
	auth.CookiesLock.RLock()
	cookieCount := len(auth.Cookies)
	auth.CookiesLock.RUnlock()
	return fmt.Sprintf("auth_present=true browser_present=%t token_present=%t cookie_count=%d",
		auth.Browser != nil, len(auth.TachyonAuthToken) > 0, cookieCount)
}

func sessionErrorSummary(err error) string {
	// Never log err.Error() here: a remote error may contain response data.
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) && httpErr.Resp != nil {
		action := "request"
		if httpErr.Action == "polling" {
			action = "polling"
		}
		return fmt.Sprintf("%s_http_%d", action, httpErr.Resp.StatusCode)
	}
	switch {
	case errors.Is(err, events.ErrInvalidCredentials):
		return "invalid_credentials"
	case errors.Is(err, events.ErrRequestedEntityNotFound):
		return "paired_device_not_found"
	case errors.Is(err, libgm.ErrPairingKeysRejected):
		return "pairing_keys_rejected"
	case errors.Is(err, libgm.ErrPairingPermissionDenied):
		return "pairing_permission_denied"
	default:
		return "other_error"
	}
}
