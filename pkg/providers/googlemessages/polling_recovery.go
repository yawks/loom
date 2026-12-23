package googlemessages

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"Loom/pkg/core"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

// A 401 from a pre-sleep polling stream is not sufficient evidence that the
// Google login expired. Keep its credentials and try one new transport, which
// fetches /web/config before renewing the token and opening polling again.
// A second 401 without ListenRecovered follows the normal auth-failure path.
func (p *Provider) recoverPollingUnauthorized(source *libgm.Client) bool {
	p.mu.Lock()
	if source != nil && source != p.client {
		p.mu.Unlock()
		return true
	}
	if p.pollingAuthRetries >= 1 {
		p.mu.Unlock()
		return false
	}
	p.pollingAuthRetries++
	// This callback runs after the failed request has updated cookies. Capture
	// those too, instead of restoring an older on-disk cookie snapshot.
	if err := p.saveAuthLocked(); err != nil {
		log.Printf("[%s] Unable to save session before polling recovery for %s: %v", providerID, p.instance, err)
	}
	auth := libgm.NewAuthData()
	if err := json.Unmarshal(p.authSnapshot, auth); err != nil {
		p.mu.Unlock()
		log.Printf("[%s] Unable to restore session for polling recovery: %v", providerID, err)
		p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: "Google Messages session could not be prepared for reconnection. Please try again.", Progress: -1})
		return true // A local storage failure must not invalidate Google cookies.
	}
	oldClient := p.client
	p.auth = auth
	p.newClientLocked()
	client := p.client
	ctx := p.clientCtx
	p.mu.Unlock()

	// Never make requests from libgm's synchronous event callback. There can
	// be at most one recovery until a new stream has successfully opened.
	go func() {
		oldClient.Disconnect()
		p.reconnectPollingClient(client, ctx)
	}()
	return true
}

func (p *Provider) reconnectPollingClient(client *libgm.Client, ctx context.Context) {
	p.connectionMu.Lock()
	defer p.connectionMu.Unlock()
	p.mu.RLock()
	current := p.client == client && ctx.Err() == nil
	p.mu.RUnlock()
	if !current {
		return // A wake/manual reconnect or new pairing already superseded us.
	}
	if err := p.connectLocked(); err != nil {
		p.mu.RLock()
		current = p.client == client && ctx.Err() == nil
		p.mu.RUnlock()
		if !current {
			return
		}
		if p.RequiresReauthentication(err) {
			p.invalidateCredentialsFrom(client, fmt.Sprintf("Google Messages rejected reconnection after refreshing the saved session. Please sign in again: %v", err), pairingWasRevoked(err))
		} else {
			// A network error must not turn a recoverable session into an
			// authentication failure. The app/manual sync can try again.
			p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: fmt.Sprintf("Google Messages reconnection failed. Please try again: %v", err), Progress: -1})
		}
	}
}
