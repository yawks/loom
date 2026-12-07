// Package deltachat adapts the official Chatmail core, not the email protocol.
package deltachat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"Loom/pkg/core"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
)

// Keep this version in sync with rpc-client-go and scripts/install-deltachat.py.
const EngineVersion = "2.56.0"

type Provider struct {
	mu                       sync.RWMutex
	lifecycle                sync.Mutex
	syncMu                   sync.Mutex
	config                   core.ProviderConfig
	instanceID, directory    string
	transport                *dc.IOTransport
	rpc                      *dc.Rpc
	account                  uint32
	authenticated, connected bool
	ctx                      context.Context
	cancel                   context.CancelFunc
	wg                       sync.WaitGroup
	events                   chan core.ProviderEvent
	wake                     chan struct{}
	dirty                    map[uint32]bool
	dirtyMessages            map[uint32]map[uint32]bool
	readStates               map[string]bool // guarded by syncMu
	historyLoaded            bool            // guarded by syncMu
}

var _ core.Provider = (*Provider)(nil)

func NewProvider() *Provider {
	return &Provider{events: make(chan core.ProviderEvent, 256), wake: make(chan struct{}, 1), dirty: make(map[uint32]bool), dirtyMessages: make(map[uint32]map[uint32]bool), readStates: make(map[string]bool)}
}

// Init imports locally before configuration is persisted. No network IO starts
// until Connect. The caller's one-shot passphrase is erased even on failure.
func (p *Provider) Init(config core.ProviderConfig) error {
	passphrase, _ := config.GetString("backup_passphrase")
	delete(config, "backup_passphrase")
	id, _ := config.GetString("_instance_id")
	if !strings.HasPrefix(id, "deltachat-") || filepath.Base(id) != id || strings.ContainsAny(id, `/\`) {
		return errors.New("deltachat: invalid or missing provider instance ID")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	p.instanceID, p.directory = id, filepath.Join(base, "Loom", id, "chatmail")
	p.config = maps.Clone(config)
	if err = os.MkdirAll(p.directory, 0700); err != nil {
		return err
	}
	if err = p.open(); err != nil {
		return err
	}
	defer p.closeTransport()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rpc := *p.rpc
	rpc.Context = ctx
	account, err := restoreProfile(&rpc, config, passphrase)
	if err != nil {
		return err
	}
	p.account, p.authenticated = account, true
	// No backup, keys or passwords are copied into Loom's configuration JSON.
	delete(config, "backup_path")
	delete(p.config, "backup_path")
	return nil
}

func restoreProfile(rpc *dc.Rpc, config core.ProviderConfig, passphrase string) (uint32, error) {
	accounts, err := rpc.GetAllAccountIds()
	if err != nil {
		return 0, err
	}
	var configured []uint32
	for _, id := range accounts {
		ok, err := rpc.IsConfigured(id)
		if err != nil {
			return 0, err
		}
		if ok {
			configured = append(configured, id)
		}
	}
	if len(configured) > 1 {
		return 0, errors.New("deltachat: multiple profiles in one provider directory")
	}
	if len(configured) == 1 {
		return configured[0], nil
	}
	path, _ := config.GetString("backup_path")
	if path == "" {
		return 0, errors.New("deltachat: export your existing profile from Delta Chat and select its backup; email credentials alone cannot restore encryption keys or history")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, errors.New("deltachat: backup must be an existing regular file")
	}
	id, err := rpc.AddAccount()
	if err != nil {
		return 0, err
	}
	// A failed/partial import must never become the selected identity.
	if err = rpc.ImportBackup(id, path, &passphrase); err != nil {
		removePartialProfile(rpc, id)
		return 0, fmt.Errorf("deltachat: backup import failed (check the backup password and engine version): %w", err)
	}
	ok, err := rpc.IsConfigured(id)
	if err != nil || !ok {
		removePartialProfile(rpc, id)
		return 0, errors.New("deltachat: imported backup does not contain a configured profile")
	}
	return id, nil
}

func removePartialProfile(rpc *dc.Rpc, id uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cleanup := *rpc
	cleanup.Context = ctx
	_ = cleanup.RemoveAccount(id)
}

func enginePath(config core.ProviderConfig) (string, error) {
	if path, _ := config.GetString("engine_path"); path != "" {
		return exec.LookPath(path)
	}
	name := "deltachat-rpc-server"
	if filepath.Separator == '\\' {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		for _, path := range []string{
			filepath.Join(filepath.Dir(exe), name),
			filepath.Join(filepath.Dir(exe), "..", "Resources", name),
		} {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				return path, nil
			}
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	// Development installation, independent of the GUI application's PATH.
	if base, err := os.UserConfigDir(); err == nil {
		path := filepath.Join(base, "Loom", "tools", name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", fmt.Errorf("deltachat: engine %s missing; run python3 scripts/install-deltachat.py", EngineVersion)
}

func (p *Provider) open() error {
	path, err := enginePath(p.config)
	if err != nil {
		return err
	}
	transport := dc.NewIOTransport()
	transport.Cmd, transport.AccountsDir = path, p.directory
	// Core diagnostics may contain sensitive transport details. Do not pipe raw
	// engine stderr into the application's normal logs.
	transport.Stderr = io.Discard
	if err = transport.Open(); err != nil {
		return fmt.Errorf("deltachat: start engine: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rpc := &dc.Rpc{Context: ctx, Transport: transport}
	checkCtx, checkCancel := context.WithTimeout(ctx, 15*time.Second)
	defer checkCancel()
	check := *rpc
	check.Context = checkCtx
	info, err := check.GetSystemInfo()
	if err == nil && strings.TrimPrefix(info["deltachat_core_version"], "v") != EngineVersion {
		err = fmt.Errorf("engine version %q does not match required %s", info["deltachat_core_version"], EngineVersion)
	}
	if err != nil {
		cancel()
		transport.Close()
		return fmt.Errorf("deltachat: %w", err)
	}
	p.mu.Lock()
	p.transport, p.rpc, p.ctx, p.cancel = transport, rpc, ctx, cancel
	p.mu.Unlock()
	return nil
}

func (p *Provider) closeTransport() {
	p.mu.Lock()
	cancel, transport := p.cancel, p.transport
	rpc, account, wasConnected := p.rpc, p.account, p.connected
	p.connected = false
	p.cancel, p.transport, p.rpc = nil, nil, nil
	p.mu.Unlock()
	if rpc != nil && wasConnected {
		ctx, done := context.WithTimeout(context.Background(), 3*time.Second)
		stop := *rpc
		stop.Context = ctx
		_ = stop.StopIo(account)
		done()
	}
	if cancel != nil {
		cancel()
	}
	if transport != nil {
		transport.Close()
	}
	p.wg.Wait()
}

func (p *Provider) GetConfig() core.ProviderConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return maps.Clone(p.config)
}
func (p *Provider) SetConfig(config core.ProviderConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, _ := config.GetString("_instance_id")
	if id != p.instanceID {
		return errors.New("deltachat: cannot change provider identity")
	}
	p.config = maps.Clone(config)
	delete(p.config, "backup_passphrase")
	delete(p.config, "backup_path")
	return nil
}
func (p *Provider) IsAuthenticated() bool { p.mu.RLock(); defer p.mu.RUnlock(); return p.authenticated }
func (p *Provider) IsConnected() bool     { p.mu.RLock(); defer p.mu.RUnlock(); return p.connected }
func (p *Provider) CurrentUserID() string { return "1" }

func (p *Provider) Connect() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	if p.IsConnected() {
		return nil
	}
	p.closeTransport()
	if !p.IsAuthenticated() {
		return errors.New("deltachat: import an existing profile first")
	}
	if err := p.open(); err != nil {
		return err
	}
	rpc, account, done, err := p.session(30 * time.Second)
	if err != nil {
		return err
	}
	defer done()
	if err = rpc.StartIo(account); err != nil {
		p.closeTransport()
		return err
	}
	p.mu.Lock()
	p.connected = true
	ctx, eventRPC := p.ctx, *p.rpc
	p.mu.Unlock()
	p.wg.Add(2)
	go p.eventLoop(ctx, &eventRPC, account)
	go p.syncLoop(ctx)
	p.schedule(0)
	return nil
}

func (p *Provider) Disconnect() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.closeTransport()
	return nil
}

// Delete only this provider's imported copy, never the source backup or the
// official client's profile. Init validates the instance-derived directory.
func (p *Provider) Cleanup() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.closeTransport()
	if p.directory == "" || p.instanceID == "" {
		return nil
	}
	if err := os.RemoveAll(p.directory); err != nil {
		return err
	}
	p.mu.Lock()
	p.authenticated = false
	p.mu.Unlock()
	return nil
}
func (p *Provider) StreamEvents() (<-chan core.ProviderEvent, error) { return p.events, nil }

func (p *Provider) session(timeout time.Duration) (*dc.Rpc, uint32, context.CancelFunc, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.rpc == nil || p.ctx.Err() != nil {
		return nil, 0, func() {}, errors.New("deltachat: disconnected")
	}
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	rpc := *p.rpc
	rpc.Context = ctx
	return &rpc, p.account, cancel, nil
}
func (p *Provider) emit(ctx context.Context, event core.ProviderEvent) {
	select {
	case p.events <- event:
	case <-ctx.Done():
	}
}
func (p *Provider) schedule(chat uint32) {
	p.mu.Lock()
	p.dirty[chat] = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Provider) scheduleMessage(chat, message uint32) {
	if chat == 0 || message == 0 {
		p.schedule(chat)
		return
	}
	p.mu.Lock()
	if _, exists := p.dirty[chat]; !exists {
		p.dirty[chat] = false
	}
	if p.dirtyMessages[chat] == nil {
		p.dirtyMessages[chat] = make(map[uint32]bool)
	}
	p.dirtyMessages[chat][message] = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Provider) eventLoop(ctx context.Context, rpc *dc.Rpc, account uint32) {
	defer p.wg.Done()
	for ctx.Err() == nil {
		event, err := rpc.GetNextEvent()
		if err != nil {
			if ctx.Err() == nil {
				p.mu.Lock()
				p.connected = false
				cancel := p.cancel
				p.mu.Unlock()
				p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, Status: core.SyncStatusError, Message: "Delta Chat engine interrupted; reconnect to resume"})
				if cancel != nil {
					cancel()
				}
			}
			return
		}
		if event.ContextId != account {
			continue
		}
		switch ev := event.Event.(type) {
		case *dc.EventTypeIncomingMsg:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
		case *dc.EventTypeMsgsChanged:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
		case *dc.EventTypeChatModified:
			p.schedule(ev.ChatId)
		case *dc.EventTypeContactsChanged:
			// A contact ID is not a chat ID; rediscover the affected DM metadata.
			p.schedule(0)
		case *dc.EventTypeMsgDelivered:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
		case *dc.EventTypeMsgRead:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
		case *dc.EventTypeMsgFailed:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
			p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, ConversationID: p.convID(ev.ChatId), Status: core.SyncStatusError,
				Message: "Delta Chat could not deliver a queued message; check the connection in the official client"})
		case *dc.EventTypeMsgsNoticed:
			p.schedule(ev.ChatId)
		case *dc.EventTypeMsgDeleted:
			p.scheduleMessage(ev.ChatId, ev.MsgId)
		case *dc.EventTypeIncomingMsgBunch, *dc.EventTypeEventChannelOverflow:
			p.schedule(0)
		}
	}
}

func (p *Provider) syncLoop(ctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.schedule(0)
			continue
		case <-p.wake:
		}
		// Coalesce bursts into one bounded worker, never one goroutine per message.
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		p.mu.Lock()
		dirty := p.dirty
		messages := p.dirtyMessages
		p.dirty = make(map[uint32]bool)
		p.dirtyMessages = make(map[uint32]map[uint32]bool)
		p.mu.Unlock()
		p.syncMu.Lock()
		err := p.syncChats(ctx, dirty, messages)
		p.syncMu.Unlock()
		if err != nil && ctx.Err() == nil {
			p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, Status: core.SyncStatusError, Message: "Delta Chat synchronization failed: " + err.Error()})
		} else if dirty[0] && ctx.Err() == nil {
			p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, Status: core.SyncStatusCompleted, Message: "Delta Chat synchronization complete", Progress: 100})
		}
	}
}

func (p *Provider) GetCapabilities() core.Capabilities {
	return core.Capabilities{SupportsReadReceipts: true, SupportsEditMessage: true, SupportsDeleteMessage: true}
}
