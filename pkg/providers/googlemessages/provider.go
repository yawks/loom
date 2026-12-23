// Package googlemessages adapts Google Messages for Loom using mautrix/libgm.
package googlemessages

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/logging"
	"Loom/pkg/models"
	"Loom/pkg/providers/messageformat"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"gorm.io/gorm"
)

const providerID = "googlemessages"

// Provider implements the Google Messages web protocol. libgm manages the
// encrypted phone relay session; Loom owns the per-instance session file.
type Provider struct {
	unsupportedProvider

	mu                 sync.RWMutex
	connectionMu       sync.Mutex
	simCards           map[string]*gmproto.SIMCard
	simSettingsKnown   bool
	identityDiagnostic identityDiagnostic
	config             core.ProviderConfig
	client             *libgm.Client
	clientCtx          context.Context
	clientCancel       context.CancelFunc
	auth               *libgm.AuthData
	authSnapshot       []byte
	authFailure        string
	pollingAuthRetries int
	logger             *logging.ProviderLogger
	pairing            *libgm.PairingSession
	eventChan          chan core.ProviderEvent
	instance           string
	emoji              string
	fullMediaRequests  map[string]fullMediaRequest
}

var _ core.Provider = (*Provider)(nil)
var _ core.PhoneConversationCreator = (*Provider)(nil)
var _ core.GlobalHistorySyncer = (*Provider)(nil)
var _ core.PersistedContactProfileProvider = (*Provider)(nil)

func (p *Provider) UsesPersistedContactProfiles() bool { return false }

func NewProvider() *Provider {
	return &Provider{
		eventChan:         make(chan core.ProviderEvent, 500),
		config:            make(core.ProviderConfig),
		fullMediaRequests: make(map[string]fullMediaRequest),
	}
}

func (p *Provider) Init(config core.ProviderConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.config = config
	p.instance, _ = config.GetString("_instance_id")
	if p.instance == "" {
		p.instance = providerID + "-1"
	}
	var loggerErr error
	p.logger, loggerErr = logging.GetLogger(providerID, p.instance)
	if loggerErr != nil {
		log.Printf("[%s] Session diagnostics unavailable: %v", providerID, loggerErr)
	}
	p.auth = libgm.NewAuthData()
	if err := p.loadAuthLocked(); err != nil {
		return err
	}
	p.newClientLocked()
	p.traceSessionLocked("loaded", "")
	return p.repairParticipantIDs()
}

func (p *Provider) newClientLocked() {
	if p.clientCancel != nil {
		p.clientCancel()
	}
	p.clientCtx, p.clientCancel = context.WithCancel(context.Background())
	p.simCards = nil
	p.simSettingsKnown = false
	p.client = libgm.NewClient(p.auth, nil, zerolog.Nop(), exhttp.SensibleClientSettings)
	client := p.client
	client.SetEventHandler(func(event any) {
		p.handleLibGMEventFrom(client, event)
	})
}

func (p *Provider) GetConfig() core.ProviderConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	copy := make(core.ProviderConfig, len(p.config))
	for key, value := range p.config {
		copy[key] = value
	}
	return copy
}

func (p *Provider) SetConfig(config core.ProviderConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if config == nil {
		return fmt.Errorf("%s: configuration cannot be nil", providerID)
	}
	p.config = config
	if instance, ok := config.GetString("_instance_id"); ok && instance != "" {
		p.instance = instance
	}
	return nil
}

func (p *Provider) IsAuthenticated() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.auth != nil && p.auth.Browser != nil && len(p.auth.TachyonAuthToken) > 0 && p.auth.HasCookies()
}

// Connect restores an existing Google-account pairing. New pairings must use
// StartGoogleAccountPairing: Google has removed the QR pairing flow.
func (p *Provider) Connect() error {
	p.connectionMu.Lock()
	defer p.connectionMu.Unlock()
	return p.connectLocked()
}

// connectLocked is shared with the single, bounded polling-401 recovery.
// The caller owns connectionMu, but must not hold mu across network calls.
func (p *Provider) connectLocked() error {
	p.mu.Lock()
	p.traceSessionLocked("connect_requested", "")
	p.mu.Unlock()
	p.mu.RLock()
	client := p.client
	clientCtx := p.clientCtx
	authenticated := p.auth != nil && p.auth.Browser != nil && len(p.auth.TachyonAuthToken) > 0
	hasCookies := p.auth != nil && p.auth.HasCookies()
	authFailure := p.authFailure
	p.mu.RUnlock()
	if client == nil {
		return fmt.Errorf("%s: provider is not initialized", providerID)
	}
	if authenticated && hasCookies {
		// Match the reference connector: /web/config refreshes Google cookies
		// before token renewal, especially after an idle/sleep interval.
		configCtx, cancel := context.WithTimeout(clientCtx, 30*time.Second)
		err := client.FetchConfig(configCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("%s: refresh Google session: %w", providerID, err)
		}
		if client.Config.GetDeviceInfo().GetEmail() == "" {
			p.invalidateCredentialsFrom(client, "Google no longer recognizes the saved login. Please sign in again.", false)
			return fmt.Errorf("%s: %w", providerID, errGoogleLoginRequired)
		}
		p.mu.Lock()
		if p.client != client {
			p.mu.Unlock()
			return fmt.Errorf("%s: connection was replaced", providerID)
		}
		err = p.saveAuthLocked()
		p.mu.Unlock()
		if err != nil {
			return fmt.Errorf("%s: save refreshed Google session: %w", providerID, err)
		}
		// libgm invokes AuthTokenRefreshed synchronously during Connect.
		// Never hold p.mu here: that callback must persist the new session.
		if err := client.Connect(clientCtx); err != nil {
			return fmt.Errorf("%s: connect: %w", providerID, err)
		}
		return nil
	}
	if authFailure != "" {
		return fmt.Errorf("%s: %s: %w", providerID, authFailure, errGoogleLoginRequired)
	}
	if authenticated {
		return fmt.Errorf("%s: saved Google login cookies are missing; sign in again: %w", providerID, errGoogleLoginRequired)
	}
	return fmt.Errorf("%s: %w", providerID, errGooglePairingRequired)
}

func (p *Provider) Disconnect() error {
	p.connectionMu.Lock()
	defer p.connectionMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.traceSessionLocked("disconnect_requested", "")
		oldClient := p.client
		// Restore a private copy of the last session snapshot. libgm's retired
		// client may still finish an in-flight refresh after Disconnect returns;
		// it must not mutate the replacement client's credentials.
		if len(p.authSnapshot) > 0 {
			auth := libgm.NewAuthData()
			if err := json.Unmarshal(p.authSnapshot, auth); err != nil {
				return fmt.Errorf("%s: restore session snapshot: %w", providerID, err)
			}
			// Cookies can rotate on any HTTP response, not just token refresh
			// events. Keep the latest ones when retiring the current client.
			p.auth.CookiesLock.RLock()
			auth.SetCookies(maps.Clone(p.auth.Cookies))
			p.auth.CookiesLock.RUnlock()
			p.auth = auth
		}
		// libgm's client owns a long-poll session, acknowledgement timers and
		// HTTP transports. Reusing that object after a laptop wake can leave the
		// provider attached to the dead pre-sleep session. Keep the persisted
		// pairing data, but give the next Connect a completely fresh client.
		p.newClientLocked()
		// Retire/cancel before stopping transports, so late logout callbacks
		// cannot invalidate the new connection.
		oldClient.Disconnect()
	}
	return nil
}

func (p *Provider) SyncHistory(since time.Time) error {
	return p.syncHistory(since, false)
}

// SyncAllHistory audits every conversation in the requested repair window.
// This is intentionally reserved for manual syncs by the application.
func (p *Provider) SyncAllHistory(since time.Time) error {
	return p.syncHistory(since, true)
}

func (p *Provider) syncHistory(since time.Time, auditAll bool) error {
	p.mu.RLock()
	client := p.client
	instance := p.instance
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return fmt.Errorf("%s: not authenticated", providerID)
	}
	p.emit(core.SyncStatusEvent{InstanceID: instance, Status: core.SyncStatusFetchingContacts, Message: "Fetching Google Messages conversations", Progress: 0})
	response, err := client.ListConversations(context.Background(), &gmproto.ListConversationsRequest{Count: 1000, Folder: gmproto.ListConversationsRequest_INBOX})
	if err != nil {
		p.emit(core.SyncStatusEvent{InstanceID: instance, Status: core.SyncStatusError, Message: "Unable to fetch Google Messages conversations", Progress: -1})
		return fmt.Errorf("%s: list conversations: %w", providerID, err)
	}
	conversations := response.GetConversations()
	initialSync := p.isInitialHistorySync()
	for index, remote := range conversations {
		if remote.GetConversationID() == "" {
			continue
		}
		if err := p.storeConversation(remote); err != nil {
			return err
		}
		// Read state is not a synchronization cursor: a message may have been read
		// on the phone before Loom sees it. Compare the authoritative remote tip
		// with SQLite instead, and let manual sync audit older holes as well.
		if !initialSync && !auditAll && p.hasStoredConversationTip(remote) {
			continue
		}
		progress := (index * 100) / max(1, len(conversations))
		p.emit(core.SyncStatusEvent{InstanceID: instance, Status: core.SyncStatusFetchingHistory, ConversationID: remote.GetConversationID(), Message: "Syncing Google Messages history", Progress: progress})
		limit := 2000
		conversationSince := since
		if !auditAll {
			conversationSince = p.conversationSyncSince(remote.GetConversationID(), since)
		}
		messages, err := p.GetConversationHistory(remote.GetConversationID(), limit, nil, &conversationSince)
		if err != nil {
			return err
		}
		newMessages := messages
		if !initialSync {
			newMessages = googleMessagesNotYetStored(messages)
		}
		if err := p.storeMessages(messages); err != nil {
			return err
		}
		if len(newMessages) > 0 {
			p.emit(core.MessageBatchEvent{
				InstanceID:     instance,
				ConversationID: remote.GetConversationID(),
				Messages:       newMessages,
				IsHistorical:   initialSync,
				ForceUnread:    !initialSync,
			})
		}
	}
	p.emit(core.SyncStatusEvent{InstanceID: instance, Status: core.SyncStatusCompleted, Message: "Google Messages sync completed", Progress: 100})
	p.emit(core.ContactStatusEvent{InstanceID: instance, UserID: "refresh", Status: "new_conversations_discovered"})
	return nil
}

func (p *Provider) hasStoredConversationTip(remote *gmproto.Conversation) bool {
	if db.DB == nil || remote.GetLatestMessageID() == "" {
		return false
	}
	instance := p.instance
	var count int64
	db.ForProvider(db.DB, instance).Messages().
		Where("messages.protocol_conv_id = ? AND messages.protocol_msg_id = ?", core.BuildConvID(instance, remote.GetConversationID()), remote.GetLatestMessageID()).
		Count(&count)
	return count > 0
}

// conversationSyncSince prevents the provider-wide completion watermark from
// skipping a conversation whose local tip is older. A small overlap also
// repairs messages committed around the edge of an interrupted sync.
func (p *Provider) conversationSyncSince(rawConversationID string, globalSince time.Time) time.Time {
	if db.DB == nil || p.instance == "" {
		return globalSince
	}
	var newest models.Message
	err := db.ForProvider(db.DB, p.instance).Messages().
		Where("messages.protocol_conv_id = ?", core.BuildConvID(p.instance, rawConversationID)).
		Order("messages.timestamp DESC").
		Limit(1).
		Find(&newest).Error
	if err != nil || newest.Timestamp.IsZero() {
		return globalSince
	}
	localSince := newest.Timestamp.Add(-5 * time.Minute)
	if globalSince.IsZero() || localSince.Before(globalSince) {
		return localSince
	}
	return globalSince
}

func googleMessagesNotYetStored(messages []models.Message) []models.Message {
	if len(messages) == 0 || db.DB == nil {
		return messages
	}
	ids := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.ProtocolMsgID != "" {
			ids = append(ids, message.ProtocolMsgID)
		}
	}
	if len(ids) == 0 {
		return messages
	}
	var storedIDs []string
	if err := db.DB.Model(&models.Message{}).Where("protocol_msg_id IN ?", ids).Pluck("protocol_msg_id", &storedIDs).Error; err != nil {
		// Failing open is safer than losing a genuinely new notification.
		return messages
	}
	stored := make(map[string]struct{}, len(storedIDs))
	for _, id := range storedIDs {
		stored[id] = struct{}{}
	}
	result := make([]models.Message, 0, len(messages))
	for _, message := range messages {
		if _, exists := stored[message.ProtocolMsgID]; !exists {
			result = append(result, message)
		}
	}
	return result
}

func (p *Provider) isInitialHistorySync() bool {
	if db.DB == nil {
		return true
	}
	p.mu.RLock()
	instance := p.instance
	p.mu.RUnlock()
	var count int64
	db.DB.Model(&models.Message{}).
		Joins("JOIN conversations ON conversations.protocol_conv_id = messages.protocol_conv_id").
		Joins("JOIN linked_accounts ON linked_accounts.id = conversations.linked_account_id").
		Where("linked_accounts.provider_instance_id = ?", instance).
		Limit(1).
		Count(&count)
	return count == 0
}

func (p *Provider) GetContacts() ([]models.LinkedAccount, error) {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return nil, fmt.Errorf("%s: not authenticated", providerID)
	}
	response, err := client.ListConversations(context.Background(), &gmproto.ListConversationsRequest{Count: 1000, Folder: gmproto.ListConversationsRequest_INBOX})
	if err != nil {
		return nil, fmt.Errorf("%s: list conversations: %w", providerID, err)
	}
	contacts := make([]models.LinkedAccount, 0, len(response.GetConversations()))
	for _, remote := range response.GetConversations() {
		contacts = append(contacts, p.linkedAccount(remote))
	}
	return contacts, nil
}

// GetGroupParticipants also serves direct conversations. This lets Loom show
// and locally rename a phone-number recipient before they have replied.
func (p *Provider) GetGroupParticipants(conversationID string) ([]models.GroupParticipant, error) {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return nil, fmt.Errorf("%s: not authenticated", providerID)
	}
	remote, err := client.GetConversation(context.Background(), core.StripConvID(conversationID))
	if err != nil {
		return nil, fmt.Errorf("%s: get conversation participants: %w", providerID, err)
	}
	participants := make([]models.GroupParticipant, 0, len(remote.GetParticipants()))
	for _, participant := range remote.GetParticipants() {
		if !participant.GetIsVisible() {
			continue
		}
		id := participant.GetID().GetParticipantID()
		if id == "" {
			continue
		}
		participants = append(participants, models.GroupParticipant{UserID: googleMessagesParticipantID(id), IsSelf: participant.GetIsMe()})
	}
	return participants, nil
}

func (p *Provider) GetContactName(contactID string) (string, error) {
	profile, err := p.GetContactProfile(contactID)
	return profile.DisplayName, err
}

// Qualified IDs always identify participants. Unqualified IDs identify the
// conversation-backed LinkedAccount, never a participant with the same number.
func (p *Provider) GetContactProfile(contactID string) (models.ContactProfile, error) {
	p.mu.RLock()
	client, instance := p.client, p.instance
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return models.ContactProfile{}, fmt.Errorf("%s: not authenticated", providerID)
	}
	if !strings.HasPrefix(contactID, participantPrefix) {
		conversation, err := client.GetConversation(context.Background(), core.StripConvID(contactID))
		if err != nil {
			return models.ContactProfile{}, err
		}
		for _, participant := range conversation.GetParticipants() {
			if !conversation.GetIsGroupChat() && !participant.GetIsMe() {
				profile := googleMessagesContactProfile(participant, instance)
				profile.UserID = contactID
				if conversation.GetName() != "" {
					profile.DisplayName = conversation.GetName()
				}
				return profile, nil
			}
		}
		return models.ContactProfile{UserID: contactID, ProviderInstanceID: instance, Protocol: providerID, DisplayName: conversation.GetName()}, nil
	}
	rawID := strings.TrimPrefix(contactID, participantPrefix)
	response, err := client.ListConversations(context.Background(), &gmproto.ListConversationsRequest{Count: 1000, Folder: gmproto.ListConversationsRequest_INBOX})
	if err != nil {
		return models.ContactProfile{}, err
	}
	for _, conversation := range response.GetConversations() {
		for _, participant := range conversation.GetParticipants() {
			if participant.GetID().GetParticipantID() == rawID {
				profile := googleMessagesContactProfile(participant, instance)
				if !participant.GetIsMe() && !conversation.GetIsGroupChat() && conversation.GetName() != "" {
					profile.DisplayName = conversation.GetName()
				}
				return profile, nil
			}
		}
	}
	return models.ContactProfile{}, fmt.Errorf("%s: participant not found", providerID)
}

func googleMessagesContactProfile(participant *gmproto.Participant, instance string) models.ContactProfile {
	number := strings.TrimSpace(participant.GetFormattedNumber())
	if number == "" {
		number = strings.TrimSpace(participant.GetID().GetNumber())
	}
	phones := []string{}
	if number != "" {
		phones = append(phones, number)
	}
	displayName := strings.TrimSpace(participant.GetFullName())
	if displayName == "" {
		displayName = strings.TrimSpace(participant.GetFirstName())
	}
	if displayName == "" {
		displayName = number
	}
	return models.ContactProfile{
		UserID: googleMessagesParticipantID(participant.GetID().GetParticipantID()), DisplayName: displayName,
		Protocol: providerID, ProviderInstanceID: instance,
		PhoneNumbers: phones, Emails: []string{}, ProviderFields: map[string]string{},
	}
}

func (p *Provider) GetConversationHistory(conversationID string, limit int, beforeTimestamp *time.Time, sinceTimestamp *time.Time) ([]models.Message, error) {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return nil, fmt.Errorf("%s: not authenticated", providerID)
	}
	if limit < 0 {
		return nil, fmt.Errorf("%s: limit must not be negative", providerID)
	}
	const pageSize int64 = 100
	maxMessages := limit
	if maxMessages == 0 {
		maxMessages = 2000 // bounded best-effort backfill; SyncHistory is called repeatedly.
	}
	var cursor *gmproto.Cursor
	messages := make([]models.Message, 0, min(maxMessages, 200))
	dmSenderName := p.dmSenderName(conversationID)
	for len(messages) < maxMessages {
		response, err := client.FetchMessages(context.Background(), conversationID, pageSize, cursor)
		if err != nil {
			return nil, fmt.Errorf("%s: fetch messages for %s: %w", providerID, conversationID, err)
		}
		page := response.GetMessages()
		if len(page) == 0 {
			break
		}
		oldest := time.Time{}
		for _, remote := range page {
			message := p.toModelMessage(remote, conversationID, dmSenderName)
			if message.ProtocolMsgID == "" {
				continue
			}
			if beforeTimestamp != nil && !message.Timestamp.Before(*beforeTimestamp) {
				continue
			}
			if sinceTimestamp != nil && message.Timestamp.Before(*sinceTimestamp) {
				oldest = message.Timestamp
				continue
			}
			messages = append(messages, message)
			if oldest.IsZero() || message.Timestamp.Before(oldest) {
				oldest = message.Timestamp
			}
			if len(messages) >= maxMessages {
				break
			}
		}
		if len(messages) >= maxMessages || (sinceTimestamp != nil && !oldest.IsZero() && oldest.Before(*sinceTimestamp)) {
			break
		}
		next := response.GetCursor()
		if next == nil || next.GetLastItemID() == "" || (cursor != nil && next.GetLastItemID() == cursor.GetLastItemID()) {
			break
		}
		cursor = next
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Timestamp.Before(messages[j].Timestamp) })
	return messages, nil
}

func (p *Provider) linkedAccount(remote *gmproto.Conversation) models.LinkedAccount {
	p.mu.RLock()
	instance := p.instance
	p.mu.RUnlock()
	name := remote.GetName()
	if name == "" {
		name = remote.GetConversationID()
	}
	// Google Messages does not expose contact presence. "offline" is Loom's
	// neutral/no-presence value and intentionally suppresses the status badge.
	extra := ""
	if !remote.GetIsGroupChat() {
		for _, participant := range remote.GetParticipants() {
			if participant.GetIsMe() {
				continue
			}
			profile := googleMessagesContactProfile(participant, instance)
			if len(profile.PhoneNumbers) > 0 {
				encoded, _ := json.Marshal(map[string]interface{}{"phoneNumbers": profile.PhoneNumbers})
				extra = string(encoded)
				break
			}
		}
	}
	return models.LinkedAccount{Protocol: providerID, ProviderInstanceID: instance, UserID: remote.GetConversationID(), Username: name, AvatarURL: remote.GetGroupAvatarURL(), IsGroup: remote.GetIsGroupChat(), Status: "offline", Extra: extra, ConversationID: remote.GetConversationID()}
}

func (p *Provider) storeConversation(remote *gmproto.Conversation) error {
	p.rememberConversationSIM(remote)
	if db.DB == nil {
		return nil
	}
	incomingAccount := p.linkedAccount(remote)
	var storedAccount models.LinkedAccount
	var storedMeta models.MetaContact
	var conversation models.Conversation
	nsConvID := core.BuildConvID(p.instance, remote.GetConversationID())
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		// GORM fills IDs during Create, so rebuild all retry-local models when a
		// SQLITE_BUSY snapshot causes db.Transaction to invoke this callback again.
		account := incomingAccount
		storedAccount = models.LinkedAccount{}
		storedMeta = models.MetaContact{}
		conversation = models.Conversation{}
		result := tx.Where("provider_instance_id = ? AND user_id = ?", account.ProviderInstanceID, account.UserID).First(&storedAccount)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			meta := models.MetaContact{DisplayName: account.Username, AvatarURL: account.AvatarURL}
			if err := tx.Create(&meta).Error; err != nil {
				return fmt.Errorf("%s: create conversation contact: %w", providerID, err)
			}
			account.ID = 0
			account.MetaContactID = meta.ID
			if err := tx.Create(&account).Error; err != nil {
				return fmt.Errorf("%s: store conversation account: %w", providerID, err)
			}
			storedAccount, storedMeta = account, meta
		} else if result.Error != nil {
			return result.Error
		} else {
			accountChanged := false
			if storedAccount.MetaContactID == 0 {
				meta := models.MetaContact{DisplayName: account.Username, AvatarURL: account.AvatarURL}
				if err := tx.Create(&meta).Error; err != nil {
					return fmt.Errorf("%s: create missing conversation contact: %w", providerID, err)
				}
				storedAccount.MetaContactID = meta.ID
				storedMeta = meta
				accountChanged = true
			}
			if storedAccount.Username != account.Username ||
				storedAccount.AvatarURL != account.AvatarURL ||
				storedAccount.IsGroup != account.IsGroup ||
				storedAccount.Status != account.Status ||
				(account.Extra != "" && storedAccount.Extra != account.Extra) {
				storedAccount.Username, storedAccount.AvatarURL, storedAccount.IsGroup, storedAccount.Status = account.Username, account.AvatarURL, account.IsGroup, account.Status
				if account.Extra != "" {
					storedAccount.Extra = account.Extra
				}
				accountChanged = true
			}
			if accountChanged {
				if err := tx.Save(&storedAccount).Error; err != nil {
					return err
				}
			}
		}

		// Google Messages conversation titles are authoritative. The message view
		// resolves its title through MetaContact, so update it with the same value.
		if storedAccount.MetaContactID != 0 {
			var meta models.MetaContact
			if err := tx.First(&meta, storedAccount.MetaContactID).Error; err == nil {
				if meta.DisplayName != storedAccount.Username || meta.AvatarURL != storedAccount.AvatarURL {
					meta.DisplayName, meta.AvatarURL = storedAccount.Username, storedAccount.AvatarURL
					if err := tx.Save(&meta).Error; err != nil {
						return err
					}
				}
				storedMeta = meta
			}
		}
		// In a DM, the conversation title is Google's authoritative contact name.
		// SenderParticipant.FullName can be stale or refer to another cached contact,
		// so also repair messages that were persisted before this metadata arrived.
		if !storedAccount.IsGroup && storedAccount.Username != "" && storedAccount.Username != storedAccount.UserID {
			if err := tx.Model(&models.Message{}).
				Where("protocol_conv_id = ? AND is_from_me = ? AND (sender_name IS NULL OR sender_name <> ?)", nsConvID, false, storedAccount.Username).
				Update("sender_name", storedAccount.Username).Error; err != nil {
				return err
			}
		}

		result = tx.Where("protocol_conv_id = ?", nsConvID).First(&conversation)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			conversation = models.Conversation{LinkedAccountID: storedAccount.ID, ProtocolConvID: nsConvID, IsGroup: remote.GetIsGroupChat(), GroupName: remote.GetName(), IsPinned: remote.GetPinned()}
			return tx.Create(&conversation).Error
		}
		if result.Error != nil {
			return result.Error
		}
		if conversation.LinkedAccountID != storedAccount.ID ||
			conversation.IsGroup != remote.GetIsGroupChat() ||
			conversation.GroupName != remote.GetName() ||
			conversation.IsPinned != remote.GetPinned() {
			conversation.LinkedAccountID, conversation.IsGroup, conversation.GroupName, conversation.IsPinned = storedAccount.ID, remote.GetIsGroupChat(), remote.GetName(), remote.GetPinned()
			return tx.Save(&conversation).Error
		}
		return nil
	})
	if err != nil {
		return err
	}
	if storedMeta.ID != 0 {
		db.ContactStore.UpsertMetaContact(storedMeta)
	}
	db.ContactStore.UpsertLinkedAccount(storedAccount)
	db.ContactStore.UpsertConversation(storedAccount.ID, conversation.ProtocolConvID)
	return nil
}

func (p *Provider) storeMessages(messages []models.Message) error {
	if db.DB == nil {
		return nil
	}
	ids := make([]string, 0, len(messages))
	conversationKeys := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.ProtocolMsgID != "" {
			ids = append(ids, message.ProtocolMsgID)
		}
		if message.ProtocolConvID != "" {
			conversationKeys = append(conversationKeys, message.ProtocolConvID)
		}
	}
	instance := p.instance
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		// Rebuild retry-local state inside the callback: db.Transaction may invoke
		// it again after SQLITE_BUSY_SNAPSHOT.
		var conversations []models.Conversation
		if err := db.ForProvider(tx, instance).Conversations().Where("protocol_conv_id IN ?", conversationKeys).Find(&conversations).Error; err != nil {
			return err
		}
		conversationIDs := make(map[string]uint, len(conversations))
		for _, conversation := range conversations {
			conversationIDs[conversation.ProtocolConvID] = conversation.ID
		}
		var storedMessages []models.Message
		if len(ids) > 0 {
			if err := db.ForProvider(tx, instance).Messages().Where("messages.protocol_msg_id IN ?", ids).Find(&storedMessages).Error; err != nil {
				return err
			}
		}
		existingByID := make(map[string]models.Message, len(storedMessages))
		for _, stored := range storedMessages {
			existingByID[stored.ProtocolMsgID] = stored
		}

		for _, incoming := range messages {
			message := incoming
			conversationID, ok := conversationIDs[message.ProtocolConvID]
			if !ok {
				return fmt.Errorf("%s: conversation %s is not stored", providerID, message.ProtocolConvID)
			}
			message.ConversationID = conversationID
			existing, exists := existingByID[message.ProtocolMsgID]
			if !exists {
				reactions := message.Reactions
				receipts := message.Receipts
				message.ID = 0
				message.Reactions = nil
				message.Receipts = nil
				if err := tx.Create(&message).Error; err != nil {
					return err
				}
				for index := range reactions {
					reactions[index].MessageID = message.ID
					if reactions[index].CreatedAt.IsZero() {
						reactions[index].CreatedAt = message.Timestamp
					}
				}
				if len(reactions) > 0 {
					if err := tx.Create(&reactions).Error; err != nil {
						return err
					}
				}
				if err := storeGoogleMessagesReceipts(tx, message.ID, receipts); err != nil {
					return err
				}
				existingByID[message.ProtocolMsgID] = message
			} else {
				if message.LocalIdentityID != "" {
					existing.LocalIdentityID, existing.LocalIdentityLabel, existing.LocalIdentityAddress = message.LocalIdentityID, message.LocalIdentityLabel, message.LocalIdentityAddress
				}
				existing.LocalIdentityApplicable = true
				if message.ReplacesMessageID != "" {
					existing.ReplacesMessageID = message.ReplacesMessageID
				}
				existing.Body, existing.Timestamp, existing.SenderID, existing.SenderName, existing.IsFromMe, existing.QuotedMessageID = message.Body, message.Timestamp, message.SenderID, message.SenderName, message.IsFromMe, message.QuotedMessageID
				if message.Attachments != "" {
					existing.Attachments = message.Attachments
				}
				if err := tx.Save(&existing).Error; err != nil {
					return err
				}
				if err := tx.Where("message_id = ?", existing.ID).Delete(&models.Reaction{}).Error; err != nil {
					return err
				}
				for index := range message.Reactions {
					message.Reactions[index].MessageID = existing.ID
					if message.Reactions[index].CreatedAt.IsZero() {
						// History snapshots have no reaction timestamp. This stable
						// fallback also repairs reactions incorrectly dated at sync time.
						message.Reactions[index].CreatedAt = message.Timestamp
					}
				}
				if len(message.Reactions) > 0 {
					if err := tx.Create(&message.Reactions).Error; err != nil {
						return err
					}
				}
				if err := storeGoogleMessagesReceipts(tx, existing.ID, message.Receipts); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func storeGoogleMessagesReceipts(database *gorm.DB, messageID uint, receipts []models.MessageReceipt) error {
	for _, receipt := range receipts {
		var existing models.MessageReceipt
		result := database.Where(
			"message_id = ? AND user_id = ? AND receipt_type = ?",
			messageID, receipt.UserID, receipt.ReceiptType,
		).First(&existing)
		if result.Error == nil {
			if receipt.Timestamp.After(existing.Timestamp) {
				existing.Timestamp = receipt.Timestamp
				if err := database.Save(&existing).Error; err != nil {
					return err
				}
			}
			continue
		}
		receipt.ID = 0
		receipt.MessageID = messageID
		if err := database.Create(&receipt).Error; err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) toModelMessage(remote *gmproto.Message, fallbackConversationID, dmSenderName string) models.Message {
	rawConvID := remote.GetConversationID()
	if rawConvID == "" {
		rawConvID = core.StripConvID(fallbackConversationID)
	}
	conversationID := core.BuildConvID(p.instance, rawConvID)
	parts := make([]string, 0, len(remote.GetMessageInfo()))
	for _, info := range remote.GetMessageInfo() {
		if content := info.GetMessageContent().GetContent(); content != "" {
			parts = append(parts, content)
		}
	}
	sender := remote.GetSenderParticipant()
	senderID, senderName, fromMe := remote.GetParticipantID(), "", false
	if sender != nil {
		senderID, senderName, fromMe = sender.GetID().GetParticipantID(), sender.GetFullName(), sender.GetIsMe()
	}
	if senderID == "" {
		senderID = remote.GetParticipantID()
	}
	if !fromMe && dmSenderName != "" {
		senderName = dmSenderName
	}
	timestamp := time.UnixMicro(remote.GetTimestamp())
	if remote.GetTimestamp() == 0 {
		timestamp = time.Now()
	}
	message := models.Message{ProtocolMsgID: remote.GetMessageID(), ProtocolConvID: conversationID, SenderID: googleMessagesParticipantID(senderID), SenderName: senderName, Body: strings.Join(parts, "\n"), Timestamp: timestamp, IsFromMe: fromMe, Attachments: p.mediaAttachmentsJSON(remote)}
	p.setMessageIdentity(&message, remote)
	if remote.GetTmpID() != "" {
		message.ReplacesMessageID = "temp-" + remote.GetTmpID()
	}
	if fromMe {
		message.Receipts = googleMessagesReceipts(remote.GetMessageStatus().GetStatus(), conversationID, timestamp)
	}
	for _, entry := range remote.GetReactions() {
		emoji := entry.GetData().GetUnicode()
		if emoji == "" {
			continue
		}
		for _, userID := range entry.GetParticipantIDs() {
			message.Reactions = append(message.Reactions, models.Reaction{UserID: googleMessagesParticipantID(userID), Emoji: emoji})
		}
	}
	if reply := remote.GetReplyMessage(); reply != nil && reply.GetMessageID() != "" {
		message.QuotedMessageID = ptr(reply.GetMessageID())
	}
	return message
}

// dmSenderName returns the authoritative conversation title only for DMs.
// Google Messages participant names are still used for groups.
func (p *Provider) dmSenderName(conversationID string) string {
	if db.DB == nil {
		return ""
	}
	var account models.LinkedAccount
	if err := db.DB.
		Where("provider_instance_id = ? AND user_id = ?", p.instance, core.StripConvID(conversationID)).
		First(&account).Error; err != nil {
		return ""
	}
	if account.IsGroup || account.Username == "" || account.Username == account.UserID {
		return ""
	}
	return account.Username
}

func googleMessagesReceipts(status gmproto.MessageStatusType, conversationID string, timestamp time.Time) []models.MessageReceipt {
	var receiptType string
	switch status {
	case gmproto.MessageStatusType_OUTGOING_DELIVERED:
		receiptType = string(core.ReceiptTypeDelivery)
	case gmproto.MessageStatusType_OUTGOING_DISPLAYED:
		receiptType = string(core.ReceiptTypeRead)
	default:
		return nil
	}
	// Google exposes an aggregate outgoing status rather than one status per RCS
	// participant. The conversation ID represents that remote side.
	return []models.MessageReceipt{{
		UserID:      conversationID,
		ReceiptType: receiptType,
		Timestamp:   timestamp,
	}}
}

// mediaAttachmentsJSON downloads encrypted Google Messages media into Loom's
// private cache. It is deliberately used by both history conversion and live
// events, so a received image follows the same durable path in either case.
func (p *Provider) mediaAttachmentsJSON(remote *gmproto.Message) string {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil {
		return ""
	}
	attachments := make([]models.Attachment, 0)
	for _, info := range remote.GetMessageInfo() {
		media := info.GetMediaContent()
		if media == nil {
			continue
		}
		attachment, err := p.downloadMediaAttachment(client, remote.GetMessageID(), media)
		if err == nil {
			attachments = append(attachments, attachment)
		} else if !errors.Is(err, errMediaNotAvailable) {
			log.Printf("[%s] unable to download media for message %s: %v", providerID, remote.GetMessageID(), err)
		}
		// Google frequently sends only a thumbnail first. Asking for the full
		// image causes a later message update containing the full media ID; that
		// update replaces the thumbnail attachment in Loom.
		if (media.GetMediaID() == "" || len(media.GetDecryptionKey()) == 0) && info.GetActionMessageID() != "" {
			p.requestFullMedia(client, remote.GetMessageID(), info.GetActionMessageID())
		}
	}
	if len(attachments) == 0 {
		return ""
	}
	data, err := json.Marshal(attachments)
	if err != nil {
		return ""
	}
	return string(data)
}

func downloadGoogleMessagesMedia(client *libgm.Client, mediaID string, key []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.DownloadMedia(ctx, mediaID, key)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return io.ReadAll(stream)
}

func (p *Provider) downloadMediaAttachment(client *libgm.Client, messageID string, media *gmproto.MediaContent) (models.Attachment, error) {
	mimeType := media.GetMimeType()
	mediaType := libgm.FormatToMediaType[media.GetFormat()]
	if mimeType == "" {
		mimeType = mediaType.Format
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	fileName := filepath.Base(media.GetMediaName())
	if fileName == "." || fileName == "" {
		extension := mediaType.Extension
		if extension == "" {
			extension = "bin"
		}
		fileName = "attachment." + extension
	}
	cacheDir, err := p.mediaCacheDir()
	if err != nil {
		return models.Attachment{}, err
	}
	var mediaID string
	var decryptionKey, data []byte
	usingThumbnail := false
	if media.GetMediaID() != "" && len(media.GetDecryptionKey()) > 0 {
		mediaID = media.GetMediaID()
		decryptionKey = media.GetDecryptionKey()
	} else if len(media.GetMediaData()) > 0 {
		data = media.GetMediaData()
	} else if media.GetThumbnailMediaID() != "" && len(media.GetThumbnailDecryptionKey()) > 0 {
		mediaID = media.GetThumbnailMediaID()
		decryptionKey = media.GetThumbnailDecryptionKey()
		usingThumbnail = true
	}
	if mediaID == "" && len(data) == 0 {
		return models.Attachment{}, errMediaNotAvailable
	}
	cacheID := mediaID
	if cacheID == "" {
		cacheID = "inline"
	}
	sum := sha256.Sum256([]byte(messageID + "\x00" + cacheID))
	cachePath := filepath.Join(cacheDir, fmt.Sprintf("%x", sum[:]))
	if extension := filepath.Ext(fileName); extension != "" {
		cachePath += extension
	}
	if _, err := os.Stat(cachePath); os.IsNotExist(err) {
		if len(data) == 0 {
			data, err = downloadGoogleMessagesMedia(client, mediaID, decryptionKey)
			if err != nil {
				return models.Attachment{}, err
			}
		}
		if err := os.WriteFile(cachePath, data, 0600); err != nil {
			return models.Attachment{}, err
		}
	} else if err != nil {
		return models.Attachment{}, err
	}
	attachment := models.Attachment{Type: attachmentTypeFromMIME(mimeType), URL: cachePath, FileName: fileName, FileSize: media.GetSize(), MimeType: mimeType}
	if usingThumbnail {
		attachment.Thumbnail = cachePath
	} else if media.GetThumbnailMediaID() != "" && len(media.GetThumbnailDecryptionKey()) > 0 {
		extension := filepath.Ext(cachePath)
		thumbnailPath := strings.TrimSuffix(cachePath, extension) + ".thumb" + extension
		if _, err := os.Stat(thumbnailPath); os.IsNotExist(err) {
			if data, err := downloadGoogleMessagesMedia(client, media.GetThumbnailMediaID(), media.GetThumbnailDecryptionKey()); err == nil {
				_ = os.WriteFile(thumbnailPath, data, 0600)
			}
		}
		if _, err := os.Stat(thumbnailPath); err == nil {
			attachment.Thumbnail = thumbnailPath
		}
	}
	return attachment, nil
}

func (p *Provider) requestFullMedia(client *libgm.Client, messageID, actionMessageID string) {
	requestID := messageID + "\x00" + actionMessageID
	if !p.claimFullMediaRequest(requestID, time.Now()) {
		return
	}

	go func() {
		defer func() { p.finishFullMediaRequest(requestID, time.Now()) }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.GetFullSizeImage(ctx, messageID, actionMessageID); err != nil {
			log.Printf("[%s] unable to request full media for message %s: %v", providerID, messageID, err)
		}
	}()
}

func (p *Provider) mediaCacheDir() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("%s: find media cache directory: %w", providerID, err)
	}
	cacheDir := filepath.Join(configDir, "Loom", p.instance, "googlemessages-attachments")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	return cacheDir, nil
}

func attachmentTypeFromMIME(mimeType string) string {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return "image"
	case strings.HasPrefix(mimeType, "video/"):
		return "video"
	case strings.HasPrefix(mimeType, "audio/"):
		return "audio"
	default:
		return "document"
	}
}

func ptr(value string) *string { return &value }

func (p *Provider) StreamEvents() (<-chan core.ProviderEvent, error) { return p.eventChan, nil }

func (p *Provider) MarkMessageAsRead(conversationID, messageID string) error {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return fmt.Errorf("%s: not authenticated", providerID)
	}
	if conversationID == "" || messageID == "" {
		return fmt.Errorf("%s: conversation ID and message ID are required", providerID)
	}
	// Conversation IDs stored by Loom are namespaced with the provider instance,
	// while Google Messages expects its original conversation ID on the wire.
	rawConvID := core.StripConvID(conversationID)
	if err := client.MarkRead(context.Background(), rawConvID, messageID); err != nil {
		return fmt.Errorf("%s: mark message as read: %w", providerID, err)
	}
	return nil
}

func (p *Provider) MarkConversationAsRead(conversationID string) error {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return fmt.Errorf("%s: not authenticated", providerID)
	}
	if conversationID == "" {
		return fmt.Errorf("%s: conversation ID is required", providerID)
	}
	rawConvID := core.StripConvID(conversationID)
	response, err := client.FetchMessages(context.Background(), rawConvID, 1, nil)
	if err != nil {
		return fmt.Errorf("%s: fetch latest message for read marker: %w", providerID, err)
	}
	if len(response.GetMessages()) == 0 || response.GetMessages()[0].GetMessageID() == "" {
		return nil
	}
	return p.MarkMessageAsRead(rawConvID, response.GetMessages()[0].GetMessageID())
}

func (p *Provider) GetCapabilities() core.Capabilities {
	return core.Capabilities{
		SupportsIdentitySelection:             true,
		ReadCursorAuthoritativeForNewMessages: true,
		SupportsReactions:                     true,
		SupportsDeleteMessage:                 true,
		SupportsReadReceipts:                  true,
		NativeEmojiReactions:                  true,
		SupportsContactDirectory:              true,
		SupportsDirectConversation:            true,
		SupportsPhoneNumberRecipient:          true,
	}
}

// CreatePhoneConversation starts or resolves a direct SMS/RCS conversation.
// The phone number does not need to exist in the Android contacts database.
func (p *Provider) CreatePhoneConversation(phoneNumber string) (*models.Conversation, error) {
	phoneNumber = strings.TrimSpace(phoneNumber)
	phoneNumber = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "").Replace(phoneNumber)
	if !validPhoneNumber(phoneNumber) {
		return nil, fmt.Errorf("%s: invalid phone number", providerID)
	}
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return nil, fmt.Errorf("%s: not authenticated", providerID)
	}
	response, err := client.GetOrCreateConversation(context.Background(), &gmproto.GetOrCreateConversationRequest{
		Numbers: []*gmproto.ContactNumber{{MysteriousInt: 2, Number: phoneNumber, Number2: phoneNumber}},
	})
	if err != nil {
		return nil, fmt.Errorf("%s: create phone conversation: %w", providerID, err)
	}
	remote := response.GetConversation()
	if remote.GetConversationID() == "" {
		return nil, fmt.Errorf("%s: no conversation returned (status: %s)", providerID, response.GetStatus())
	}
	if err := p.storeConversation(remote); err != nil {
		return nil, err
	}
	return &models.Conversation{
		ProtocolConvID: remote.GetConversationID(), IsGroup: false, GroupName: remote.GetName(),
	}, nil
}

func validPhoneNumber(value string) bool {
	international := strings.HasPrefix(value, "+")
	digits := strings.TrimPrefix(value, "+")
	minimumLength := 3
	if international {
		minimumLength = 6
	}
	if len(digits) < minimumLength || len(digits) > 15 {
		return false
	}
	for _, char := range digits {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

// SendMessage sends text and/or one media attachment. Google Messages has no
// thread API, therefore threadID is intentionally ignored.
func (p *Provider) SendMessage(conversationID, text string, file *core.Attachment, threadID *string) (*models.Message, error) {
	return p.sendMessage(conversationID, text, file, "")
}

func (p *Provider) SendReply(conversationID, text, quotedMessageID string) (*models.Message, error) {
	if quotedMessageID == "" {
		return nil, fmt.Errorf("%s: quoted message ID is required", providerID)
	}
	return p.sendMessage(conversationID, text, nil, quotedMessageID)
}

func (p *Provider) SendFile(conversationID string, file *core.Attachment, threadID *string) (*models.Message, error) {
	if file == nil {
		return nil, fmt.Errorf("%s: attachment is required", providerID)
	}
	return p.sendMessage(conversationID, "", file, "")
}

func (p *Provider) sendMessage(conversationID, text string, file *core.Attachment, quotedMessageID string) (*models.Message, error) {
	canonicalText := text
	providerText := messageformat.PlainText(text)
	if strings.TrimSpace(text) == "" && file == nil {
		return nil, fmt.Errorf("%s: message text or attachment is required", providerID)
	}
	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(p.instance, rawConvID)
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return nil, fmt.Errorf("%s: not authenticated", providerID)
	}
	conversation, err := client.GetConversation(context.Background(), rawConvID)
	if err != nil {
		return nil, fmt.Errorf("%s: get conversation for sending: %w", providerID, err)
	}
	identity, err := p.resolveSendingIdentity(nsConvID, conversation)
	if err != nil {
		return nil, err
	}
	tmpID := uuid.NewString()
	infos := make([]*gmproto.MessageInfo, 0, 2)
	if providerText != "" {
		infos = append(infos, &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: providerText}}})
	}
	if file != nil {
		mimeType := file.MimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		media, err := client.UploadMedia(context.Background(), file.Data, file.FileName, mimeType)
		if err != nil {
			return nil, fmt.Errorf("%s: upload attachment: %w", providerID, err)
		}
		infos = append(infos, &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MediaContent{MediaContent: media}})
	}
	request := &gmproto.SendMessageRequest{
		ConversationID: rawConvID,
		MessagePayload: &gmproto.MessagePayload{
			TmpID: tmpID, TmpID2: tmpID, ConversationID: rawConvID,
			ParticipantID: identity.GetSIMParticipant().GetID(), MessageInfo: infos,
		},
		SIMPayload: identity.GetSIMData().GetSIMPayload(),
		TmpID:      tmpID,
	}
	if quotedMessageID != "" {
		request.Reply = &gmproto.ReplyPayload{MessageID: quotedMessageID}
	}
	response, err := client.SendMessage(context.Background(), request)
	if err != nil {
		return nil, fmt.Errorf("%s: send message: %w", providerID, err)
	}
	if response.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return nil, fmt.Errorf("%s: send message rejected with status %s", providerID, response.GetStatus())
	}
	// Google confirms delivery asynchronously and does not return the final ID.
	// Return a local echo; the event stream later provides the canonical message.
	message := &models.Message{ProtocolMsgID: "temp-" + tmpID, ProtocolConvID: nsConvID, SenderID: googleMessagesParticipantID(identity.GetSIMParticipant().GetID()), Body: canonicalText, Timestamp: time.Now(), IsFromMe: true}
	applyMessageIdentity(message, canonicalIdentity(identity))
	if quotedMessageID != "" {
		message.QuotedMessageID = ptr(quotedMessageID)
	}
	return message, nil
}

func (p *Provider) AddReaction(conversationID, messageID, emoji string) error {
	return p.sendReaction(conversationID, messageID, emoji, gmproto.SendReactionRequest_ADD)
}

func (p *Provider) RemoveReaction(conversationID, messageID, emoji string) error {
	return p.sendReaction(conversationID, messageID, emoji, gmproto.SendReactionRequest_REMOVE)
}

func (p *Provider) sendReaction(conversationID, messageID, emoji string, action gmproto.SendReactionRequest_Action) error {
	if messageID == "" || emoji == "" {
		return fmt.Errorf("%s: message ID and emoji are required", providerID)
	}
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return fmt.Errorf("%s: not authenticated", providerID)
	}
	conversation, err := client.GetConversation(context.Background(), conversationID)
	if err != nil {
		return fmt.Errorf("%s: get conversation for reaction: %w", providerID, err)
	}
	response, err := client.SendReaction(context.Background(), &gmproto.SendReactionRequest{MessageID: messageID, ReactionData: gmproto.MakeReactionData(emoji), Action: action, SIMPayload: conversation.GetSimCard().GetSIMData().GetSIMPayload()})
	if err != nil {
		return fmt.Errorf("%s: send reaction: %w", providerID, err)
	}
	if !response.GetSuccess() {
		return fmt.Errorf("%s: reaction was rejected", providerID)
	}
	return nil
}

func (p *Provider) DeleteMessage(conversationID, messageID string) error {
	if messageID == "" {
		return fmt.Errorf("%s: message ID is required", providerID)
	}
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client == nil || !p.IsAuthenticated() {
		return fmt.Errorf("%s: not authenticated", providerID)
	}
	response, err := client.DeleteMessage(context.Background(), messageID)
	if err != nil {
		return fmt.Errorf("%s: delete message: %w", providerID, err)
	}
	if !response.GetSuccess() {
		return fmt.Errorf("%s: message deletion was rejected", providerID)
	}
	return nil
}

// StartGoogleAccountPairing starts the current Google Messages web pairing
// flow. cookieJSON is intentionally never copied into ProviderConfig.
func (p *Provider) StartGoogleAccountPairing(cookieJSON string) (string, error) {
	var cookies map[string]string
	if err := json.Unmarshal([]byte(cookieJSON), &cookies); err != nil {
		return "", fmt.Errorf("%s: cookies must be a JSON object: %w", providerID, err)
	}
	// This is ephemeral browser attestation data, not a Google cookie. Never
	// send it as a Cookie header or persist it in AuthData/ProviderConfig.
	botGuardToken, err := libgm.ParseBotGuardToken(cookies[botGuardTokenField])
	delete(cookies, botGuardTokenField)
	if err != nil {
		return "", fmt.Errorf("%s: Google security check failed: %w", providerID, err)
	}
	if botGuardToken != nil {
		botGuardToken.Token.IsRetry = 1
	}
	for _, name := range []string{"SID", "HSID", "SSID", "OSID", "APISID", "SAPISID"} {
		if cookies[name] == "" {
			return "", fmt.Errorf("%s: missing required cookie %s", providerID, name)
		}
	}

	p.connectionMu.Lock()
	defer p.connectionMu.Unlock()
	p.mu.RLock()
	initialized := p.client != nil
	p.mu.RUnlock()
	if !initialized {
		return "", fmt.Errorf("%s: provider is not initialized", providerID)
	}
	// Match upstream's new-login flow: never mix new browser credentials with
	// keys/device IDs belonging to an older pairing. Keep that session intact
	// if Google rejects the new attempt.
	auth := libgm.NewAuthData()
	auth.SetCookies(cookies)
	client := libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.SensibleClientSettings)
	client.SetEventHandler(func(event any) { p.handleLibGMEventFrom(client, event) })
	clientCtx, cancelClient := context.WithCancel(context.Background())
	adopted := false
	defer func() {
		if !adopted {
			cancelClient()
			client.Disconnect()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.FetchConfig(ctx); err != nil {
		return "", fmt.Errorf("%s: verify Google session: %w", providerID, err)
	}
	if client.Config.GetDeviceInfo().GetEmail() == "" {
		return "", fmt.Errorf("%s: Google Messages did not recognize the browser login; complete sign-in and account selection before retrying", providerID)
	}
	emoji, pairing, err := client.StartGaiaPairing(ctx, clientCtx, botGuardToken)
	if err != nil {
		if botGuardToken != nil && errors.Is(err, events.ErrAttestationRequired) {
			return "", fmt.Errorf("%s: Google rejected the browser security check; no further automatic retry was made. Try pairing in Google Messages for Web to check the account: %w", providerID, err)
		}
		return "", pairingStartError(err)
	}
	p.mu.Lock()
	oldClient := p.client
	if p.clientCancel != nil {
		p.clientCancel()
	}
	p.auth = auth
	p.authSnapshot = nil
	p.authFailure = ""
	p.pollingAuthRetries = 0
	p.client = client
	p.clientCtx = clientCtx
	p.clientCancel = cancelClient
	p.simCards = nil
	p.simSettingsKnown = false
	p.pairing = pairing
	p.emoji = emoji
	p.traceSessionLocked("pairing_started", "")
	p.mu.Unlock()
	adopted = true
	oldClient.Disconnect()
	return emoji, nil
}

// CompleteGoogleAccountPairing waits for the user to confirm the displayed
// emoji in Google Messages, then persists the private session.
func (p *Provider) CompleteGoogleAccountPairing() error {
	p.connectionMu.Lock()
	defer p.connectionMu.Unlock()
	p.mu.Lock()
	if p.pairing == nil || p.client == nil {
		p.mu.Unlock()
		return fmt.Errorf("%s: no Google account pairing is in progress", providerID)
	}
	pairing := p.pairing
	client := p.client
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := client.FinishGaiaPairing(ctx, pairing); err != nil {
		return fmt.Errorf("%s: confirm emoji on phone: %w", providerID, err)
	}

	// FinishGaiaPairing completes the cryptographic state on a temporary client
	// whose pre-pairing long-poll is still active. As in mautrix-gmessages'
	// reference connector, tear it down and reconnect using a fresh client built
	// from the completed AuthData. Reusing it can leave requests on the anonymous
	// polling session and leads to 401 errors on ListConversations.
	p.mu.Lock()
	if p.client != client {
		p.mu.Unlock()
		return fmt.Errorf("%s: pairing connection was replaced", providerID)
	}
	p.pairing = nil
	p.emoji = ""
	err := p.saveAuthLocked()
	if err == nil {
		// The temporary polling client may still finish a response after it
		// is retired. Do not share its mutable AuthData with the live client.
		auth := libgm.NewAuthData()
		err = json.Unmarshal(p.authSnapshot, auth)
		if err == nil {
			p.auth = auth
			p.newClientLocked()
		}
	}
	reconnectedClient := p.client
	reconnectedCtx := p.clientCtx
	p.mu.Unlock()
	client.Disconnect()
	if err != nil {
		return fmt.Errorf("%s: save Google session: %w", providerID, err)
	}
	if err := reconnectedClient.Connect(reconnectedCtx); err != nil {
		return fmt.Errorf("%s: connect completed Google session: %w", providerID, err)
	}
	p.mu.Lock()
	p.traceSessionLocked("pairing_completed", "")
	p.mu.Unlock()
	return nil
}

func (p *Provider) Cleanup() error {
	_ = p.Disconnect()
	return os.Remove(p.authPath())
}

func (p *Provider) handleLibGMEvent(event any) {
	p.handleLibGMEventFrom(nil, event)
}

func (p *Provider) handleLibGMEventFrom(source *libgm.Client, event any) {
	p.mu.RLock()
	current := source == nil || source == p.client
	p.mu.RUnlock()
	if !current {
		return
	}
	switch event := event.(type) {
	case *gmproto.Settings:
		p.updateSIMCards(event)
	case *libgm.WrappedMessage:
		if event.IsOld || event.Message == nil || event.GetMessageID() == "" {
			return
		}
		message := p.toModelMessage(event.Message, event.GetConversationID(), p.dmSenderName(event.GetConversationID()))
		// For a live update, receipt time is the best activity timestamp exposed
		// by Google Messages; historical snapshots use the message time instead.
		for index := range message.Reactions {
			message.Reactions[index].CreatedAt = time.Now()
		}
		previous := p.reactionsForMessage(message.ProtocolMsgID)
		if err := p.storeMessages([]models.Message{message}); err != nil {
			p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: "Google Messages message could not be stored", Progress: -1})
			return
		}
		p.emitReactionChanges(message, previous)
		p.emit(core.MessageEvent{InstanceID: p.instance, Message: message})
		for _, receipt := range message.Receipts {
			p.emit(core.ReceiptEvent{
				InstanceID:     p.instance,
				ConversationID: message.ProtocolConvID,
				MessageID:      message.ProtocolMsgID,
				ReceiptType:    core.ReceiptType(receipt.ReceiptType),
				UserID:         receipt.UserID,
				Timestamp:      receipt.Timestamp.Unix(),
			})
		}
	case *gmproto.Conversation:
		if event.GetConversationID() == "" {
			return
		}
		if err := p.storeConversation(event); err != nil {
			p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: "Google Messages conversation could not be stored", Progress: -1})
			return
		}
		p.emit(core.ContactStatusEvent{InstanceID: p.instance, UserID: "refresh", Status: "new_conversations_discovered"})
	case *events.PairSuccessful, *events.AuthTokenRefreshed:
		p.mu.Lock()
		if source != nil && source != p.client {
			p.mu.Unlock()
			return
		}
		if _, paired := event.(*events.PairSuccessful); paired {
			p.emoji = ""
		}
		err := p.saveAuthLocked()
		p.traceSessionLocked("credentials_updated", "")
		p.mu.Unlock()
		if err != nil {
			log.Printf("[%s] Failed to save session for %s: %v", providerID, p.instance, err)
			p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: "Google Messages session could not be saved", Progress: -1})
		}
	case *events.GaiaLoggedOut:
		p.invalidateSessionFrom(source, "Google Messages session was revoked. Please re-pair your account.")
	case *events.ListenRecovered:
		p.mu.Lock()
		if source == nil || source == p.client {
			// This event confirms that a new polling request actually opened,
			// unlike Connect's return (which only starts the polling goroutine).
			p.pollingAuthRetries = 0
			p.traceSessionLocked("polling_opened", "")
		}
		p.mu.Unlock()
	case *events.ListenFatalError:
		p.mu.RLock()
		current := source == nil || source == p.client
		p.mu.RUnlock()
		if !current {
			return
		}
		// A fatal listener error is not necessarily a revoked session. Preserve
		// credentials on unclassified failures so a reconnect can recover.
		log.Printf("[%s] Listener failed for %s: %v", providerID, p.instance, event.Error)
		p.mu.Lock()
		if source == nil || source == p.client {
			p.traceSessionLocked("listener_failed", sessionErrorSummary(event.Error))
		}
		p.mu.Unlock()
		if isPollingUnauthorized(event.Error) && p.recoverPollingUnauthorized(source) {
			return
		}
		if p.RequiresReauthentication(event.Error) {
			p.invalidateCredentialsFrom(source, fmt.Sprintf("Google Messages authentication failed. Please sign in again: %v", event.Error), pairingWasRevoked(event.Error))
		} else {
			p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusError, Message: fmt.Sprintf("Google Messages connection failed. Please try again: %v", event.Error), Progress: -1})
		}
	}
}

func (p *Provider) invalidateSessionFrom(source *libgm.Client, message string) {
	p.invalidateCredentialsFrom(source, message, true)
}

func (p *Provider) invalidateCredentialsFrom(source *libgm.Client, message string, clearPairing bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A late callback from an old polling client must not erase a newly
	// paired session or recreate its deleted session file.
	if source != nil && source != p.client {
		return
	}
	oldClient := p.client
	if clearPairing {
		p.traceSessionLocked("invalidating_credentials", "phone_pairing")
	} else {
		p.traceSessionLocked("invalidating_credentials", "google_login")
	}
	// Match upstream: expired Google cookies do not revoke the phone's
	// cryptographic pairing, and revoked pairing does not invalidate cookies.
	// Clone first so retired libgm requests cannot undo this invalidation.
	auth := libgm.NewAuthData()
	data, err := json.Marshal(p.auth)
	if err == nil {
		err = json.Unmarshal(data, auth)
	}
	if err != nil {
		log.Printf("[%s] Failed to retain session for %s: %v", providerID, p.instance, err)
	}
	if clearPairing {
		auth.ClearPairing()
	} else {
		auth.SetCookies(nil)
	}
	p.auth = auth
	p.authFailure = message
	log.Printf("[%s] Invalidating credentials for %s (pairing_revoked=%t): %s", providerID, p.instance, clearPairing, message)
	if err := p.saveAuthLocked(); err != nil {
		log.Printf("[%s] Failed to save invalidated session for %s: %v", providerID, p.instance, err)
	}
	p.traceSessionLocked("credentials_invalidated", "")
	p.newClientLocked()
	// This can be called from libgm's polling callback. Stop the retired
	// transport outside that callback so it cannot keep delivering events.
	if oldClient != nil {
		go oldClient.Disconnect()
	}
	p.emit(core.SyncStatusEvent{InstanceID: p.instance, Status: core.SyncStatusNeedsReauth, Message: message, Progress: -1})
}

func (p *Provider) reactionsForMessage(protocolMessageID string) map[string]models.Reaction {
	if db.DB == nil {
		return nil
	}
	var message models.Message
	if err := db.ForProvider(db.DB, p.instance).Messages().Where("protocol_msg_id = ?", protocolMessageID).First(&message).Error; err != nil {
		return nil
	}
	var reactions []models.Reaction
	if err := db.DB.Where("message_id = ?", message.ID).Find(&reactions).Error; err != nil {
		return nil
	}
	result := make(map[string]models.Reaction, len(reactions))
	for _, reaction := range reactions {
		result[reaction.UserID+"\x00"+reaction.Emoji] = reaction
	}
	return result
}

func (p *Provider) emitReactionChanges(message models.Message, previous map[string]models.Reaction) {
	current := make(map[string]models.Reaction, len(message.Reactions))
	for _, reaction := range message.Reactions {
		key := reaction.UserID + "\x00" + reaction.Emoji
		current[key] = reaction
		if _, exists := previous[key]; !exists {
			// The remote snapshot has no reaction time. A newly observed change is
			// activity now, even when it targets a much older message.
			p.emit(core.ReactionEvent{InstanceID: p.instance, ConversationID: message.ProtocolConvID, MessageID: message.ProtocolMsgID, UserID: reaction.UserID, Emoji: reaction.Emoji, Added: true, Timestamp: time.Now().Unix()})
		}
	}
	for key, reaction := range previous {
		if _, exists := current[key]; !exists {
			p.emit(core.ReactionEvent{InstanceID: p.instance, ConversationID: message.ProtocolConvID, MessageID: message.ProtocolMsgID, UserID: reaction.UserID, Emoji: reaction.Emoji, Added: false, Timestamp: time.Now().Unix()})
		}
	}
}

func (p *Provider) emit(event core.ProviderEvent) {
	select {
	case p.eventChan <- event:
	default:
		// The next synchronization reconciles an event lost to backpressure.
	}
}

func (p *Provider) authPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "Loom", p.instance, "googlemessages-session.json")
}

func (p *Provider) loadAuthLocked() error {
	path := p.authPath()
	if path == "" {
		return fmt.Errorf("%s: find configuration directory", providerID)
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: read session: %w", providerID, err)
	}
	if err := json.Unmarshal(data, p.auth); err != nil {
		return fmt.Errorf("%s: decode session: %w", providerID, err)
	}
	p.authSnapshot = append([]byte(nil), data...)
	return nil
}

func (p *Provider) saveAuthLocked() error {
	path := p.authPath()
	if path == "" {
		return fmt.Errorf("%s: find configuration directory", providerID)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(p.auth)
	if err != nil {
		return err
	}
	p.authSnapshot = append([]byte(nil), data...)
	// Replace atomically: a crash or failed write must not truncate the last
	// usable session. CreateTemp keeps credentials private (0600).
	file, err := os.CreateTemp(filepath.Dir(path), ".googlemessages-session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// unsupportedProvider keeps the provider contract explicit while a remote
// operation has no Google Messages protocol implementation yet.
type unsupportedProvider struct{}

func unsupported(op string) error                       { return fmt.Errorf("%s: %s not supported", providerID, op) }
func (unsupportedProvider) SyncHistory(time.Time) error { return unsupported("SyncHistory") }
func (unsupportedProvider) GetContacts() ([]models.LinkedAccount, error) {
	return nil, unsupported("GetContacts")
}
func (unsupportedProvider) GetConversationHistory(string, int, *time.Time, *time.Time) ([]models.Message, error) {
	return nil, unsupported("GetConversationHistory")
}
func (unsupportedProvider) SendMessage(string, string, *core.Attachment, *string) (*models.Message, error) {
	return nil, unsupported("SendMessage")
}
func (unsupportedProvider) SendReply(string, string, string) (*models.Message, error) {
	return nil, unsupported("SendReply")
}
func (unsupportedProvider) SendThreadReply(string, string, string, string) (*models.Message, error) {
	return nil, unsupported("SendThreadReply")
}
func (unsupportedProvider) SendFile(string, *core.Attachment, *string) (*models.Message, error) {
	return nil, unsupported("SendFile")
}
func (unsupportedProvider) EditMessage(string, string, string) (*models.Message, error) {
	return nil, unsupported("EditMessage")
}
func (unsupportedProvider) DeleteMessage(string, string) error { return unsupported("DeleteMessage") }
func (unsupportedProvider) GetThreads(string) ([]models.Message, error) {
	return nil, unsupported("GetThreads")
}
func (unsupportedProvider) AddReaction(string, string, string) error {
	return unsupported("AddReaction")
}
func (unsupportedProvider) RemoveReaction(string, string, string) error {
	return unsupported("RemoveReaction")
}
func (unsupportedProvider) SendTypingIndicator(string, bool) error {
	return unsupported("SendTypingIndicator")
}
func (unsupportedProvider) CreateGroup(string, []string) (*models.Conversation, error) {
	return nil, unsupported("CreateGroup")
}
func (unsupportedProvider) UpdateGroupName(string, string) error {
	return unsupported("UpdateGroupName")
}
func (unsupportedProvider) AddGroupParticipants(string, []string) error {
	return unsupported("AddGroupParticipants")
}
func (unsupportedProvider) RemoveGroupParticipants(string, []string) error {
	return unsupported("RemoveGroupParticipants")
}
func (unsupportedProvider) LeaveGroup(string) error { return unsupported("LeaveGroup") }
func (unsupportedProvider) PromoteGroupAdmins(string, []string) error {
	return unsupported("PromoteGroupAdmins")
}
func (unsupportedProvider) DemoteGroupAdmins(string, []string) error {
	return unsupported("DemoteGroupAdmins")
}
func (unsupportedProvider) GetGroupParticipants(string) ([]models.GroupParticipant, error) {
	return nil, unsupported("GetGroupParticipants")
}
func (unsupportedProvider) CreateGroupInviteLink(string) (string, error) {
	return "", unsupported("CreateGroupInviteLink")
}
func (unsupportedProvider) RevokeGroupInviteLink(string) error {
	return unsupported("RevokeGroupInviteLink")
}
func (unsupportedProvider) JoinGroupByInviteLink(string) (*models.Conversation, error) {
	return nil, unsupported("JoinGroupByInviteLink")
}
func (unsupportedProvider) JoinGroupByInviteMessage(string) (*models.Conversation, error) {
	return nil, unsupported("JoinGroupByInviteMessage")
}
func (unsupportedProvider) MarkMessageAsRead(string, string) error {
	return unsupported("MarkMessageAsRead")
}
func (unsupportedProvider) MarkConversationAsRead(string) error {
	return unsupported("MarkConversationAsRead")
}
func (unsupportedProvider) MarkMessageAsPlayed(string, string) error {
	return unsupported("MarkMessageAsPlayed")
}
func (unsupportedProvider) PinConversation(string) error    { return unsupported("PinConversation") }
func (unsupportedProvider) UnpinConversation(string) error  { return unsupported("UnpinConversation") }
func (unsupportedProvider) MuteConversation(string) error   { return unsupported("MuteConversation") }
func (unsupportedProvider) UnmuteConversation(string) error { return unsupported("UnmuteConversation") }
func (unsupportedProvider) GetConversationState(string) (*models.Conversation, error) {
	return nil, unsupported("GetConversationState")
}
func (unsupportedProvider) SendRetryReceipt(string, string) error {
	return unsupported("SendRetryReceipt")
}
func (unsupportedProvider) SendStatusMessage(string, *core.Attachment) (*models.Message, error) {
	return nil, unsupported("SendStatusMessage")
}
func (unsupportedProvider) GetContactName(string) (string, error) {
	return "", unsupported("GetContactName")
}
func (unsupportedProvider) GetCustomEmojis() (map[string]string, error) {
	return nil, unsupported("GetCustomEmojis")
}
func (unsupportedProvider) GetAuthQRCode() (string, error) { return "", unsupported("GetAuthQRCode") }
func (unsupportedProvider) RefreshContact(string) error    { return unsupported("RefreshContact") }
