package googlemessages

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"Loom/pkg/core"
	"github.com/google/uuid"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func sessionTestProvider(t *testing.T) *Provider {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	p := NewProvider()
	p.instance = "googlemessages-1"
	p.auth = libgm.NewAuthData()
	p.auth.Browser = &gmproto.Device{SourceID: "browser"}
	p.auth.Mobile = &gmproto.Device{SourceID: "phone"}
	p.auth.DestRegID = uuid.New()
	p.auth.PairingID = uuid.New()
	p.auth.TachyonAuthToken = []byte("old-token")
	p.auth.SetCookies(map[string]string{"SAPISID": "cookie"})
	p.newClientLocked()
	return p
}

func TestRefreshedTokenSurvivesSessionReload(t *testing.T) {
	p := sessionTestProvider(t)
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	p.auth.TachyonAuthToken = []byte("renewed-token")
	p.auth.TachyonExpiry = time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	p.handleLibGMEventFrom(p.client, &events.AuthTokenRefreshed{})

	restored := NewProvider()
	restored.instance = p.instance
	restored.auth = libgm.NewAuthData()
	if err := restored.loadAuthLocked(); err != nil {
		t.Fatal(err)
	}
	if !restored.IsAuthenticated() || !bytes.Equal(restored.auth.TachyonAuthToken, p.auth.TachyonAuthToken) ||
		!restored.auth.TachyonExpiry.Equal(p.auth.TachyonExpiry) || !restored.auth.HasCookies() {
		t.Fatal("renewed session was not restored")
	}
	info, err := os.Stat(p.authPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("session permissions = %o", info.Mode().Perm())
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(p.authPath()), ".googlemessages-session-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary session files left behind: %v, %v", files, err)
	}
}

func TestUnclassifiedListenerFailurePreservesSession(t *testing.T) {
	p := sessionTestProvider(t)
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p.authPath())
	p.handleLibGMEventFrom(p.client, &events.ListenFatalError{Error: errors.New("connection reset")})
	after, err := os.ReadFile(p.authPath())
	if err != nil || !bytes.Equal(before, after) || !p.IsAuthenticated() {
		t.Fatal("non-authentication error destroyed the session")
	}
	event := (<-p.eventChan).(core.SyncStatusEvent)
	if event.Status != core.SyncStatusError || !strings.Contains(event.Message, "try again") {
		t.Fatalf("unexpected failure status: %+v", event)
	}
}

func TestRetiredClientCannotEraseOrRewriteSession(t *testing.T) {
	p := sessionTestProvider(t)
	oldClient := p.client
	p.newClientLocked()
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p.authPath())
	for _, event := range []any{
		&events.GaiaLoggedOut{},
		&events.ListenFatalError{Error: events.ErrInvalidCredentials},
		&events.AuthTokenRefreshed{},
		&events.PairSuccessful{},
	} {
		p.handleLibGMEventFrom(oldClient, event)
	}
	after, err := os.ReadFile(p.authPath())
	if err != nil || !bytes.Equal(before, after) || !p.IsAuthenticated() {
		t.Fatal("retired client changed the current session")
	}
	select {
	case event := <-p.eventChan:
		t.Fatalf("retired client emitted session status: %+v", event)
	default:
	}
}

func TestRejectedSessionCannotBeResurrectedByLateRefresh(t *testing.T) {
	p := sessionTestProvider(t)
	oldClient := p.client
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	p.handleLibGMEventFrom(oldClient, &events.ListenFatalError{Error: events.ErrInvalidCredentials})
	if p.IsAuthenticated() {
		t.Fatal("rejected session still authenticated")
	}
	event := (<-p.eventChan).(core.SyncStatusEvent)
	if event.Status != core.SyncStatusNeedsReauth {
		t.Fatalf("unexpected failure status: %+v", event)
	}
	p.handleLibGMEventFrom(oldClient, &events.AuthTokenRefreshed{})
	restored := NewProvider()
	restored.instance = p.instance
	restored.auth = libgm.NewAuthData()
	if err := restored.loadAuthLocked(); err != nil {
		t.Fatal(err)
	}
	if restored.IsAuthenticated() || restored.auth.HasCookies() || restored.auth.Browser == nil ||
		restored.auth.PairingID == uuid.Nil {
		t.Fatal("late refresh restored rejected cookies or cookie expiry destroyed phone pairing")
	}
}

func TestSessionSaveFailureIsReportedWithoutLosingInMemoryAuth(t *testing.T) {
	p := sessionTestProvider(t)
	if err := os.MkdirAll(filepath.Dir(p.authPath()), 0700); err != nil {
		t.Fatal(err)
	}
	// A directory at the destination makes atomic replacement fail.
	if err := os.Mkdir(p.authPath(), 0700); err != nil {
		t.Fatal(err)
	}
	p.handleLibGMEventFrom(p.client, &events.AuthTokenRefreshed{})
	event := (<-p.eventChan).(core.SyncStatusEvent)
	if event.Status != core.SyncStatusError || !p.IsAuthenticated() {
		t.Fatalf("unexpected save-failure result: %+v", event)
	}
}
