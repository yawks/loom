package slack

import (
	"errors"
	"net/http"

	"github.com/slack-go/slack"
)

func (*SlackProvider) RequiresReauthentication(err error) bool {
	var apiErr slack.SlackErrorResponse
	if errors.As(err, &apiErr) {
		switch apiErr.Err {
		case "not_authed", "invalid_auth", "token_revoked", "token_expired", "account_inactive":
			return true
		}
	}
	var httpErr slack.StatusCodeError
	return errors.As(err, &httpErr) && httpErr.Code == http.StatusUnauthorized
}
