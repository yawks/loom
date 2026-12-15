package teams

import (
	"fmt"
	"testing"

	"go.mau.fi/mautrix-teams/pkg/msteams"
)

func TestRequiresReauthentication(t *testing.T) {
	p := &Provider{}
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{msteams.ErrTokenInvalid, true},
		{msteams.ErrUnauthorized, true},
		{msteams.ErrTokenExpired, false},
		{msteams.ErrForbidden, false},
		{msteams.ErrRateLimited, false},
	} {
		if got := p.RequiresReauthentication(fmt.Errorf("connect: %w", tt.err)); got != tt.want {
			t.Errorf("%v: RequiresReauthentication = %v, want %v", tt.err, got, tt.want)
		}
	}
}
