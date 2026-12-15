package googlechat

import (
	"errors"
	"net/http"

	"golang.org/x/oauth2"
)

func (*GoogleChatProvider) RequiresReauthentication(err error) bool {
	if isGoogleChatHTTPStatus(err, http.StatusUnauthorized) {
		return true
	}
	var oauthErr *oauth2.RetrieveError
	return errors.As(err, &oauthErr) && oauthErr.ErrorCode == "invalid_grant"
}
