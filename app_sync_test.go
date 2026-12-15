package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"Loom/pkg/core"
)

type rejectedSessionProvider struct {
	core.Provider
	connectErr   error
	connectCalls int
	syncCalls    int
}

var errRejectedSession = errors.New("session credentials rejected")

func (p *rejectedSessionProvider) Connect() error {
	p.connectCalls++
	return p.connectErr
}
func (*rejectedSessionProvider) Disconnect() error { return nil }
func (p *rejectedSessionProvider) SyncHistory(time.Time) error {
	p.syncCalls++
	return errRejectedSession
}
func (*rejectedSessionProvider) RequiresReauthentication(err error) bool {
	return errors.Is(err, errRejectedSession)
}

func TestSyncAuthenticationFailureDoesNotRetryOrHideReauthentication(t *testing.T) {
	for _, initialReconnect := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "initial reconnect"}[initialReconnect], func(t *testing.T) {
			app := NewApp()
			app.providerManager = core.NewProviderManager()
			provider := &rejectedSessionProvider{}
			reason := "startup"
			if initialReconnect {
				reason = "manual"
				provider.connectErr = errRejectedSession
			}
			app.providerManager.AddProvider("account-1", provider)

			app.syncProviderHistory("account-1", time.Now(), reason)

			if provider.connectCalls > 1 || provider.syncCalls > 1 {
				t.Fatalf("rejected session was retried: connect=%d sync=%d", provider.connectCalls, provider.syncCalls)
			}
			if initialReconnect && provider.syncCalls != 0 {
				t.Fatal("sync ran despite failed authentication at reconnect")
			}
			if message := app.providerErrors["account-1"]; !strings.Contains(message, "sign in again") {
				t.Fatalf("expected actionable reauthentication message, got %q", message)
			}
		})
	}
}

func TestGetSyncingProviderIDsReturnsSortedSnapshot(t *testing.T) {
	app := NewApp()
	app.syncInProgress["teams-2"] = true
	app.syncInProgress["slack-1"] = true
	app.syncInProgress["ignored"] = false
	app.syncingProviders = map[string]bool{
		"whatsapp-pro": true,
		"teams-2":      true,
		"completed":    false,
	}

	got := app.GetSyncingProviderIDs()
	want := []string{"slack-1", "teams-2", "whatsapp-pro"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GetSyncingProviderIDs() = %v, want %v", got, want)
	}
}

func TestForceSyncCompletionCancelsRegisteredSync(t *testing.T) {
	app := NewApp()
	syncCtx, cancel := context.WithCancel(context.Background())
	app.syncCancels["slack-1"] = cancel

	app.ForceSyncCompletion("slack-1")

	if syncCtx.Err() != context.Canceled {
		t.Fatalf("sync context error = %v, want context.Canceled", syncCtx.Err())
	}
}

func TestClaimWakeResyncCoalescesDuplicateSignals(t *testing.T) {
	app := NewApp()
	now := time.Unix(1000, 0)
	if !app.claimWakeResync(now) {
		t.Fatal("first wake signal was unexpectedly rejected")
	}
	if app.claimWakeResync(now.Add(5 * time.Second)) {
		t.Fatal("duplicate wake signal was unexpectedly accepted")
	}
	if !app.claimWakeResync(now.Add(wakeResyncCoalesceWindow)) {
		t.Fatal("wake signal after coalescing window was unexpectedly rejected")
	}
}
