package googlemessages

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"Loom/pkg/core"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
	"go.mau.fi/util/exhttp"
	"google.golang.org/protobuf/proto"
)

func TestWakeDisconnectIsolatesSessionFromRetiredClient(t *testing.T) {
	p := sessionTestProvider(t)
	p.auth.TachyonAuthToken = []byte("latest-token")
	p.handleLibGMEventFrom(p.client, &events.AuthTokenRefreshed{})
	oldClient, oldCtx := p.client, p.clientCtx

	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if oldCtx.Err() == nil || p.clientCtx.Err() != nil {
		t.Fatal("retired connection was not cancelled independently of its replacement")
	}
	if p.auth == oldClient.AuthData || p.client.AuthData != p.auth {
		t.Fatal("replacement shares mutable session data with retired client")
	}
	// Simulate requests completing after a laptop wakes up and the old
	// transport has been stopped.
	oldClient.AuthData.TachyonAuthToken = nil
	oldClient.AuthData.Browser = nil
	oldClient.AuthData.SetCookies(nil)
	p.handleLibGMEventFrom(oldClient, &events.GaiaLoggedOut{})
	p.handleLibGMEventFrom(oldClient, &events.AuthTokenRefreshed{})
	if !p.IsAuthenticated() || string(p.auth.TachyonAuthToken) != "latest-token" {
		t.Fatal("retired client changed the resumed session")
	}
	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if !p.IsAuthenticated() || string(p.auth.TachyonAuthToken) != "latest-token" {
		t.Fatal("repeated wake lost the saved session")
	}
}

func TestReconnectRefreshesAndSavesCookiesBeforeTokenRenewal(t *testing.T) {
	p := sessionTestProvider(t)
	config, err := proto.Marshal(&gmproto.Config{
		ClientVersion: fmt.Sprintf("%04d%02d%02d", util.ConfigMessage.Year, util.ConfigMessage.Month, util.ConfigMessage.Day),
		DeviceInfo:    &gmproto.Config_DeviceInfo{Email: "test@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rejected, _ := proto.Marshal(events.ErrInvalidCredentials.Data)
	settings := exhttp.SensibleClientSettings
	t.Cleanup(func() { exhttp.SensibleClientSettings = settings })
	requests := []string{}
	exhttp.SensibleClientSettings.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper {
		return pairingTransport(func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.Method)
			headers := http.Header{"Content-Type": []string{libgm.ContentTypeProtobuf}}
			status, body := 200, config
			if r.Method == http.MethodGet {
				headers.Add("Set-Cookie", "SAPISID=renewed-cookie; Secure; Path=/")
			} else {
				if cookie, err := r.Cookie("SAPISID"); err != nil || cookie.Value != "renewed-cookie" {
					t.Error("token renewal did not use refreshed Google cookies")
				}
				status, body = 401, rejected
			}
			return &http.Response{StatusCode: status, Request: r, Header: headers,
				Body: io.NopCloser(bytes.NewReader(body))}, nil
		})
	}
	// Recreate the transport as on wake, using the test server instead of Google.
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	err = p.Connect()
	if !errors.Is(err, events.ErrInvalidCredentials) || strings.Join(requests, ",") != "GET,POST" {
		t.Fatalf("unexpected reconnect sequence: %v, %v", requests, err)
	}
	restored := NewProvider()
	restored.instance, restored.auth = p.instance, libgm.NewAuthData()
	if err := restored.loadAuthLocked(); err != nil {
		t.Fatal(err)
	}
	if restored.auth.Cookies["SAPISID"] != "renewed-cookie" || !restored.IsAuthenticated() {
		t.Fatal("cookie refresh was not saved before token renewal")
	}
}

func TestRevokedPairingRetainsGoogleCookiesButCannotReconnect(t *testing.T) {
	p := sessionTestProvider(t)
	p.handleLibGMEventFrom(p.client, &events.GaiaLoggedOut{})
	// Discard the original event, then check what a subsequent wake reports.
	<-p.eventChan
	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	err := p.Connect()
	if !p.RequiresReauthentication(err) || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revocation cause was hidden by reconnect: %v", err)
	}
	event := core.SyncFailureEvent(p, p.instance, err)
	if event.Status != core.SyncStatusNeedsReauth {
		t.Fatalf("missing pairing was treated as a temporary sync failure: %+v", event)
	}
	restored := NewProvider()
	restored.instance, restored.auth = p.instance, libgm.NewAuthData()
	if err := restored.loadAuthLocked(); err != nil {
		t.Fatal(err)
	}
	if restored.IsAuthenticated() || restored.auth.Browser != nil || restored.auth.Cookies["SAPISID"] != "cookie" {
		t.Fatal("pairing revocation destroyed Google cookies or left an active pairing")
	}
}

func TestMissingPairingIsAuthenticationFailure(t *testing.T) {
	p := sessionTestProvider(t)
	p.auth = libgm.NewAuthData()
	event := core.SyncFailureEvent(p, p.instance, p.Connect())
	if event.Status != core.SyncStatusNeedsReauth {
		t.Fatalf("unexpected missing pairing status: %+v", event)
	}
	if _, err := os.Stat(p.authPath()); !os.IsNotExist(err) {
		t.Fatal("missing pairing unexpectedly created a session file")
	}
}
