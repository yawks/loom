package googlemessages

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"Loom/pkg/core"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/util/exhttp"
	"google.golang.org/protobuf/proto"
)

func TestPolling401RechecksSessionBeforeInvalidatingCookies(t *testing.T) {
	for _, invalidLogin := range []bool{false, true} {
		t.Run(fmt.Sprintf("login_rejected_%t", invalidLogin), func(t *testing.T) {
			p := sessionTestProvider(t)
			if err := p.saveAuthLocked(); err != nil {
				t.Fatal(err)
			}
			oldClient := p.client
			settings := exhttp.SensibleClientSettings
			t.Cleanup(func() { exhttp.SensibleClientSettings = settings })
			var requests atomic.Int32
			exhttp.SensibleClientSettings.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper {
				return pairingTransport(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					if !invalidLogin {
						return nil, errors.New("network offline after wake")
					}
					// The initial polling 401 is followed by a separate
					// /web/config request that independently rejects login.
					if r.Method != http.MethodGet {
						t.Error("recovery did not validate config first")
					}
					body, _ := proto.Marshal(events.ErrInvalidCredentials.Data)
					return &http.Response{StatusCode: 401, Request: r,
						Header: http.Header{"Content-Type": []string{libgm.ContentTypeProtobuf}},
						Body:   io.NopCloser(bytes.NewReader(body))}, nil
				})
			}
			p.handleLibGMEventFrom(oldClient, &events.ListenFatalError{Error: events.HTTPError{
				Action: "polling", Resp: &http.Response{StatusCode: 401},
			}})
			select {
			case raw := <-p.eventChan:
				event := raw.(core.SyncStatusEvent)
				if got := event.Status == core.SyncStatusNeedsReauth; got != invalidLogin {
					t.Fatalf("unexpected recovery result: %+v", event)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("polling recovery did not terminate")
			}
			// Wait for the bounded recovery to release the lifecycle lock.
			p.connectionMu.Lock()
			p.connectionMu.Unlock()
			if requests.Load() != 1 {
				t.Fatalf("recovery requested config %d times, want one", requests.Load())
			}
			if got := p.IsAuthenticated(); got == invalidLogin {
				t.Fatalf("authenticated=%t after fresh login validation (rejected=%t)", got, invalidLogin)
			}
			restored := NewProvider()
			restored.instance, restored.auth = p.instance, libgm.NewAuthData()
			if err := restored.loadAuthLocked(); err != nil {
				t.Fatal(err)
			}
			if got := restored.auth.HasCookies(); got == invalidLogin {
				t.Fatal("persisted cookies do not reflect fresh validation result")
			}
			if restored.auth.Browser == nil {
				t.Fatal("polling error destroyed phone pairing")
			}
		})
	}
}

func TestConsecutivePolling401sDoNotStartAnUnboundedRecoveryLoop(t *testing.T) {
	p := sessionTestProvider(t)
	p.pollingAuthRetries = 1 // One fresh reconnection already failed to open.
	p.handleLibGMEventFrom(p.client, &events.ListenFatalError{Error: events.HTTPError{
		Action: "polling", Resp: &http.Response{StatusCode: 401},
	}})
	event := (<-p.eventChan).(core.SyncStatusEvent)
	if event.Status != core.SyncStatusNeedsReauth || p.IsAuthenticated() {
		t.Fatalf("repeated rejection was not terminal: %+v", event)
	}
}

func TestRecoveredStreamResetsPollingAuthRetryBudget(t *testing.T) {
	p := sessionTestProvider(t)
	oldClient := p.client
	p.newClientLocked()
	p.pollingAuthRetries = 1
	p.handleLibGMEventFrom(oldClient, &events.ListenRecovered{})
	if p.pollingAuthRetries != 1 {
		t.Fatal("retired stream reset the recovery budget")
	}
	p.handleLibGMEventFrom(p.client, &events.ListenRecovered{})
	if p.pollingAuthRetries != 0 {
		t.Fatal("successfully opened stream did not reset the recovery budget")
	}
}

func TestWakeRetainsCookiesRotatedOutsideTokenRefresh(t *testing.T) {
	p := sessionTestProvider(t)
	if err := p.saveAuthLocked(); err != nil {
		t.Fatal(err)
	}
	// Any libgm HTTP response can rotate cookies without AuthTokenRefreshed.
	p.auth.UpdateCookiesFromResponse(&http.Response{Header: http.Header{
		"Set-Cookie": []string{"SAPISID=rotated-on-ack; Secure; Path=/"},
	}})
	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if p.auth.Cookies["SAPISID"] != "rotated-on-ack" {
		t.Fatal("wake replaced the latest cookie with a stale disk snapshot")
	}
	if err := p.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if p.auth.Cookies["SAPISID"] != "rotated-on-ack" {
		t.Fatal("repeated wake discarded the rotated cookie")
	}
}
