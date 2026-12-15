package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

type authCheckingProvider struct{ Provider }

var errSessionRejected = errors.New("session rejected")

func (authCheckingProvider) RequiresReauthentication(err error) bool {
	return errors.Is(err, errSessionRejected)
}

func TestSyncFailureEvent(t *testing.T) {
	for _, tt := range []struct {
		name     string
		provider Provider
		err      error
		status   SyncStatusType
		action   string
	}{
		{"auth reconnect", authCheckingProvider{}, fmt.Errorf("reconnect: %w", errSessionRejected), SyncStatusNeedsReauth, "sign in again"},
		{"network", authCheckingProvider{}, errors.New("network timeout"), SyncStatusError, "try again"},
		{"unclassified provider", nil, errors.New("HTTP 401 in arbitrary text"), SyncStatusError, "try again"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			event := SyncFailureEvent(tt.provider, "account-1", tt.err)
			if event.Status != tt.status || event.InstanceID != "account-1" || event.Progress != -1 {
				t.Fatalf("unexpected event: %+v", event)
			}
			if !strings.Contains(event.Message, tt.action) || !strings.Contains(event.Message, tt.err.Error()) {
				t.Fatalf("message lost action or technical details: %q", event.Message)
			}
		})
	}
}
