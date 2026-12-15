package googlemessages

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"
)

type pairingTransport func(*http.Request) (*http.Response, error)

func (f pairingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInvalidBotGuardTokenDoesNotTouchExistingSession(t *testing.T) {
	p := sessionTestProvider(t)
	oldClient, oldAuth := p.client, p.auth
	for _, token := range []string{`not-json`, `{"error":"timed out"}`, `{"token":"","salt":"salt"}`} {
		payload, _ := json.Marshal(map[string]string{botGuardTokenField: token})
		if _, err := p.StartGoogleAccountPairing(string(payload)); err == nil {
			t.Fatal("invalid attestation was accepted")
		}
		if p.client != oldClient || p.auth != oldAuth || !p.IsAuthenticated() {
			t.Fatal("invalid attestation mutated the previous session")
		}
	}
}

func TestRejectedPairingKeepsExistingSession(t *testing.T) {
	p := sessionTestProvider(t)
	oldClient, oldAuth := p.client, p.auth
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p.authPath())
	config, err := proto.Marshal(&gmproto.Config{
		ClientVersion: fmt.Sprintf("%04d%02d%02d", util.ConfigMessage.Year, util.ConfigMessage.Month, util.ConfigMessage.Day),
		DeviceInfo:    &gmproto.Config_DeviceInfo{Email: "test@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := exhttp.SensibleClientSettings
	t.Cleanup(func() { exhttp.SensibleClientSettings = settings })
	requests := 0
	exhttp.SensibleClientSettings.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper {
		return pairingTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			status, body := 200, config
			if r.Method == http.MethodPost {
				status = 403
				body, _ = proto.Marshal(&gmproto.ErrorResponse{Type: 7, Message: "The caller does not have permission"})
			}
			return &http.Response{StatusCode: status, Request: r,
				Header: http.Header{"Content-Type": []string{libgm.ContentTypeProtobuf}},
				Body:   io.NopCloser(bytes.NewReader(body))}, nil
		})
	}
	cookies := map[string]string{}
	for _, name := range requiredCookies {
		cookies[name] = "new-browser-cookie"
	}
	raw, _ := json.Marshal(cookies)
	_, err = p.StartGoogleAccountPairing(string(raw))
	if err == nil || !strings.Contains(err.Error(), "Google refused") || requests != 2 {
		t.Fatalf("unexpected pairing result: requests=%d error=%v", requests, err)
	}
	after, readErr := os.ReadFile(p.authPath())
	if readErr != nil || !bytes.Equal(before, after) || p.client != oldClient || p.auth != oldAuth ||
		p.auth.Cookies["SAPISID"] != "cookie" {
		t.Fatal("rejected pairing mutated the previous session")
	}
}

func TestBotGuardRetrySendsTokenAndBrowserHeadersWithoutPersistingThem(t *testing.T) {
	p := sessionTestProvider(t)
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p.authPath())
	config, err := proto.Marshal(&gmproto.Config{
		ClientVersion: fmt.Sprintf("%04d%02d%02d", util.ConfigMessage.Year, util.ConfigMessage.Month, util.ConfigMessage.Day),
		DeviceInfo:    &gmproto.Config_DeviceInfo{Email: "test@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := exhttp.SensibleClientSettings
	t.Cleanup(func() { exhttp.SensibleClientSettings = settings })
	signIns := 0
	exhttp.SensibleClientSettings.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper {
		return pairingTransport(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.Header.Get("Cookie"), botGuardTokenField) {
				t.Error("BotGuard token leaked into Cookie header")
			}
			status, body := 200, config
			if r.Method == http.MethodPost {
				signIns++
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var request gmproto.SignInGaiaRequest
				if err := pblite.Unmarshal(payload, &request); err != nil {
					t.Fatal(err)
				}
				if signIns == 1 {
					if request.GetInner().GetBotGuardToken() != nil {
						t.Error("initial sign-in unexpectedly contains attestation")
					}
					body, _ = proto.Marshal(events.ErrAttestationRequired.Data)
				} else {
					token := request.GetInner().GetBotGuardToken()
					if token.GetSnapshot() != "test-snapshot" || string(token.GetSalt()) != "test-salt" || token.GetIsRetry() != 1 {
						t.Error("missing attestation in retry protobuf")
					}
					for key, want := range map[string]string{
						"User-Agent": "test-browser", "Sec-Ch-Ua": "test-brands",
						"Sec-Ch-Ua-Mobile": "?0", "Sec-Ch-Ua-Platform": `"macOS"`,
					} {
						if r.Header.Get(key) != want {
							t.Errorf("retry missing browser header %s", key)
						}
					}
					// Stop before real polling or sending any phone commands.
					body, _ = proto.Marshal(events.ErrCallerNoPermission.Data)
				}
				status = 403
			}
			return &http.Response{StatusCode: status, Request: r,
				Header: http.Header{"Content-Type": []string{libgm.ContentTypeProtobuf}},
				Body:   io.NopCloser(bytes.NewReader(body))}, nil
		})
	}
	cookies := map[string]string{}
	for _, name := range requiredCookies {
		cookies[name] = "browser-cookie"
	}
	checks := 0
	_, err = pairWithBotGuard(cookies, p.StartGoogleAccountPairing, func() (map[string]string, error) {
		checks++
		cookies[botGuardTokenField] = `{"token":"test-snapshot","salt":"test-salt","user_agent":"test-browser","sec_ch_ua":"test-brands","sec_ch_ua_mobile":"?0","sec_ch_ua_platform":"\"macOS\""}`
		return cookies, nil
	})
	if !errors.Is(err, events.ErrCallerNoPermission) || signIns != 2 || checks != 1 {
		t.Fatalf("unexpected retry outcome: signIns=%d checks=%d err=%v", signIns, checks, err)
	}
	after, readErr := os.ReadFile(p.authPath())
	if readErr != nil || !bytes.Equal(before, after) || p.auth.Cookies[botGuardTokenField] != "" {
		t.Fatal("attestation or rejected login changed persisted session")
	}
}
