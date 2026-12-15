package teams

import (
	"errors"

	"go.mau.fi/mautrix-teams/pkg/msteams"
)

func (*Provider) RequiresReauthentication(err error) bool {
	// A merely expired access token can be refreshed automatically. Only a
	// rejected refresh token or missing credentials requires user intervention.
	return errors.Is(err, msteams.ErrTokenInvalid) || errors.Is(err, msteams.ErrUnauthorized)
}
