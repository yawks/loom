package googlemessages

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

func TestGoogleLoginDisablesBrowserBoundSessionsOnlyInLoginProfile(t *testing.T) {
	features := map[string]bool{}
	for _, feature := range strings.Split(loginDisabledFeatures, ",") {
		features[feature] = true
	}
	for _, feature := range []string{
		"DeviceBoundSessions", "DeviceBoundSessionsForRestrictedSites",
		"EnableBoundSessionCredentials", "site-per-process", "Translate", "BlinkGenPropertyTrees",
	} {
		if !features[feature] {
			t.Errorf("login browser must disable %s", feature)
		}
	}
	if len(googleLoginBrowserOptions()) == 0 {
		t.Fatal("missing isolated login browser options")
	}
}

func TestMessagesLoginReturned(t *testing.T) {
	for _, tt := range []struct {
		location string
		want     bool
	}{
		{"https://accounts.google.com/signin/v2/challenge", false},
		{"https://accounts.google.com/signin?continue=https://messages.google.com/web/config", false},
		{"https://messages.google.com/web/config", true},
		{"https://messages.google.com/web/conversations", true},
		{"https://messages.google.com/web", true},
		{"https://messages.google.com/webfake", false},
		{"https://messages.google.com.evil.example/web/config", false},
		{"http://messages.google.com/web/config", false},
		{"", false},
	} {
		if got := messagesLoginReturned(tt.location); got != tt.want {
			t.Errorf("messagesLoginReturned(%q) = %v, want %v", tt.location, got, tt.want)
		}
	}
}

func TestPairWithBotGuardRetriesOnlyAttestationOnce(t *testing.T) {
	tests := []struct {
		name       string
		firstErr   error
		checkErr   error
		retryErr   error
		wantCalls  int
		wantChecks int
		wantEmoji  string
	}{
		{name: "normal pairing", wantCalls: 1, wantEmoji: "emoji"},
		{name: "attestation then emoji", firstErr: events.ErrAttestationRequired, wantCalls: 2, wantChecks: 1, wantEmoji: "emoji"},
		{name: "rejected twice", firstErr: events.ErrAttestationRequired, retryErr: events.ErrAttestationRequired, wantCalls: 2, wantChecks: 1},
		{name: "permission denied", firstErr: events.ErrCallerNoPermission, wantCalls: 1},
		{name: "network failure", firstErr: errors.New("connection reset"), wantCalls: 1},
		{name: "browser check failed", firstErr: events.ErrAttestationRequired, checkErr: errors.New("browser closed"), wantCalls: 1, wantChecks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, checks := 0, 0
			emoji, err := pairWithBotGuard(map[string]string{"SID": "initial"}, func(raw string) (string, error) {
				calls++
				var payload map[string]string
				if err := json.Unmarshal([]byte(raw), &payload); err != nil {
					t.Fatal(err)
				}
				if calls == 1 && tt.firstErr != nil {
					return "", fmt.Errorf("pairing: %w", tt.firstErr)
				}
				if calls == 2 {
					if payload["SID"] != "rotated" || payload[botGuardTokenField] != "ephemeral" {
						t.Fatalf("retry missing refreshed cookies or token: keys=%d", len(payload))
					}
					if tt.retryErr != nil {
						return "", fmt.Errorf("retry: %w", tt.retryErr)
					}
				}
				return "emoji", nil
			}, func() (map[string]string, error) {
				checks++
				return map[string]string{"SID": "rotated", botGuardTokenField: "ephemeral"}, tt.checkErr
			})
			if calls != tt.wantCalls || checks != tt.wantChecks || emoji != tt.wantEmoji {
				t.Fatalf("calls=%d checks=%d emoji=%q err=%v", calls, checks, emoji, err)
			}
			if (err == nil) != (tt.wantEmoji != "") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
