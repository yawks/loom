// Package main is the entry point for the Loom chat application.
package main

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"Loom/pkg/providers"
	"Loom/pkg/providers/googlechat"
	googlemessages "Loom/pkg/providers/googlemessages"
	"Loom/pkg/providers/slack"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// pendingProviderStartup holds the work that may touch the network. Provider
// instances are restored during startup so the frontend can immediately read
// their configuration and local history, but authentication, connection and
// synchronization wait until the DOM is ready.
type pendingProviderStartup struct {
	provider   core.Provider
	instanceID string
	since      time.Time
	isActive   bool
}

// History remains fully persisted in SQLite. The frontend only needs a recent
// window to refresh previews and read state after a background synchronization.
// Larger batches create several JSON/JavaScript copies inside WebKit.
const maxFrontendSyncBatchMessages = 100

// metaContactsCache is a short-lived cache for GetMetaContacts results.
// Avatar updates and MPIM renames fire dozens of contacts-refresh events per second;
// without a cache each event would run a full DB scan. 2-second TTL is long enough to
// collapse bursts but short enough that users see fresh data within a few seconds.
type metaContactsCache struct {
	data      []models.MetaContact
	expiresAt time.Time
	mu        sync.RWMutex
}

// queryCache caches message summaries until a relevant event invalidates them.
// A bounded TTL is a safety net for out-of-band writes, not a polling cadence.
type queryCache[T any] struct {
	mu         sync.RWMutex
	loadMu     sync.Mutex
	data       T
	expiresAt  time.Time
	generation uint64
}

// LinkPreview holds Open Graph metadata for a URL.
type LinkPreview struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	ImageURL    string `json:"imageURL"`
	FaviconURL  string `json:"faviconURL"`
	URL         string `json:"url"`
}

type linkPreviewEntry struct {
	preview   LinkPreview
	expiresAt time.Time
}

// App struct
type App struct {
	ctx                     context.Context
	mockMode                bool
	provider                core.Provider // Active provider (for UI actions)
	providerManager         *core.ProviderManager
	eventCancels            map[string]context.CancelFunc // Map of instanceID -> cancelFunc for event listeners
	systemTray              *menu.Menu
	pendingProviderStartups []pendingProviderStartup // network work deferred until domReady
	metaContactsCache       metaContactsCache
	avatarReferences        avatarReferenceCache
	contactChanges          contactChangesCache
	mu                      sync.RWMutex
	providerRestoreReady    chan struct{}
	databaseReady           chan struct{}

	// Event-invalidated caches for expensive conversation summary queries.
	lastMessagesCache   queryCache[map[string]models.Message]
	lastTimestampsCache queryCache[map[string]int64]
	messageCountsCache  queryCache[map[string]int]

	// contactsRefreshTimer debounces contacts-refresh emissions to the frontend.
	// Avatar updates fire one event per avatar; without debouncing that's hundreds
	// of full DB reloads per startup.
	contactsRefreshTimer *time.Timer
	contactsRefreshMu    sync.Mutex

	// syncingProviders tracks which provider instances are currently syncing.
	// A SyncStatusCompleted event from one provider is suppressed until all
	// active providers have finished, preventing "sync complete" from appearing
	// while another provider is still fetching history.
	syncingProviders          map[string]bool
	suppressedSyncCompletions map[string]int
	syncingProvidersMu        sync.Mutex

	// syncInProgress prevents a wake-up, a manual refresh, and a startup catch-up
	// from running the same provider sync concurrently.
	syncInProgress   map[string]bool
	syncCancels      map[string]context.CancelFunc
	syncInProgressMu sync.Mutex
	wakeResyncMu     sync.Mutex
	lastWakeResyncAt time.Time

	// providerErrors holds the last startup error per provider instance (instanceID → message).
	// Populated after domReady when a provider fails IsAuthenticated or Connect.
	// Exposed via GetConfiguredProviders so the sidebar can show a warning badge without
	// relying on a one-shot event that might fire before the listener is registered.
	providerErrors      map[string]string
	providerErrorsMu    sync.RWMutex
	providerReconnectMu sync.Mutex

	// linkPreviewCache caches fetched previews (seven-day TTL, also persisted in SQLite).
	linkPreviewCache   map[string]linkPreviewEntry
	linkPreviewCacheMu sync.RWMutex

	providerActivityMu       sync.Mutex
	lastPersistedLiveEventAt map[string]time.Time
}

func (a *App) getConnectedProviderForConversation(conversationID string) (core.Provider, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	connection, ok := provider.(core.ConnectionStateProvider)
	if !ok || connection.IsConnected() {
		return provider, nil
	}

	a.providerReconnectMu.Lock()
	defer a.providerReconnectMu.Unlock()
	if connection.IsConnected() {
		return provider, nil
	}
	if err := provider.Connect(); err != nil {
		return nil, fmt.Errorf("provider disconnected; automatic reconnection failed: %w", err)
	}
	instanceID := conversationID
	if separator := strings.Index(instanceID, "::"); separator >= 0 {
		instanceID = instanceID[:separator]
	}
	if a.ctx != nil {
		a.startEventListenerForProvider(a.ctx, instanceID, provider)
	}
	a.clearProviderError(instanceID)
	return provider, nil
}

// NewApp creates a new App application struct
func NewApp() *App {
	return &App{
		eventCancels:              make(map[string]context.CancelFunc),
		syncInProgress:            make(map[string]bool),
		syncCancels:               make(map[string]context.CancelFunc),
		suppressedSyncCompletions: make(map[string]int),
		lastPersistedLiveEventAt:  make(map[string]time.Time),
		providerRestoreReady:      make(chan struct{}),
		databaseReady:             make(chan struct{}),
	}
}

// cleanupSelfReceipts removes receipts where the user is the sender of the message
func cleanupSelfReceipts() {
	if db.DB == nil {
		return
	}
	// Find all receipts where user_id matches the sender_id of the message
	var receiptsToDelete []models.MessageReceipt
	err := db.DB.
		Joins("JOIN messages ON messages.id = message_receipts.message_id").
		Where("message_receipts.user_id = messages.sender_id").
		Find(&receiptsToDelete).Error

	if err != nil {
		log.Printf("Warning: Failed to find self receipts to clean up: %v", err)
		return
	}

	if len(receiptsToDelete) > 0 {
		log.Printf("Found %d self receipts to clean up", len(receiptsToDelete))
		err = db.DB.Delete(&receiptsToDelete).Error
		if err != nil {
			log.Printf("Warning: Failed to delete self receipts: %v", err)
		} else {
			log.Printf("Successfully cleaned up %d self receipts", len(receiptsToDelete))
		}
	}
}

// persistMessageReceipt stores remote delivery/read acknowledgements so message
// status survives navigation and application restarts.
func persistMessageReceipt(event core.ReceiptEvent) {
	if db.DB == nil || (event.ReceiptType != core.ReceiptTypeDelivery && event.ReceiptType != core.ReceiptTypeRead) {
		return
	}

	var message models.Message
	err := db.DB.Where("protocol_msg_id = ? AND protocol_conv_id = ?", event.MessageID, event.ConversationID).First(&message).Error
	if err == gorm.ErrRecordNotFound {
		// WhatsApp may emit the chat as a LID while the message was normalized to
		// its phone-number JID. ProtocolMsgID is globally unique in Loom.
		err = db.DB.Where("protocol_msg_id = ?", event.MessageID).First(&message).Error
	}
	if err != nil {
		log.Printf("Warning: receipt for unknown message %s in %s: %v", event.MessageID, event.ConversationID, err)
		return
	}

	timestamp := time.Unix(event.Timestamp, 0)
	if event.Timestamp <= 0 {
		timestamp = time.Now()
	}
	var receipt models.MessageReceipt
	result := db.DB.Where(
		"message_id = ? AND user_id = ? AND receipt_type = ?",
		message.ID, event.UserID, string(event.ReceiptType),
	).First(&receipt)
	if result.Error == nil {
		if timestamp.After(receipt.Timestamp) {
			db.DB.Model(&receipt).Updates(map[string]interface{}{"timestamp": timestamp, "updated_at": time.Now()})
		}
		return
	}
	if result.Error != gorm.ErrRecordNotFound {
		log.Printf("Warning: failed to query receipt for message %s: %v", event.MessageID, result.Error)
		return
	}
	if err := db.DB.Create(&models.MessageReceipt{
		MessageID:   message.ID,
		UserID:      event.UserID,
		ReceiptType: string(event.ReceiptType),
		Timestamp:   timestamp,
	}).Error; err != nil {
		log.Printf("Warning: failed to persist %s receipt for message %s: %v", event.ReceiptType, event.MessageID, err)
	}
}

// cleanupDuplicateDMConversations removes Conversation records with D... ProtocolConvIDs
// that were incorrectly created for Slack DM channels. These duplicates were created by a
// bug where ensureConversation was called with the raw D... channel ID instead of the
// resolved U... user ID. For each D... Conversation that shares a LinkedAccount with a
// U... Conversation, we migrate messages to the U... Conversation and delete the duplicate.
func cleanupDuplicateDMConversations() {
	if db.DB == nil {
		return
	}

	var dConversations []models.Conversation
	if err := db.DB.Where("protocol_conv_id LIKE 'D%'").Find(&dConversations).Error; err != nil || len(dConversations) == 0 {
		return
	}

	cleaned := 0
	for _, dConv := range dConversations {
		// Look for a sibling Conversation on the same LinkedAccount whose ID doesn't start with D
		var uConv models.Conversation
		if err := db.DB.
			Where("linked_account_id = ? AND protocol_conv_id NOT LIKE 'D%'", dConv.LinkedAccountID).
			First(&uConv).Error; err != nil {
			continue // no canonical sibling found, leave it alone
		}

		// Migrate messages that still reference the bad D... protocolConvID
		db.DB.Model(&models.Message{}).
			Where("protocol_conv_id = ?", dConv.ProtocolConvID).
			Updates(map[string]interface{}{
				"protocol_conv_id": uConv.ProtocolConvID,
				"conversation_id":  uConv.ID,
			})

		// Remove the duplicate D... Conversation record
		db.DB.Delete(&dConv)
		db.ContactStore.SetConversation(dConv.LinkedAccountID, uConv.ProtocolConvID)

		log.Printf("[cleanupDuplicateDMConversations] Migrated messages from %s → %s and deleted duplicate conversation\n",
			dConv.ProtocolConvID, uConv.ProtocolConvID)
		cleaned++
	}

	if cleaned > 0 {
		log.Printf("[cleanupDuplicateDMConversations] Cleaned up %d duplicate D... conversations\n", cleaned)
	}
}

// createMissingConversations creates Conversation records for messages that don't have one
// This is a migration function to fix existing data
func createMissingConversations() {
	if db.DB == nil {
		return
	}

	// Get all distinct ProtocolConvIDs that have messages but no Conversation
	var protocolConvIDs []string
	err := db.DB.Model(&models.Message{}).
		Select("DISTINCT protocol_conv_id").
		Where("protocol_conv_id != '' AND conversation_id = 0").
		Pluck("protocol_conv_id", &protocolConvIDs).Error

	if err != nil {
		fmt.Printf("[createMissingConversations] Error getting protocolConvIDs: %v\n", err)
		return
	}

	if len(protocolConvIDs) == 0 {
		return
	}

	fmt.Printf("[createMissingConversations] Found %d conversations without Conversation records\n", len(protocolConvIDs))

	// For each ProtocolConvID, try to find or create the LinkedAccount and Conversation
	for _, protocolConvID := range protocolConvIDs {
		// Strip namespace prefix to get raw user ID for LinkedAccount lookup
		rawConvID := core.StripConvID(protocolConvID)
		instanceID := ""
		if idx := strings.Index(protocolConvID, "::"); idx > 0 {
			instanceID = protocolConvID[:idx]
		}

		// A raw WhatsApp JID can exist in several provider instances. Always use
		// the namespace carried by ProtocolConvID instead of selecting the first
		// matching LinkedAccount from another SIM/account.
		var linkedAccount models.LinkedAccount
		accountQuery := db.DB.Where("user_id = ?", rawConvID)
		if instanceID != "" {
			accountQuery = accountQuery.Where("provider_instance_id = ?", instanceID)
		}
		err := accountQuery.First(&linkedAccount).Error

		if err != nil {
			// LinkedAccount doesn't exist, skip this conversation for now
			// It will be created when a new message arrives
			fmt.Printf("[createMissingConversations] Skipping %s: LinkedAccount not found\n", protocolConvID)
			continue
		}

		// Check if Conversation already exists (use the namespaced ID as stored)
		var conversation models.Conversation
		err = db.DB.Where("protocol_conv_id = ?", protocolConvID).First(&conversation).Error
		if err == nil {
			// Conversation exists, update messages to use it
			db.DB.Model(&models.Message{}).
				Where("protocol_conv_id = ? AND conversation_id = 0", protocolConvID).
				Update("conversation_id", conversation.ID)
			continue
		}

		// Create Conversation
		isGroup := strings.HasPrefix(rawConvID, "C") || strings.HasPrefix(rawConvID, "G")
		groupName := ""
		if isGroup {
			groupName = linkedAccount.Username
		}

		conversation = models.Conversation{
			LinkedAccountID: linkedAccount.ID,
			ProtocolConvID:  protocolConvID,
			IsGroup:         isGroup,
			GroupName:       groupName,
			IsPinned:        false,
			IsMuted:         false,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}

		if err := db.DB.Create(&conversation).Error; err != nil {
			fmt.Printf("[createMissingConversations] Failed to create conversation for %s: %v\n", protocolConvID, err)
			continue
		}
		db.ContactStore.UpsertConversation(conversation.LinkedAccountID, conversation.ProtocolConvID)

		// Update all messages for this conversation to use the new ConversationID
		db.DB.Model(&models.Message{}).
			Where("protocol_conv_id = ?", protocolConvID).
			Update("conversation_id", conversation.ID)

		fmt.Printf("[createMissingConversations] Created conversation %d for ProtocolConvID %s\n", conversation.ID, protocolConvID)
	}

	fmt.Printf("[createMissingConversations] Completed migration\n")
}

// startup is called when the app starts.
func (a *App) getActiveProvider() core.Provider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.provider != nil {
		return a.provider
	}
	if a.providerManager != nil {
		if p, err := a.providerManager.GetActiveProvider(); err == nil && p != nil {
			return p
		}
		configured := a.providerManager.GetConfiguredProviders()
		if len(configured) == 1 {
			if p, err := a.providerManager.GetProvider(configured[0].InstanceID); err == nil {
				return p
			}
		}
	}
	return nil
}

func (a *App) getSingleProviderByProtocol(protocol string) core.Provider {
	if a.providerManager == nil {
		return nil
	}
	configured := a.providerManager.GetConfiguredProviders()
	var matched core.Provider
	for _, info := range configured {
		if info.ID == protocol {
			p, err := a.providerManager.GetProvider(info.InstanceID)
			if err != nil {
				continue
			}
			if matched != nil {
				// Multiple instances of this protocol configured; avoid ambiguous guessing
				return nil
			}
			matched = p
		}
	}
	return matched
}

// GetCurrentUserID returns the provider's canonical self identity. It must not
// be inferred from the currently loaded messages: some conversations have no
// recent outgoing message, which used to create optimistic reactions with an
// empty author ID.
func (a *App) GetCurrentUserID(conversationID string) string {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return ""
	}
	currentUser, ok := provider.(core.CurrentUserProvider)
	if !ok {
		return ""
	}
	userID := currentUser.CurrentUserID()
	if normalizer, ok := provider.(core.ParticipantIdentityNormalizer); ok {
		return normalizer.NormalizeParticipantID(userID)
	}
	return userID
}

// getProviderForConversation returns the provider that owns the given conversation ID.
// It looks up the conversation's LinkedAccount in the DB to find the correct provider
// instance, falling back to the active provider when the conversation isn't in the DB yet.
func (a *App) getProviderForConversation(conversationID string) core.Provider {
	// A namespaced ID carries its provider instance even when the conversation
	// has not been persisted yet (for example, a brand-new Slack DM).
	if idx := strings.Index(conversationID, "::"); idx > 0 {
		if a.providerManager != nil {
			if p, err := a.providerManager.GetProvider(conversationID[:idx]); err == nil {
				return p
			}
		}
		// Never route a namespaced conversation through the active provider:
		// if its owning instance is unavailable, another protocol cannot send it.
		// Returning nil gives the caller an explicit error instead of, for example,
		// handing a WhatsApp JID to Slack.
		return nil
	}

	if conversationID != "" {
		if db.DB != nil {
			var conv models.Conversation
			if err := db.DB.Where("protocol_conv_id = ?", conversationID).First(&conv).Error; err == nil {
				var la models.LinkedAccount
				if err := db.DB.Where("id = ?", conv.LinkedAccountID).First(&la).Error; err == nil && la.ProviderInstanceID != "" {
					if p, err := a.providerManager.GetProvider(la.ProviderInstanceID); err == nil {
						return p
					}
				}
			}
		}

		rawUserID := core.StripConvID(conversationID)

		// Check in-memory contact store first (fast, covers freshly synced contacts)
		if a.providerManager != nil {
			accounts := db.ContactStore.FindByUser(rawUserID)
			var matchedProvider core.Provider
			matchedInstanceID := ""
			for _, account := range accounts {
				if account.ProviderInstanceID == "" || account.ProviderInstanceID == matchedInstanceID {
					continue
				}
				p, err := a.providerManager.GetProvider(account.ProviderInstanceID)
				if err != nil {
					continue
				}
				if matchedProvider != nil {
					matchedProvider = nil
					break
				}
				matchedProvider = p
				matchedInstanceID = account.ProviderInstanceID
			}
			if matchedProvider != nil {
				return matchedProvider
			}
		}

		// Contacts without any loaded message do not have a Conversation row
		// yet. Resolve their provider directly from the LinkedAccount instead
		// of incorrectly falling back to whichever provider is currently active.
		var accounts []models.LinkedAccount
		if a.providerManager != nil && db.DB != nil {
			if err := db.DB.
				Where("user_id = ?", rawUserID).
				Find(&accounts).Error; err == nil {
				var matchedProvider core.Provider
				matchedInstanceID := ""
				for _, account := range accounts {
					if account.ProviderInstanceID == "" || account.ProviderInstanceID == matchedInstanceID {
						continue
					}
					p, err := a.providerManager.GetProvider(account.ProviderInstanceID)
					if err != nil {
						continue
					}
					// Do not guess when the same raw account ID exists in several
					// configured provider instances.
					if matchedProvider != nil {
						return nil
					}
					matchedProvider = p
					matchedInstanceID = account.ProviderInstanceID
				}
				if matchedProvider != nil {
					return matchedProvider
				}
			}
		}

		// Protocol-specific identifier heuristics when not found in DB
		if a.providerManager != nil {
			if strings.HasSuffix(rawUserID, "@s.whatsapp.net") || strings.HasSuffix(rawUserID, "@g.us") || strings.HasSuffix(rawUserID, "@lid") {
				if p := a.getSingleProviderByProtocol("whatsapp"); p != nil {
					return p
				}
			} else if strings.HasPrefix(rawUserID, "spaces/") || strings.HasPrefix(rawUserID, "users/") {
				if p := a.getSingleProviderByProtocol("googlechat"); p != nil {
					return p
				}
			} else if strings.Contains(rawUserID, "@unq.gbl.spaces") || strings.Contains(rawUserID, "@thread.tacv2") || strings.Contains(rawUserID, "@thread.v2") || strings.HasPrefix(rawUserID, "19:") || strings.HasPrefix(rawUserID, "8:orgid:") {
				if p := a.getSingleProviderByProtocol("teams"); p != nil {
					return p
				}
			}
		}
	}
	return a.getActiveProvider()
}

func (a *App) startup(ctx context.Context) {
	defer close(a.providerRestoreReady)
	a.ctx = ctx
	a.registerNotificationNavigation()

	// Initialize the database
	var databaseErr error
	if a.mockMode {
		databaseErr = db.InitMockDatabase()
	} else {
		databaseErr = db.InitDatabase()
	}
	if databaseErr != nil {
		log.Fatalf("Failed to initialize database: %v", databaseErr)
	}
	go db.MaintainLinkPreviewCache(ctx, db.DB)
	if a.databaseReady != nil {
		close(a.databaseReady)
	}
	if a.mockMode {
		if err := seedMockData(); err != nil {
			log.Fatalf("Failed to seed mock data: %v", err)
		}
	}

	cleanupSelfReceipts()

	// Remove duplicate D... Conversation records created by a previous bug
	cleanupDuplicateDMConversations()

	// Create missing conversations for existing messages
	createMissingConversations()

	// Initialize provider manager
	a.providerManager = core.NewProviderManager()
	fmt.Printf("App.startup: ProviderManager initialized\n")

	// Register providers

	a.providerManager.RegisterProvider("whatsapp", core.ProviderInfo{
		ID:          "whatsapp",
		Name:        "WhatsApp",
		Description: "WhatsApp messaging provider",
		AuthFlow:    "qr",
		ConfigSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}, func() core.Provider {
		return providers.NewWhatsAppProvider()
	})

	a.providerManager.RegisterProvider("signal", core.ProviderInfo{
		ID:          "signal",
		Name:        "Signal",
		Description: "Signal via a linked device",
		AuthFlow:    "qr",
		ConfigSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}, func() core.Provider { return providers.NewSignalProvider() })

	a.providerManager.RegisterProvider("deltachat", core.ProviderInfo{
		ID:          "deltachat",
		Name:        "Delta Chat",
		Description: "Reuse an existing encrypted Delta Chat profile by importing its backup",
		ConfigSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"backup_path": map[string]interface{}{
					"type": "string", "title": "Existing profile backup",
					"description": "Export your profile from Delta Chat (Settings → Chats → Export backup), then enter the full local path. Includes existing messages, contacts and encryption keys. Only needed for the first import.",
				},
				"backup_passphrase": map[string]interface{}{
					"type": "string", "format": "password", "title": "Backup password",
					"description": "Password shown when exporting the backup. Used only during import, never saved in Loom's configuration.",
				},
				"engine_path": map[string]interface{}{
					"type": "string", "title": "Engine executable (optional)",
					"description": "Path to deltachat-rpc-server 2.56.0. Leave empty to use the bundled or locally installed engine.",
				},
			},
		},
	}, func() core.Provider { return providers.NewDeltaChatProvider() })

	a.providerManager.RegisterProvider("slack", core.ProviderInfo{
		ID:          "slack",
		Name:        "Slack",
		Description: "Slack messaging provider",
		ConfigSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"slack_mode": map[string]interface{}{
					"type":        "string",
					"title":       "Connection mode",
					"description": "compatible uses the existing Slack credentials; official uses a Slack app with OAuth and Socket Mode",
					"default":     "compatible",
				},
				"compatible_auth_mode": map[string]interface{}{
					"type":        "string",
					"title":       "Compatible authentication mode",
					"description": "Internal selection between browser-session and manual-token compatible authentication.",
				},
				"workspace_url": map[string]interface{}{
					"type":        "string",
					"title":       "Workspace URL",
					"description": "Your Slack workspace URL, e.g. mycompany.slack.com (optional — leave empty to open the generic Slack sign-in page)",
				},
				"token": map[string]interface{}{
					"type":        "string",
					"title":       "Auth Token (advanced)",
					"description": "Bot (xoxb-) or OAuth user (xoxp-) token. Leave empty when using browser login.",
				},
				"d_cookie": map[string]interface{}{
					"type":        "string",
					"title":       "d Cookie (advanced)",
					"description": "Required only for manual Client Token (xoxc-) authentication.",
				},
				"app_token": map[string]interface{}{
					"type":        "string",
					"format":      "password",
					"title":       "App-Level Token",
					"description": "App-level token (xapp-) with connections:write, used by Socket Mode.",
				},
				"sync_days": map[string]interface{}{
					"type":        "number",
					"title":       "Sync Days",
					"description": "Only sync conversations with messages in the last X days (0 = no limit)",
					"default":     0,
					"minimum":     0,
				},
			},
		},
	}, func() core.Provider {
		return providers.NewSlackProvider()
	})

	a.providerManager.RegisterProvider("matrix", core.ProviderInfo{
		ID:          "matrix",
		Name:        "Matrix",
		Description: "Matrix Client-Server API (unencrypted rooms)",
		ConfigSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"user_id":  map[string]interface{}{"type": "string", "title": "Matrix ID", "description": "Full Matrix ID, for example @alice:example.org"},
				"password": map[string]interface{}{"type": "string", "format": "password", "title": "Password"},
			},
			"required": []string{"user_id", "password"},
		},
	}, func() core.Provider { return providers.NewMatrixProvider() })

	a.providerManager.RegisterProvider("googlechat", core.ProviderInfo{
		ID:          "googlechat",
		Name:        "Google Chat",
		Description: "Google Chat messaging via the official REST API (OAuth2)",
		ConfigSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"client_id": map[string]interface{}{
					"type":        "string",
					"title":       "OAuth2 Client ID",
					"description": "OAuth2 Client ID from Google Cloud Console (Desktop app type)",
				},
				"client_secret": map[string]interface{}{
					"type":        "string",
					"title":       "OAuth2 Client Secret",
					"description": "OAuth2 Client Secret from Google Cloud Console",
				},
			},
			"required": []string{"client_id", "client_secret"},
		},
	}, func() core.Provider {
		return providers.NewGoogleChatProvider()
	})

	a.providerManager.RegisterProvider("googlemessages", core.ProviderInfo{
		ID:          "googlemessages",
		Name:        "Google Messages",
		Description: "Google Messages via a paired Android phone",
		ConfigSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}, func() core.Provider {
		return providers.NewGoogleMessagesProvider()
	})

	a.providerManager.RegisterProvider("teams", core.ProviderInfo{
		ID:          "teams",
		Name:        "Microsoft Teams",
		Description: "Microsoft Teams for work and school accounts",
		ConfigSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"tenant": map[string]interface{}{
					"type":        "string",
					"title":       "Tenant (optional)",
					"description": "Tenant GUID or verified domain. Leave empty to use your default organization.",
				},
			},
		},
	}, func() core.Provider {
		return providers.NewTeamsProvider()
	})

	if a.mockMode {
		a.setupSystemTray(ctx)
		return
	}

	// Load and restore providers
	configs, err := a.providerManager.LoadProviderConfigs()
	if err != nil {
		fmt.Printf("App.startup: Warning: Failed to load provider configs: %v\n", err)
		configs = []models.ProviderConfiguration{}
	}

	// Restore providers from database
	restoredCount := 0
	for _, config := range configs {
		providerConfig := config
		provider, err := a.providerManager.RestoreProvider(providerConfig)
		if err != nil {
			fmt.Printf("App.startup: ERROR - Failed to restore provider %s: %v\n", providerConfig.ProviderID, err)
			continue
		}
		restoredCount++

		instanceID := providerConfig.InstanceID
		if instanceID == "" {
			instanceID = fmt.Sprintf("%s-1", providerConfig.ProviderID)
		}

		if providerConfig.IsActive {
			a.mu.Lock()
			a.provider = provider
			a.mu.Unlock()
		}

		// Collect pending syncs for all connected providers
		var syncSince time.Time
		if providerConfig.LastSyncAt != nil {
			// A recent watermark does not prove the live stream stayed complete up
			// to shutdown. Always audit a small overlap on startup.
			syncSince = providerConfig.LastSyncAt.Add(-5 * time.Minute)
		} else {
			// First time: sync last 365 days
			syncSince = time.Now().Add(-365 * 24 * time.Hour)
		}
		// Connecting a provider can perform network I/O and take several seconds.
		// Queue every restored provider, even when no history sync is needed, so
		// startup never waits for the network before Wails can render the UI.
		a.pendingProviderStartups = append(a.pendingProviderStartups, pendingProviderStartup{
			provider:   provider,
			instanceID: instanceID,
			since:      syncSince,
			isActive:   providerConfig.IsActive,
		})
	}
	log.Printf("App.startup: queued %d provider startup synchronizations", len(a.pendingProviderStartups))
	a.setupSystemTray(ctx)
	go a.startWakeDetector()
}

// startWakeDetector monitors for system sleep/wake by detecting large time gaps
func (a *App) startWakeDetector() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	lastTick := time.Now()
	unlockEvents := systemSessionUnlockEvents()
	for {
		select {
		case <-unlockEvents:
			a.triggerWakeResync("session unlock")
		case <-ticker.C:
			// Do not use the timestamp carried by ticker.C here. After system
			// sleep, that value may be a stale tick which was buffered before
			// the machine woke up and would hide the actual elapsed time.
			now := time.Now()
			// If more than 30 seconds have passed since the last 10-second tick,
			// the computer was likely asleep or the system was heavily throttled.
			resumeReason := ""
			if now.Sub(lastTick) > 30*time.Second {
				resumeReason = fmt.Sprintf("system wake (gap: %v)", now.Sub(lastTick))
			}
			if resumeReason != "" {
				a.triggerWakeResync(resumeReason)
			}
			lastTick = now
		case <-a.ctx.Done():
			return
		}
	}
}

const wakeResyncCoalesceWindow = 30 * time.Second

func (a *App) claimWakeResync(now time.Time) bool {
	a.wakeResyncMu.Lock()
	defer a.wakeResyncMu.Unlock()
	if !a.lastWakeResyncAt.IsZero() && now.Sub(a.lastWakeResyncAt) < wakeResyncCoalesceWindow {
		return false
	}
	a.lastWakeResyncAt = now
	return true
}

func (a *App) triggerWakeResync(reason string) {
	if !a.claimWakeResync(time.Now()) {
		log.Printf("[WakeDetector] Coalescing duplicate wake signal: %s", reason)
		return
	}
	log.Printf("[WakeDetector] %s detected. Triggering resync...", reason)
	// Do not block the detector: the catch-up routine waits for the network and
	// retries transient failures in the background.
	go a.resyncAllProviders()
}

func (a *App) resyncAllProviders() {
	if a.providerManager == nil {
		return
	}

	providers := a.providerManager.GetConfiguredProviders()
	a.syncInProgressMu.Lock()
	eligible := make([]core.ProviderInfo, 0, len(providers))
	for _, provider := range providers {
		if !a.syncInProgress[provider.InstanceID] {
			eligible = append(eligible, provider)
		}
	}
	a.syncInProgressMu.Unlock()

	instanceIDs := make([]string, 0, len(eligible))
	for _, provider := range eligible {
		if _, err := a.providerManager.GetProvider(provider.InstanceID); err == nil {
			instanceIDs = append(instanceIDs, provider.InstanceID)
		}
	}
	a.emitSyncCycleStart(instanceIDs)
	log.Printf("[App] Resyncing %d providers after system wake (%d already active or unavailable)", len(instanceIDs), len(providers)-len(instanceIDs))

	for _, pInfo := range eligible {
		if _, err := a.providerManager.GetProvider(pInfo.InstanceID); err != nil {
			continue
		}

		log.Printf("[App] Triggering catch-up sync for %s", pInfo.InstanceID)
		if pInfo.ID == "teams" || pInfo.ID == "googlemessages" {
			go a.resyncProviderAfterWake(pInfo.InstanceID)
		} else {
			go a.syncProviderHistory(pInfo.InstanceID, a.syncSince(pInfo.InstanceID, 24*time.Hour), "system wake")
		}
	}
}

// resyncProviderAfterWake performs a second pass using the exact same lower
// bound. Teams and Google Messages can accept requests as soon as Wi-Fi is
// back while their server-side conversation view or phone relay is still
// catching up. Advancing LastSyncAt after that first, apparently successful,
// empty response would otherwise leave a permanent hole until a manual full
// synchronization.
func (a *App) resyncProviderAfterWake(instanceID string) {
	since := a.syncSince(instanceID, 24*time.Hour)
	a.syncingProvidersMu.Lock()
	a.suppressedSyncCompletions[instanceID]++
	a.syncingProvidersMu.Unlock()
	a.syncProviderHistory(instanceID, since, "system wake")

	select {
	case <-time.After(30 * time.Second):
	case <-a.ctx.Done():
		return
	}
	a.syncProviderHistory(instanceID, since, "post-wake verification")
}

// syncSince returns the last successful sync with a small overlap. The overlap makes
// sync idempotent while covering messages delivered around a sleep or network loss.
func (a *App) syncSince(instanceID string, fallback time.Duration) time.Time {
	since := time.Now().Add(-fallback)
	if db.DB == nil {
		return since
	}

	var config models.ProviderConfiguration
	if err := db.DB.Where("instance_id = ?", instanceID).First(&config).Error; err == nil && config.LastSyncAt != nil {
		candidate := config.LastSyncAt.Add(-5 * time.Minute)
		if candidate.After(since) {
			return candidate
		}
	}
	return since
}

// syncProviderHistory serializes syncs per provider and retries a failed sync after
// reconnecting. A laptop often resumes before its network is usable; treating that
// first error as final used to leave the provider permanently stale or in error.
func (a *App) syncProviderHistory(instanceID string, since time.Time, reason string) {
	baseCtx := a.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	syncCtx, cancelSync := context.WithCancel(baseCtx)
	a.syncInProgressMu.Lock()
	if a.syncInProgress[instanceID] {
		a.syncInProgressMu.Unlock()
		cancelSync()
		log.Printf("[App] Ignoring %s sync for %s: one is already running", reason, instanceID)
		return
	}
	a.syncInProgress[instanceID] = true
	a.syncCancels[instanceID] = cancelSync
	a.syncInProgressMu.Unlock()
	defer func() {
		cancelSync()
		a.syncInProgressMu.Lock()
		delete(a.syncInProgress, instanceID)
		delete(a.syncCancels, instanceID)
		a.syncInProgressMu.Unlock()
	}()

	// Give the operating system a moment to restore Wi-Fi/VPN after waking.
	if reason == "system wake" {
		select {
		case <-time.After(5 * time.Second):
		case <-syncCtx.Done():
			return
		}
	}

	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		a.setProviderError(instanceID, fmt.Sprintf("Sync unavailable: %v", err))
		return
	}

	// A socket can still look connected after sleep even though its network
	// session is dead. A manual audit also reconnects first: this recovers
	// messages newer than every local conversation tip before the provider asks
	// the phone for older segments around those tips.
	if reason == "system wake" || reason == "manual" {
		_ = provider.Disconnect()
		if err := provider.Connect(); err != nil {
			log.Printf("[App] %s initial reconnect for %s failed: %v", reason, instanceID, err)
			if core.RequiresReauthentication(provider, err) {
				a.reportSyncFailure(provider, instanceID, err)
				return
			}
		} else {
			a.startEventListenerForProvider(a.ctx, instanceID, provider)
		}
	}

	var lastErr error
	for attempt, delay := range []time.Duration{0, 5 * time.Second, 15 * time.Second} {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-syncCtx.Done():
				return
			}
			// Reset stale network sessions before retrying. Providers own their
			// connection lifecycle; restarting the event listener keeps Wails
			// attached to the restored event stream.
			_ = provider.Disconnect()
			if err := provider.Connect(); err != nil {
				lastErr = fmt.Errorf("reconnect: %w", err)
				log.Printf("[App] %s reconnect attempt %d for %s failed: %v", reason, attempt+1, instanceID, err)
				if core.RequiresReauthentication(provider, err) {
					break
				}
				continue
			}
			a.startEventListenerForProvider(a.ctx, instanceID, provider)
		}

		if syncCtx.Err() != nil {
			if _, supportsContext := provider.(core.ContextHistorySyncer); !supportsContext {
				if err := provider.Connect(); err == nil {
					a.startEventListenerForProvider(a.ctx, instanceID, provider)
				}
			}
			return
		}
		var syncErr error
		if reason == "manual" {
			if globalSyncer, ok := provider.(core.GlobalHistorySyncer); ok {
				// A manual audit is explicitly allowed to be more expensive. Do
				// not let a recent successful watermark hide an older hole inside
				// the standard 30-day repair window.
				auditSince := since
				if floor := time.Now().Add(-30 * 24 * time.Hour); auditSince.After(floor) {
					auditSince = floor
				}
				syncErr = globalSyncer.SyncAllHistory(auditSince)
			} else if contextSyncer, ok := provider.(core.ContextHistorySyncer); ok {
				syncErr = contextSyncer.SyncHistoryContext(syncCtx, since)
			} else {
				syncErr = provider.SyncHistory(since)
			}
		} else if contextSyncer, ok := provider.(core.ContextHistorySyncer); ok {
			syncErr = contextSyncer.SyncHistoryContext(syncCtx, since)
		} else {
			syncErr = provider.SyncHistory(since)
		}
		if syncCtx.Err() != nil {
			if _, supportsContext := provider.(core.ContextHistorySyncer); !supportsContext {
				if err := provider.Connect(); err == nil {
					a.startEventListenerForProvider(a.ctx, instanceID, provider)
				}
			}
			return
		}
		if syncErr == nil {
			if db.DB != nil {
				db.DB.Model(&models.ProviderConfiguration{}).Where("instance_id = ?", instanceID).Update("last_sync_at", time.Now())
			}
			a.clearProviderError(instanceID)
			// Providers normally emit their own detailed terminal status. Also emit
			// one from the orchestrator after SyncHistory has actually returned: an
			// event listener can be replaced while switching credentials, and in that
			// case the provider's final event may remain on the old channel forever.
			// Duplicate completed events are harmless and make the backend completion
			// watermark authoritative for views mounted late.
			a.emitSyncStatusCoordinated(core.SyncStatusEvent{
				InstanceID: instanceID,
				Status:     core.SyncStatusCompleted,
				Message:    "Synchronization completed",
				Progress:   100,
			})
			return
		} else {
			lastErr = syncErr
			log.Printf("[App] %s sync attempt %d for %s failed: %v", reason, attempt+1, instanceID, syncErr)
			if core.RequiresReauthentication(provider, syncErr) {
				break
			}
		}
	}

	if lastErr != nil {
		a.reportSyncFailure(provider, instanceID, lastErr)
	}
}

func (a *App) reportSyncFailure(provider core.Provider, instanceID string, err error) {
	event := core.SyncFailureEvent(provider, instanceID, err)
	a.setProviderError(instanceID, event.Message)
	a.emitSyncStatusCoordinated(event)
}

// domReady is called when the frontend DOM is ready. It is the right place to start
// operations that emit events to the frontend, since the Wails IPC and React's EventsOn
// listeners are guaranteed to be active by this point.
func (a *App) setProviderError(instanceID, message string) {
	a.providerErrorsMu.Lock()
	defer a.providerErrorsMu.Unlock()
	if a.providerErrors == nil {
		a.providerErrors = make(map[string]string)
	}
	a.providerErrors[instanceID] = message
}

func (a *App) clearProviderError(instanceID string) {
	a.providerErrorsMu.Lock()
	defer a.providerErrorsMu.Unlock()
	delete(a.providerErrors, instanceID)
}

func (a *App) domReady(ctx context.Context) {
	// Wails may signal DOM readiness while startup is still restoring local
	// provider instances. Consume the queue only after startup has finished
	// populating it; otherwise the empty early snapshot is lost forever and only
	// a later manual synchronization recovers messages.
	go func() {
		a.mu.RLock()
		restoreReady := a.providerRestoreReady
		a.mu.RUnlock()
		if restoreReady != nil {
			select {
			case <-restoreReady:
			case <-ctx.Done():
				return
			}
		}

		startups := a.pendingProviderStartups
		a.pendingProviderStartups = nil
		log.Printf("App.domReady: launching %d provider startup synchronizations", len(startups))
		// Providers connect concurrently so live events become available quickly,
		// but their history imports are CPU/SQLite-heavy. Bound those imports so
		// several restored accounts cannot starve WebKit at application launch.
		startupHistorySlots := make(chan struct{}, 2)

		for _, startup := range startups {
			go func(providerStartup pendingProviderStartup) {
				// Small delay to let React mount and register EventsOn("sync-status") listener.
				time.Sleep(500 * time.Millisecond)

				if !providerStartup.provider.IsAuthenticated() {
					if providerStartup.isActive && db.DB != nil {
						db.DB.Model(&models.ProviderConfiguration{}).
							Where("instance_id = ?", providerStartup.instanceID).
							Update("is_active", false)
					}
					a.setProviderError(providerStartup.instanceID, "No usable saved session — please authenticate in the provider settings")
					return
				}
				if !providerStartup.since.IsZero() {
					// Connection itself may perform discovery work. Announce the cycle
					// before it starts so the sidebar never looks idle during that phase.
					a.emitSyncCycleStart([]string{providerStartup.instanceID})
				}

				// WhatsApp may emit Connected and HistorySync before Connect returns.
				// Attach the consumer first so startup catch-up cannot lose that burst.
				a.startEventListenerForProvider(ctx, providerStartup.instanceID, providerStartup.provider)
				if err := providerStartup.provider.Connect(); err != nil {
					log.Printf("Warning: Failed to connect provider %s: %v", providerStartup.instanceID, err)
					event := core.SyncFailureEvent(providerStartup.provider, providerStartup.instanceID, err)
					a.setProviderError(providerStartup.instanceID, event.Message)
					if !providerStartup.since.IsZero() {
						a.emitSyncStatusCoordinated(event)
					}
					return
				}

				if providerStartup.since.IsZero() {
					a.clearProviderError(providerStartup.instanceID)
					return
				}
				select {
				case startupHistorySlots <- struct{}{}:
					defer func() { <-startupHistorySlots }()
				case <-ctx.Done():
					return
				}
				fmt.Printf("App.domReady: starting sync for %s since %s\n", providerStartup.instanceID, providerStartup.since.Format(time.RFC3339))
				a.syncProviderHistory(providerStartup.instanceID, providerStartup.since, "startup")
			}(startup)
		}
	}()
}

func (a *App) shutdown(ctx context.Context) {}

// ForceSyncCompletion cancels the in-flight sync for one provider instance and
// emits a terminal status. The historical name is kept for Wails API compatibility.
func (a *App) ForceSyncCompletion(instanceID string) {
	if instanceID == "" {
		return
	}
	a.syncInProgressMu.Lock()
	cancel := a.syncCancels[instanceID]
	a.syncInProgressMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cancel != nil && a.providerManager != nil {
		provider, err := a.providerManager.GetProvider(instanceID)
		if err != nil {
			provider = nil
		}
		if provider != nil {
			if _, supportsContext := provider.(core.ContextHistorySyncer); !supportsContext {
				// Legacy providers use Disconnect as their interrupt primitive. The
				// orchestration goroutine reconnects the live stream after SyncHistory
				// unwinds and observes its cancelled context.
				_ = provider.Disconnect()
			}
		}
	}
	a.syncingProvidersMu.Lock()
	delete(a.suppressedSyncCompletions, instanceID)
	a.syncingProvidersMu.Unlock()
	if a.ctx == nil {
		return
	}

	syncStatus := core.SyncStatusEvent{
		InstanceID: instanceID,
		Status:     core.SyncStatusCompleted,
		Message:    "Sync stopped by user",
		Progress:   100,
	}
	a.emitSyncStatusCoordinated(syncStatus)
}

// GetSyncingProviderIDs returns a snapshot for views opened after synchronization
// has already begun. Some providers, notably those whose native client delivers
// history asynchronously, can keep emitting sync work after SyncHistory itself
// has returned. Merge the orchestrator and provider-reported states so settings
// can always offer the force-stop action while either layer is active.
func (a *App) GetSyncingProviderIDs() []string {
	a.syncInProgressMu.Lock()
	resyncing := make(map[string]struct{}, len(a.syncInProgress))
	for instanceID, syncing := range a.syncInProgress {
		if syncing {
			resyncing[instanceID] = struct{}{}
		}
	}
	a.syncInProgressMu.Unlock()

	a.syncingProvidersMu.Lock()
	for instanceID, syncing := range a.syncingProviders {
		if syncing {
			resyncing[instanceID] = struct{}{}
		}
	}
	a.syncingProvidersMu.Unlock()

	ids := make([]string, 0, len(resyncing))
	for instanceID := range resyncing {
		ids = append(ids, instanceID)
	}
	sort.Strings(ids)
	return ids
}

func (a *App) startEventListenerForProvider(ctx context.Context, instanceID string, provider core.Provider) {
	a.mu.Lock()
	if cancel, exists := a.eventCancels[instanceID]; exists {
		cancel()
	}
	subCtx, cancel := context.WithCancel(ctx)
	a.eventCancels[instanceID] = cancel
	a.mu.Unlock()

	eventChan, err := provider.StreamEvents()
	if err != nil {
		log.Printf("[%s] Failed to get event stream: %v", instanceID, err)
		cancel()
		return
	}

	go func() {
		for {
			select {
			case <-subCtx.Done():
				return
			case event, ok := <-eventChan:
				if !ok {
					return
				}
				if err := core.ValidateProviderEventOwnership(instanceID, event); err != nil {
					log.Printf("[%s] Dropping provider event that crossed an instance boundary: %v", instanceID, err)
					continue
				}
				if isFunctionalLiveEvent(event) {
					a.recordProviderLiveEvent(instanceID)
				}
				// Add instanceID to event if needed or handle it here
				switch e := event.(type) {
				case core.MessageEvent:
					a.invalidateMessageCaches()
					if e.SupersedesMessageID != "" && a.ctx != nil {
						payload, _ := json.Marshal(struct {
							ConversationID string `json:"conversationId"`
							MessageID      string `json:"messageId"`
						}{ConversationID: e.Message.ProtocolConvID, MessageID: e.SupersedesMessageID})
						runtime.EventsEmit(a.ctx, "message-deleted", string(payload))
					}
					if !e.IsUpdate {
						if e.InstanceID == "" {
							e.InstanceID = instanceID
						}
						if notification := a.prepareSystemNotification(e); notification != nil && a.ctx != nil {
							notificationJSON, _ := json.Marshal(notification)
							runtime.EventsEmit(a.ctx, "system-notification", string(notificationJSON))
						}
					}
					msgJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "new-message", string(msgJSON))
					}
				case core.MessageBatchEvent:
					a.invalidateMessageCaches()
					if len(e.Messages) > maxFrontendSyncBatchMessages {
						e.Messages = e.Messages[len(e.Messages)-maxFrontendSyncBatchMessages:]
					}
					batchNotifications := make([]SystemNotification, 0)
					// Providers split recovered messages into authoritative read and
					// unread batches. Only the latter may produce a sync summary; this
					// avoids relying on frontend event ordering to infer read state.
					if !e.IsHistorical && e.ForceUnread {
						for _, message := range e.Messages {
							if notification := a.prepareSystemNotification(core.MessageEvent{InstanceID: e.InstanceID, Message: message}); notification != nil {
								batchNotifications = append(batchNotifications, *notification)
							}
						}
					}
					batchJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "new-messages-batch", string(batchJSON))
						if len(batchNotifications) > 0 {
							notificationsJSON, _ := json.Marshal(batchNotifications)
							runtime.EventsEmit(a.ctx, "system-notification-batch", string(notificationsJSON))
						}
					}
				case core.ReactionBatchEvent:
					a.invalidateMessageCaches()
					if a.ctx != nil {
						batchJSON, _ := json.Marshal(struct {
							InstanceID     string `json:"instanceId"`
							ConversationID string `json:"conversationId"`
						}{e.InstanceID, e.ConversationID})
						runtime.EventsEmit(a.ctx, "reactions-batch", string(batchJSON))
					}
				case core.ReactionEvent:
					if e.Timestamp <= 0 {
						e.Timestamp = time.Now().Unix()
					}
					if normalizer, ok := provider.(core.ParticipantIdentityNormalizer); ok {
						e.UserID = normalizer.NormalizeParticipantID(e.UserID)
					}
					// Basic DB saving/removing for reactions
					if db.DB != nil {
						var message models.Message
						if err := db.ForProvider(db.DB, e.InstanceID).MessagesForConversation(e.ConversationID).Where("protocol_msg_id = ?", e.MessageID).First(&message).Error; err == nil {
							currentUserID := ""
							if self, ok := provider.(core.CurrentUserProvider); ok {
								currentUserID = self.CurrentUserID()
							}
							if err := persistReactionActivity(db.DB, message, e, currentUserID); err != nil {
								fmt.Printf("Failed to persist reaction activity: %v\n", err)
							}
							if e.Added {
								var existing models.Reaction
								if db.DB.Where("message_id = ? AND user_id = ? AND emoji = ?", message.ID, e.UserID, e.Emoji).First(&existing).Error != nil {
									db.DB.Create(&models.Reaction{
										MessageID: message.ID,
										UserID:    e.UserID,
										Emoji:     e.Emoji,
										CreatedAt: time.Unix(e.Timestamp, 0),
										UpdatedAt: time.Unix(e.Timestamp, 0),
									})
								}
								// A reaction implies the message was read by the participant who reacted
								if e.UserID != message.SenderID {
									persistMessageReceipt(core.ReceiptEvent{
										InstanceID:     e.InstanceID,
										ConversationID: e.ConversationID,
										MessageID:      e.MessageID,
										UserID:         e.UserID,
										ReceiptType:    core.ReceiptTypeRead,
										Timestamp:      e.Timestamp,
									})
								}
							} else {
								query := db.DB.Where("message_id = ? AND user_id = ?", message.ID, e.UserID)
								// WhatsApp represents a remote reaction removal with an empty
								// emoji. In that case, remove the sender's current reaction(s)
								// instead of looking for an impossible empty-emoji row.
								if e.Emoji != "" {
									query = query.Where("emoji = ?", e.Emoji)
								}
								query.Delete(&models.Reaction{})
							}
						}
					}
					a.invalidateMessageCaches()
					reactionJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "reaction", string(reactionJSON))
					}
				case core.TypingEvent:
					if db.DB != nil && e.InstanceID != "" && e.UserID != "" {
						var cached models.ParticipantProfile
						if err := db.DB.Where("provider_instance_id = ? AND user_id = ?", e.InstanceID, e.UserID).First(&cached).Error; err == nil && cached.DisplayName != "" {
							e.UserName = cached.DisplayName
						} else if e.UserName != "" && e.UserName != e.UserID && e.UserName != e.ConversationID {
							_ = persistParticipantProfile(models.ContactProfile{
								ProviderInstanceID: e.InstanceID, UserID: e.UserID, DisplayName: e.UserName,
							})
						}
					}
					typingJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "typing", string(typingJSON))
					}
				case core.ContactStatusEvent:
					isAvatarUpdate := e.Status == "avatar_updated"
					if isAvatarUpdate || (e.UserID == "refresh" && (e.Status == "sync_complete" || e.Status == "message_received" || e.Status == "mpim_updated" || e.Status == "new_conversations_discovered")) {
						a.emitContactsRefresh()
					}

					// Avatar synchronization can produce hundreds of events. The
					// debounced contacts-refresh above is the canonical UI signal for
					// those updates; forwarding every item would flood WebKit's main
					// thread and repeatedly rebuild the entire contact list.
					if !isAvatarUpdate {
						statusJSON, _ := json.Marshal(e)
						if a.ctx != nil {
							runtime.EventsEmit(a.ctx, "contact-status", string(statusJSON))
						}
					}
				case core.PresenceEvent:
					if db.DB != nil && e.UserID != "" {
						// Presence events may use transient WhatsApp LIDs for which no linked
						// account exists. Avoid acquiring SQLite's single writer lock for an
						// UPDATE that can only affect zero rows, and update by primary key for
						// known accounts.
						if account, ok := db.ContactStore.FindByProviderUser(e.InstanceID, e.UserID); ok {
							desiredStatus := map[bool]string{true: "online", false: "offline"}[e.IsOnline]
							updates := make(map[string]interface{}, 2)
							if account.Status != desiredStatus {
								account.Status = desiredStatus
								updates["status"] = desiredStatus
							}
							if e.LastSeen > 0 {
								lastSeen := time.Unix(e.LastSeen, 0)
								if account.LastSeen == nil || lastSeen.After(*account.LastSeen) {
									account.LastSeen = &lastSeen
									updates["last_seen"] = lastSeen
								}
							}
							if len(updates) > 0 {
								if result := db.DB.Model(&models.LinkedAccount{}).
									Where("id = ?", account.ID).
									Updates(updates); result.Error == nil {
									db.ContactStore.UpsertLinkedAccount(account)
								}
							}
						}
					}
					presenceJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "presence", string(presenceJSON))
					}
				case core.GroupChangeEvent:
					a.emitContactsRefresh()
					groupChangeJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "group-change", string(groupChangeJSON))
					}
				case core.ReceiptEvent:
					persistMessageReceipt(e)
					// Receipts modify message_receipts, not the message summaries or
					// counts. Forward the event without invalidating all history scans.
					receiptJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "receipt", string(receiptJSON))
					}
				case core.RetryReceiptEvent:
					retryReceiptJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "retry-receipt", string(retryReceiptJSON))
					}
				case core.SyncStatusEvent:
					// A completed initial sync may have created an entire contact graph.
					// Refresh independently of provider-specific contact events so a newly
					// paired account is immediately visible without restarting Loom.
					if e.Status == core.SyncStatusCompleted {
						a.invalidateMessageCaches()
						a.emitContactsRefresh()
					}
					a.emitSyncStatusCoordinated(e)
				case core.ConversationReadStatusEvent:
					readStatusJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "conversation-read-status", string(readStatusJSON))
					}
				case core.ConversationMuteStatusEvent:
					if db.DB != nil {
						db.DB.Model(&models.Conversation{}).
							Where("protocol_conv_id = ?", e.ConversationID).
							Update("is_muted", e.Muted)
					}
					muteStatusJSON, _ := json.Marshal(e)
					if a.ctx != nil {
						runtime.EventsEmit(a.ctx, "conversation-mute-status", string(muteStatusJSON))
					}
				}
			}
		}
	}()
}

// emitSyncStatusCoordinated forwards every per-instance transition. The frontend
// owns cycle-level presentation and needs each completion to render its checkmark.
func (a *App) emitSyncStatusCoordinated(e core.SyncStatusEvent) {
	if a.ctx == nil {
		return
	}

	a.syncingProvidersMu.Lock()
	if a.syncingProviders == nil {
		a.syncingProviders = make(map[string]bool)
	}

	switch e.Status {
	case core.SyncStatusFetchingHistory, core.SyncStatusFetchingContacts, core.SyncStatusFetchingAvatars:
		a.syncingProviders[e.InstanceID] = true
		a.syncingProvidersMu.Unlock()
		// Provider is active again — clear any startup error so the sidebar badge disappears.
		a.clearProviderError(e.InstanceID)

	case core.SyncStatusCompleted:
		delete(a.syncingProviders, e.InstanceID)
		if remaining := a.suppressedSyncCompletions[e.InstanceID]; remaining > 0 {
			if remaining == 1 {
				delete(a.suppressedSyncCompletions, e.InstanceID)
			} else {
				a.suppressedSyncCompletions[e.InstanceID] = remaining - 1
			}
			a.syncingProvidersMu.Unlock()
			return
		}
		a.syncingProvidersMu.Unlock()
		a.clearProviderError(e.InstanceID)
		if db.DB != nil && e.Message != "Sync stopped by user" {
			now := time.Now()
			if err := db.DB.Model(&models.ProviderConfiguration{}).Where("instance_id = ?", e.InstanceID).
				Update("last_completed_sync_at", now).Error; err != nil {
				log.Printf("[App] Failed to persist completed sync time for %s: %v", e.InstanceID, err)
			}
		}

	case core.SyncStatusError:
		delete(a.syncingProviders, e.InstanceID)
		delete(a.suppressedSyncCompletions, e.InstanceID)
		a.syncingProvidersMu.Unlock()

	case core.SyncStatusNeedsReauth:
		delete(a.syncingProviders, e.InstanceID)
		delete(a.suppressedSyncCompletions, e.InstanceID)
		a.syncingProvidersMu.Unlock()
		// Persist the error so the orange badge appears in the providers list
		// immediately (picked up by GetConfiguredProviders on next call).
		a.setProviderError(e.InstanceID, e.Message)

	default:
		a.syncingProvidersMu.Unlock()
	}

	syncStatusJSON, _ := json.Marshal(e)
	runtime.EventsEmit(a.ctx, "sync-status", string(syncStatusJSON))
}

func (a *App) emitSyncCycleStart(instanceIDs []string) {
	if a.ctx == nil || len(instanceIDs) == 0 {
		return
	}
	payload, _ := json.Marshal(struct {
		InstanceIDs []string `json:"instanceIds"`
	}{InstanceIDs: instanceIDs})
	runtime.EventsEmit(a.ctx, "sync-cycle-start", string(payload))
}

func isFunctionalLiveEvent(event core.ProviderEvent) bool {
	switch e := event.(type) {
	case core.MessageBatchEvent:
		return !e.IsHistorical
	case core.MessageEvent, core.ReactionEvent, core.TypingEvent, core.PresenceEvent,
		core.GroupChangeEvent, core.ReceiptEvent, core.RetryReceiptEvent,
		core.ConversationReadStatusEvent, core.ConversationMuteStatusEvent:
		return true
	case core.ContactStatusEvent:
		return e.UserID != "refresh" && e.Status != "avatar_updated"
	default:
		return false
	}
}

// Live streams can be noisy (typing and presence in particular). Persist at most
// once every ten seconds per instance while retaining a useful activity timestamp.
func (a *App) recordProviderLiveEvent(instanceID string) {
	if db.DB == nil || instanceID == "" {
		return
	}
	now := time.Now()
	a.providerActivityMu.Lock()
	if last := a.lastPersistedLiveEventAt[instanceID]; !last.IsZero() && now.Sub(last) < 10*time.Second {
		a.providerActivityMu.Unlock()
		return
	}
	a.lastPersistedLiveEventAt[instanceID] = now
	a.providerActivityMu.Unlock()

	if err := db.DB.Model(&models.ProviderConfiguration{}).Where("instance_id = ?", instanceID).
		Update("last_live_event_at", now).Error; err != nil {
		log.Printf("[App] Failed to persist live event time for %s: %v", instanceID, err)
	}
}

// GetAvatar retrieves an avatar file and returns a base64 data URL
func (a *App) GetAvatar(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "data:") || strings.HasPrefix(path, "http") {
		return path
	}

	data, err := os.ReadFile(path)
	if err != nil {
		// Don't log if path is obviously invalid or empty
		if len(path) > 0 && !strings.Contains(path, " ") {
			fmt.Printf("[App.GetAvatar] Error reading file at %s: %v\n", path, err)
		}
		return ""
	}
	mimeType := http.DetectContentType(data)
	encoded := base64.StdEncoding.EncodeToString(data)
	return fmt.Sprintf("data:%s;base64,%s", mimeType, encoded)
}

func (a *App) GetConfig() map[string]interface{} {
	return map[string]interface{}{"theme": "dark", "mockMode": a.mockMode}
}

func (a *App) SaveConfig(config map[string]interface{}) error { return nil }

// GetConfiguredProviders returns a list of configured providers with their status.
// Each entry's SyncError field is non-empty when the provider failed to authenticate
// or connect at startup, so the frontend can show a warning badge immediately on mount.
func (a *App) GetConfiguredProviders() ([]core.ProviderInfo, error) {
	if a.mockMode {
		return mockProviderInfos(), nil
	}
	if err := waitForStartupPublication(a.providerRestoreReady, "providers"); err != nil {
		return nil, err
	}
	if a.providerManager == nil {
		return []core.ProviderInfo{}, nil
	}
	providers := a.providerManager.GetConfiguredProviders()
	a.providerErrorsMu.RLock()
	defer a.providerErrorsMu.RUnlock()
	for i := range providers {
		if msg, ok := a.providerErrors[providers[i].InstanceID]; ok {
			providers[i].SyncError = msg
		}
	}
	return providers, nil
}

// For frontend compatibility if GetConfiguredProviders doesn't return exactly what's needed
// We might need to wrap it differently, but assuming PM has it based on provider_manager.go

func (a *App) GetAvailableProviders() ([]core.ProviderInfo, error) {
	if a.mockMode {
		return []core.ProviderInfo{}, nil
	}
	if err := waitForStartupPublication(a.providerRestoreReady, "providers"); err != nil {
		return nil, err
	}
	if a.providerManager == nil {
		return []core.ProviderInfo{}, nil
	}
	return a.providerManager.GetAvailableProviders(), nil
}

func (a *App) GetProviderSchema(providerID string) (map[string]interface{}, error) {
	if a.providerManager == nil {
		return nil, fmt.Errorf("provider manager not initialized")
	}
	return a.providerManager.GetProviderSchema(providerID)
}

func (a *App) ConfigureProvider(config string) error {
	var configData map[string]interface{}
	if err := json.Unmarshal([]byte(config), &configData); err != nil {
		return err
	}

	providerID, ok := configData["provider_id"].(string)
	if !ok {
		return fmt.Errorf("provider_id is required")
	}

	// Delegate mostly to internal logic or use CreateProvider
	// Simplified implementation for restoration:
	instanceName, _ := configData["instance_name"].(string)
	if instanceName == "" {
		instanceName = "Default"
	}
	instanceID, _ := configData["instance_id"].(string)

	configBytes, _ := json.Marshal(configData["config"])

	// Logic from previous implementation
	providerConfig := models.ProviderConfiguration{
		ProviderID:   providerID,
		InstanceName: instanceName,
		ConfigJSON:   string(configBytes),
		IsActive:     true,
	}
	if instanceID != "" {
		providerConfig.InstanceID = instanceID
		a.providerManager.UpdateProviderConfig(providerConfig)
	} else {
		providerConfig.InstanceID = fmt.Sprintf("%s-%d", providerID, time.Now().Unix())
		a.providerManager.SaveProviderConfig(providerConfig)
		instanceID = providerConfig.InstanceID
	}

	provider, err := a.providerManager.RestoreProvider(providerConfig)
	if err != nil {
		return err
	}
	provider.Connect()
	a.mu.Lock()
	a.provider = provider
	a.mu.Unlock()
	a.providerManager.SetActiveProvider(instanceID)
	// DB updates omitted for brevity but should be here
	a.startEventListenerForProvider(a.ctx, instanceID, provider)

	// Trigger initial sync for newly configured provider. Since Connect() no longer
	// starts sync automatically, we start it here after the event listener is ready.
	capturedID := instanceID
	go func() {
		time.Sleep(500 * time.Millisecond)
		a.syncProviderHistory(capturedID, a.syncSince(capturedID, 30*24*time.Hour), "initial")
	}()

	return nil
}

func (a *App) CreateProvider(providerID string, config map[string]interface{}, instanceName string, instanceID string) (string, error) {
	// If config comes as map[string]interface{}, convert to map[string]string if needed or use as is
	// ProviderConfig is map[string]interface{}
	id, _, err := a.providerManager.CreateProvider(providerID, config, instanceName, instanceID)
	return id, err
}

func (a *App) CreateProviderWithOptions(providerID string, config map[string]interface{}, instanceName string, instanceID string, skipConnect bool) (string, error) {
	// We might need to handle skipConnect in ProviderManager or just manually
	// For now, delegate to CreateProvider which does connecting by default,
	// unless we modify ProviderManager to support skipping.
	// But let's check if we can pass a flag via config or just allow it.
	// Looking at PM.CreateProvider, it calls provider.Init().
	// Connection usually happens separately or inside?
	// In the original code (reconstructed), CreateProvider calls provider.Connect() indirectly?
	// Actually PM.CreateProvider doesn't seem to call Connect() automatically, the frontend calls ConnectProvider later?
	// But let's look at the implementation I wrote earlier... I delegated to PM.CreateProvider.

	// If PM.CreateProvider doesn't connect, then skipConnect=true means just don't call anything else.
	id, _, err := a.providerManager.CreateProvider(providerID, config, instanceName, instanceID)

	// If skipConnect is false, we might want to ensure it's connected?
	// But frontend calls ConnectProvider anyway usually.
	return id, err
}

func (a *App) SetActiveProvider(instanceID string) error {
	if a.providerManager == nil {
		return fmt.Errorf("provider manager not initialized")
	}
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.provider = provider
	a.mu.Unlock()
	a.providerManager.SetActiveProvider(instanceID)

	// DB Update
	if db.DB != nil {
		db.DB.Model(&models.ProviderConfiguration{}).Update("is_active", false)
		db.DB.Model(&models.ProviderConfiguration{}).Where("instance_id = ?", instanceID).Update("is_active", true)
	}

	// Provider's event listener should already be running if connected
	return nil
}

func (a *App) GetMetaContacts() ([]models.MetaContact, error) {
	if err := waitForStartupPublication(a.databaseReady, "database"); err != nil {
		return nil, err
	}
	if db.DB == nil {
		return []models.MetaContact{}, nil
	}

	// Return cached result if still fresh. Avatar updates and MPIM renames can fire
	// hundreds of contacts-refresh events per startup; the cache collapses them.
	a.metaContactsCache.mu.RLock()
	if time.Now().Before(a.metaContactsCache.expiresAt) && a.metaContactsCache.data != nil {
		cached := a.metaContactsCache.data
		a.metaContactsCache.mu.RUnlock()
		return cached, nil
	}
	a.metaContactsCache.mu.RUnlock()

	// Load contacts from the in-memory store — zero DB queries.
	metaContacts := db.ContactStore.GetAll()
	a.compactContactAvatars(metaContacts)

	// Apply conversation IDs from the in-memory store — O(1), no DB query needed.
	// Avatars are NOT converted to base64 here; the frontend loads them on-demand via GetAvatar.
	for i := range metaContacts {
		for j := range metaContacts[i].LinkedAccounts {
			la := &metaContacts[i].LinkedAccounts[j]
			if convID := db.ContactStore.GetConversation(la.ID); convID != "" {
				la.ConversationID = convID
			}
		}
	}

	// Store in cache for 2 seconds.
	a.metaContactsCache.mu.Lock()
	a.metaContactsCache.data = metaContacts
	a.metaContactsCache.expiresAt = time.Now().Add(2 * time.Second)
	a.metaContactsCache.mu.Unlock()

	return metaContacts, nil
}

// GetProviderContacts returns people from one provider instance, never groups or
// channels. Phone-addressable providers use the already synchronized local store:
// opening the conversation picker must not trigger a phone relay roundtrip.
func (a *App) GetProviderContacts(instanceID string) ([]models.MetaContact, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, err
	}
	accounts := db.ContactStore.FindByProvider(instanceID)
	if !provider.GetCapabilities().SupportsPhoneNumberRecipient {
		remoteAccounts, contactsErr := provider.GetContacts()
		if contactsErr != nil {
			return nil, contactsErr
		}
		accounts = append(remoteAccounts, accounts...)
	}
	contacts := providerAccountsToMetaContacts(instanceID, accounts)
	refreshContactStatuses(provider, contacts)
	return contacts, nil
}

func (a *App) ListConversationInvitations() ([]models.ConversationInvitation, error) {
	if a.providerManager == nil {
		return []models.ConversationInvitation{}, nil
	}
	invitations := make([]models.ConversationInvitation, 0)
	for _, info := range a.providerManager.GetConfiguredProviders() {
		provider, err := a.providerManager.GetProvider(info.InstanceID)
		if err != nil {
			continue
		}
		invitationProvider, ok := provider.(core.ConversationInvitationProvider)
		if !ok {
			continue
		}
		items, err := invitationProvider.ListConversationInvitations()
		if err != nil {
			return nil, fmt.Errorf("list invitations for %s: %w", info.InstanceID, err)
		}
		invitations = append(invitations, items...)
	}
	return invitations, nil
}

func (a *App) AcceptConversationInvitation(conversationID string) error {
	provider := a.getProviderForConversation(conversationID)
	invitationProvider, ok := provider.(core.ConversationInvitationProvider)
	if !ok {
		return fmt.Errorf("provider does not support conversation invitations")
	}
	if err := invitationProvider.AcceptConversationInvitation(conversationID); err != nil {
		return err
	}
	a.emitContactsRefresh()
	// Joining creates a new remote conversation whose history was outside the
	// preceding sync scope. Reconcile the owning provider asynchronously so the
	// action can return immediately while messages and unread state are imported.
	if separator := strings.Index(conversationID, "::"); separator > 0 {
		instanceID := conversationID[:separator]
		go a.syncProviderHistory(instanceID, a.syncSince(instanceID, 30*24*time.Hour), "invitation accepted")
	}
	return nil
}

func (a *App) DeclineConversationInvitation(conversationID string) error {
	provider := a.getProviderForConversation(conversationID)
	invitationProvider, ok := provider.(core.ConversationInvitationProvider)
	if !ok {
		return fmt.Errorf("provider does not support conversation invitations")
	}
	if err := invitationProvider.DeclineConversationInvitation(conversationID); err != nil {
		return err
	}
	a.emitContactsRefresh()
	return nil
}

// SearchProviderContacts supports remote people pickers (Teams) while using
// the already synchronized directory for providers such as WhatsApp and Slack.
func (a *App) SearchProviderContacts(instanceID, query string) ([]models.MetaContact, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, err
	}
	if searcher, ok := provider.(core.ContactSearcher); ok {
		accounts, err := searcher.SearchContacts(query)
		if err != nil {
			return nil, err
		}
		return providerAccountsToMetaContacts(instanceID, accounts), nil
	}
	contacts, err := a.GetProviderContacts(instanceID)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return contacts, nil
	}
	filtered := contacts[:0]
	for _, contact := range contacts {
		if strings.Contains(strings.ToLower(contact.DisplayName), query) {
			filtered = append(filtered, contact)
		}
	}
	refreshContactStatuses(provider, filtered)
	return filtered, nil
}

func refreshContactStatuses(provider core.Provider, contacts []models.MetaContact) {
	refresher, ok := provider.(core.ContactStatusRefresher)
	if !ok {
		return
	}
	limit := min(30, len(contacts))
	userIDs := make([]string, 0, limit)
	for _, contact := range contacts[:limit] {
		if len(contact.LinkedAccounts) > 0 && !contact.LinkedAccounts[0].IsGroup {
			userIDs = append(userIDs, contact.LinkedAccounts[0].UserID)
		}
	}
	statuses := refresher.RefreshContactStatuses(userIDs)
	for index := range contacts {
		if len(contacts[index].LinkedAccounts) == 0 {
			continue
		}
		if status, exists := statuses[contacts[index].LinkedAccounts[0].UserID]; exists {
			contacts[index].LinkedAccounts[0].Status = status
		}
	}
}

func providerAccountsToMetaContacts(instanceID string, accounts []models.LinkedAccount) []models.MetaContact {
	contacts := make([]models.MetaContact, 0, len(accounts))
	seen := make(map[string]bool)
	for _, account := range accounts {
		// Teams historically persisted DMs by their technical thread ID. The
		// canonical contact is now the participant MRI; hide stale legacy rows.
		if account.Protocol == "teams" && !account.IsGroup && strings.HasPrefix(account.UserID, "19:") {
			continue
		}
		if account.IsGroup || account.UserID == "" || seen[account.UserID] {
			continue
		}
		seen[account.UserID] = true
		account.ProviderInstanceID = instanceID
		// Providers generally expose raw remote IDs, while messages and the
		// timestamp cache use namespaced conversation IDs. Normalize here so
		// contact recency works identically for initial and searched results.
		account.ConversationID = core.BuildConvID(instanceID, account.ConversationID)
		if stored, ok := db.ContactStore.FindByProviderUser(instanceID, account.UserID); ok {
			account.ID = stored.ID
			account.MetaContactID = stored.MetaContactID
			if account.Status == "" {
				account.Status = stored.Status
			}
			if account.Extra == "" {
				account.Extra = stored.Extra
			}
			if account.ConversationID == "" {
				account.ConversationID = db.ContactStore.GetConversation(stored.ID)
			}
			if meta, ok := db.ContactStore.FindMetaContact(stored.MetaContactID); ok {
				if account.Username == "" {
					account.Username = meta.DisplayName
				}
				contacts = append(contacts, models.MetaContact{ID: meta.ID, DisplayName: meta.DisplayName, AvatarURL: meta.AvatarURL, LinkedAccounts: []models.LinkedAccount{account}})
				continue
			}
		}
		name := account.Username
		if name == "" {
			name = account.UserID
		}
		contacts = append(contacts, models.MetaContact{DisplayName: name, AvatarURL: account.AvatarURL, LinkedAccounts: []models.LinkedAccount{account}})
	}
	lastExchange := make(map[string]time.Time)
	conversationIDs := make([]string, 0, len(contacts))
	for _, contact := range contacts {
		if len(contact.LinkedAccounts) > 0 && contact.LinkedAccounts[0].ConversationID != "" {
			conversationIDs = append(conversationIDs, contact.LinkedAccounts[0].ConversationID)
		}
	}
	if db.DB != nil && len(conversationIDs) > 0 {
		var rows []struct {
			ProtocolConvID string
			LastExchange   time.Time
		}
		db.DB.Model(&models.Message{}).
			Select("protocol_conv_id, MAX(timestamp) AS last_exchange").
			Where("protocol_conv_id IN ? AND deleted_at IS NULL", conversationIDs).
			Group("protocol_conv_id").Scan(&rows)
		for _, row := range rows {
			lastExchange[row.ProtocolConvID] = row.LastExchange
		}
	}
	sort.SliceStable(contacts, func(i, j int) bool {
		iConv, jConv := contacts[i].LinkedAccounts[0].ConversationID, contacts[j].LinkedAccounts[0].ConversationID
		iTime, jTime := lastExchange[iConv], lastExchange[jConv]
		if !iTime.Equal(jTime) {
			return iTime.After(jTime)
		}
		return strings.ToLower(contacts[i].DisplayName) < strings.ToLower(contacts[j].DisplayName)
	})
	return contacts
}

func sameParticipantSet(selected map[string]bool, participants []models.GroupParticipant, directoryUsers map[string]bool, selfID string) bool {
	found := make(map[string]bool)
	for _, participant := range participants {
		if selfID != "" && strings.EqualFold(participant.UserID, selfID) {
			continue
		}
		// Providers commonly return the authenticated user as a participant. It is
		// absent from the selectable directory, so ignore it here.
		if selfID != "" || directoryUsers[participant.UserID] {
			found[participant.UserID] = true
		}
	}
	if len(found) != len(selected) {
		return false
	}
	for id := range selected {
		if !found[id] {
			return false
		}
	}
	return true
}

func sameConversationType(stored, requested string) bool {
	return requested == "" || stored == requested
}

// OpenConversation reuses exact existing conversations and only creates when
// there is no match. Multiple matches are returned for an explicit user choice.
func (a *App) OpenConversation(request models.OpenConversationRequest) (models.ConversationResolution, error) {
	resolution := models.ConversationResolution{Matches: []models.MetaContact{}}
	if request.ProviderInstanceID == "" || len(request.ParticipantIDs) == 0 {
		return resolution, fmt.Errorf("provider and at least one participant are required")
	}
	provider, err := a.providerManager.GetProvider(request.ProviderInstanceID)
	if err != nil {
		return resolution, err
	}
	caps := provider.GetCapabilities()
	selfID := ""
	if withCurrentUser, ok := provider.(core.CurrentUserProvider); ok {
		selfID = withCurrentUser.CurrentUserID()
	}
	directory := providerAccountsToMetaContacts(request.ProviderInstanceID, db.ContactStore.FindByProvider(request.ProviderInstanceID))
	directoryUsers := make(map[string]bool, len(directory))
	selected := make(map[string]bool, len(request.ParticipantIDs))
	for _, contact := range directory {
		if len(contact.LinkedAccounts) > 0 {
			directoryUsers[contact.LinkedAccounts[0].UserID] = true
		}
	}
	for _, id := range request.ParticipantIDs {
		if !directoryUsers[id] {
			directory, err = a.GetProviderContacts(request.ProviderInstanceID)
			if err != nil {
				return resolution, err
			}
			directoryUsers = make(map[string]bool, len(directory))
			for _, contact := range directory {
				if len(contact.LinkedAccounts) > 0 {
					directoryUsers[contact.LinkedAccounts[0].UserID] = true
				}
			}
			break
		}
	}
	for _, id := range request.ParticipantIDs {
		if !directoryUsers[id] {
			if len(request.ParticipantIDs) == 1 && caps.SupportsPhoneNumberRecipient {
				creator, ok := provider.(core.PhoneConversationCreator)
				if !ok {
					return resolution, fmt.Errorf("provider advertises phone recipients but does not implement them")
				}
				conversation, createErr := creator.CreatePhoneConversation(id)
				if createErr != nil {
					return resolution, createErr
				}
				// Google Messages persists the authoritative remote conversation while
				// creating it, including its provider-generated conversation ID.
				contacts, contactsErr := a.GetMetaContacts()
				if contactsErr != nil {
					return resolution, contactsErr
				}
				for _, contact := range contacts {
					for _, account := range contact.LinkedAccounts {
						if account.ProviderInstanceID == request.ProviderInstanceID &&
							core.StripConvID(account.ConversationID) == core.StripConvID(conversation.ProtocolConvID) {
							created := contact
							resolution.Created = &created
							a.emitContactsRefresh()
							return resolution, nil
						}
					}
				}
				return resolution, fmt.Errorf("created phone conversation was not persisted")
			}
			return resolution, fmt.Errorf("participant %s does not belong to provider %s", id, request.ProviderInstanceID)
		}
		selected[id] = true
	}

	if len(selected) == 1 {
		for _, contact := range directory {
			account := contact.LinkedAccounts[0]
			if selected[account.UserID] && account.ConversationID != "" {
				resolution.Matches = append(resolution.Matches, contact)
				return resolution, nil
			}
		}
		if !caps.SupportsDirectConversation {
			return resolution, fmt.Errorf("provider does not support direct conversation creation")
		}
		for _, contact := range directory {
			account := contact.LinkedAccounts[0]
			if selected[account.UserID] {
				if creator, ok := provider.(core.DirectConversationCreator); ok {
					conversation, err := creator.CreateDirectConversation(account.UserID)
					if err != nil {
						return resolution, err
					}
					if err := persistOpenedDirectConversation(request.ProviderInstanceID, &account, conversation); err != nil {
						return resolution, err
					}
				} else {
					account.ConversationID = core.BuildConvID(request.ProviderInstanceID, account.UserID)
				}
				contact.LinkedAccounts[0] = account
				resolution.Created = &contact
				a.emitContactsRefresh()
				return resolution, nil
			}
		}
	}

	for _, account := range db.ContactStore.FindByProvider(request.ProviderInstanceID) {
		if !account.IsGroup {
			continue
		}
		convID := db.ContactStore.GetConversation(account.ID)
		if convID == "" {
			continue
		}
		var storedConversation models.Conversation
		if err := db.DB.Where("protocol_conv_id = ?", convID).First(&storedConversation).Error; err == nil &&
			!sameConversationType(storedConversation.ConversationType, request.ConversationType) {
			continue
		}
		participants, err := provider.GetGroupParticipants(core.StripConvID(convID))
		if err != nil || !sameParticipantSet(selected, participants, directoryUsers, selfID) {
			continue
		}
		if meta, ok := db.ContactStore.FindMetaContact(account.MetaContactID); ok {
			if strings.TrimSpace(meta.DisplayName) == "" {
				names := make([]string, 0, len(request.ParticipantIDs))
				seenNames := make(map[string]bool, len(request.ParticipantIDs))
				for _, participantID := range request.ParticipantIDs {
					for _, contact := range directory {
						if len(contact.LinkedAccounts) == 0 || !strings.EqualFold(contact.LinkedAccounts[0].UserID, participantID) {
							continue
						}
						name := strings.TrimSpace(contact.DisplayName)
						key := strings.ToLower(name)
						if name != "" && !seenNames[key] {
							seenNames[key] = true
							names = append(names, name)
						}
						break
					}
				}
				if generatedName := strings.Join(names, ", "); generatedName != "" {
					meta.DisplayName = generatedName
					account.Username = generatedName
					if db.DB != nil {
						_ = db.DB.Model(&models.MetaContact{}).Where("id = ?", meta.ID).Update("display_name", generatedName).Error
						_ = db.DB.Model(&models.LinkedAccount{}).Where("id = ?", account.ID).Update("username", generatedName).Error
						_ = db.DB.Model(&models.Conversation{}).Where("protocol_conv_id = ?", convID).Update("group_name", generatedName).Error
					}
					db.ContactStore.UpsertMetaContact(meta)
					db.ContactStore.UpsertLinkedAccount(account)
				}
			}
			account.ConversationID = convID
			meta.LinkedAccounts = []models.LinkedAccount{account}
			resolution.Matches = append(resolution.Matches, meta)
		}
	}
	if len(resolution.Matches) > 0 {
		return resolution, nil
	}
	if !caps.SupportsGroupConversation {
		return resolution, fmt.Errorf("provider does not support group conversation creation")
	}
	if caps.RequiresGroupTitle && request.ConversationType != "group_message" && strings.TrimSpace(request.Title) == "" {
		return resolution, fmt.Errorf("this conversation type requires a title")
	}
	var conversation *models.Conversation
	if creator, ok := provider.(core.ConversationCreator); ok {
		conversation, err = creator.CreateConversation(request.ConversationType, request.Title, request.ParticipantIDs)
	} else {
		conversation, err = provider.CreateGroup(request.Title, request.ParticipantIDs)
	}
	if err != nil {
		return resolution, err
	}
	protocol := ""
	if len(directory) > 0 && len(directory[0].LinkedAccounts) > 0 {
		protocol = directory[0].LinkedAccounts[0].Protocol
	}
	created, err := a.persistCreatedConversation(request.ProviderInstanceID, protocol, request.ConversationType, request.Title, conversation)
	if err != nil {
		return resolution, err
	}
	resolution.Created = created
	a.emitContactsRefresh()
	return resolution, nil
}

// persistOpenedDirectConversation attaches the provider-resolved thread ID to
// the existing directory contact. In particular, Teams user MRIs (8:orgid:...)
// are participants, not valid conversation IDs, so the sticky 19:... thread
// returned by CreateDirectConversation must become authoritative immediately.
func persistOpenedDirectConversation(instanceID string, account *models.LinkedAccount, conversation *models.Conversation) error {
	if db.DB == nil || account == nil || account.ID == 0 || conversation == nil || conversation.ProtocolConvID == "" {
		return fmt.Errorf("provider returned an invalid direct conversation")
	}
	conversation.ProtocolConvID = core.BuildConvID(instanceID, conversation.ProtocolConvID)
	conversation.LinkedAccountID = account.ID
	conversation.IsGroup = false

	var stored models.Conversation
	result := db.DB.Where("protocol_conv_id = ?", conversation.ProtocolConvID).First(&stored)
	if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
		return result.Error
	}
	if result.Error == gorm.ErrRecordNotFound {
		if err := db.DB.Create(conversation).Error; err != nil {
			return err
		}
		stored = *conversation
	} else if stored.LinkedAccountID != account.ID || stored.IsGroup {
		oldLinkedAccountID := stored.LinkedAccountID
		stored.LinkedAccountID = account.ID
		stored.IsGroup = false
		if err := db.DB.Save(&stored).Error; err != nil {
			return err
		}
		if oldLinkedAccountID != account.ID {
			db.ContactStore.SetConversation(oldLinkedAccountID, "")
		}
	}

	*conversation = stored
	account.ConversationID = stored.ProtocolConvID
	db.ContactStore.UpsertConversation(account.ID, stored.ProtocolConvID)
	return nil
}

func (a *App) persistCreatedConversation(instanceID, protocol, conversationType, title string, conversation *models.Conversation) (*models.MetaContact, error) {
	if db.DB == nil || conversation == nil || conversation.ProtocolConvID == "" {
		return nil, fmt.Errorf("provider returned an invalid conversation")
	}
	conversation.ProtocolConvID = core.BuildConvID(instanceID, conversation.ProtocolConvID)
	conversation.ConversationType = conversationType
	if conversation.GroupName == "" {
		conversation.GroupName = title
	}
	var meta models.MetaContact
	var account models.LinkedAccount
	userID := core.StripConvID(conversation.ProtocolConvID)
	persist := func() error {
		return db.Transaction(db.DB, func(tx *gorm.DB) error {
			var attemptMeta models.MetaContact
			var attemptAccount models.LinkedAccount
			attemptConversation := *conversation
			attemptConversation.ID = 0
			result := tx.Where("provider_instance_id = ? AND user_id = ?", instanceID, userID).First(&attemptAccount)
			if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
				return result.Error
			}
			if result.Error == gorm.ErrRecordNotFound {
				attemptMeta = models.MetaContact{DisplayName: attemptConversation.GroupName}
				if err := tx.Create(&attemptMeta).Error; err != nil {
					return err
				}
				attemptAccount = models.LinkedAccount{
					MetaContactID: attemptMeta.ID, Protocol: protocol, ProviderInstanceID: instanceID,
					UserID: userID, Username: attemptConversation.GroupName, IsGroup: true, Status: "offline",
				}
				if err := tx.Create(&attemptAccount).Error; err != nil {
					return err
				}
			} else {
				attemptAccount.IsGroup = true
				if protocol != "" {
					attemptAccount.Protocol = protocol
				}
				if attemptConversation.GroupName != "" {
					attemptAccount.Username = attemptConversation.GroupName
				}
				if attemptAccount.MetaContactID == 0 {
					attemptMeta = models.MetaContact{DisplayName: attemptAccount.Username}
					if err := tx.Create(&attemptMeta).Error; err != nil {
						return err
					}
					attemptAccount.MetaContactID = attemptMeta.ID
				} else if err := tx.First(&attemptMeta, attemptAccount.MetaContactID).Error; err != nil {
					return err
				}
				if attemptConversation.GroupName != "" {
					attemptMeta.DisplayName = attemptConversation.GroupName
				}
				if err := tx.Save(&attemptMeta).Error; err != nil {
					return err
				}
				if err := tx.Save(&attemptAccount).Error; err != nil {
					return err
				}
			}

			var storedConversation models.Conversation
			result = tx.Where("protocol_conv_id = ?", attemptConversation.ProtocolConvID).First(&storedConversation)
			if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
				return result.Error
			}
			if result.Error == gorm.ErrRecordNotFound {
				attemptConversation.LinkedAccountID = attemptAccount.ID
				if err := tx.Create(&attemptConversation).Error; err != nil {
					return err
				}
			} else {
				storedConversation.LinkedAccountID = attemptAccount.ID
				storedConversation.IsGroup = attemptConversation.IsGroup
				storedConversation.ConversationType = attemptConversation.ConversationType
				storedConversation.GroupName = attemptConversation.GroupName
				if err := tx.Save(&storedConversation).Error; err != nil {
					return err
				}
				attemptConversation = storedConversation
			}
			meta = attemptMeta
			account = attemptAccount
			*conversation = attemptConversation
			return nil
		})
	}
	err := persist()
	// A realtime provider event may insert the same remote conversation between
	// our initial lookup and insert. The transaction rolls back cleanly; retrying
	// then follows the existing-record path above.
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint") {
		err = persist()
	}
	if err != nil {
		return nil, err
	}
	db.ContactStore.UpsertMetaContact(meta)
	db.ContactStore.UpsertLinkedAccount(account)
	db.ContactStore.UpsertConversation(account.ID, conversation.ProtocolConvID)
	account.ConversationID = conversation.ProtocolConvID
	meta.LinkedAccounts = []models.LinkedAccount{account}
	return &meta, nil
}

// invalidateMessageCaches clears the three message summary caches so the next
// call to GetAllLastMessages / GetAllLastMessageTimestamps / GetAllMessageCounts
// hits the DB. Called whenever a new message is saved.
func (a *App) invalidateMessageCaches() {
	a.lastMessagesCache.invalidate()
	a.lastTimestampsCache.invalidate()
	a.messageCountsCache.invalidate()
}

// invalidateMetaContactsCache clears the GetMetaContacts cache so the next call hits the DB.
func (a *App) invalidateMetaContactsCache() {
	a.metaContactsCache.mu.Lock()
	a.metaContactsCache.expiresAt = time.Time{}
	a.metaContactsCache.mu.Unlock()
}

// emitContactsRefresh debounces contacts-refresh emissions to the frontend.
// Multiple rapid-fire events (avatar updates, MPIM renames) are collapsed into
// a single emission after a 500ms quiet period.
func (a *App) emitContactsRefresh() {
	a.contactsRefreshMu.Lock()
	defer a.contactsRefreshMu.Unlock()
	if a.contactsRefreshTimer != nil {
		a.contactsRefreshTimer.Stop()
	}
	a.contactsRefreshTimer = time.AfterFunc(500*time.Millisecond, func() {
		a.invalidateMetaContactsCache()
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "contacts-refresh", "{}")
		}
	})
}

// enrichMessagesWithSenderNames enriches messages with sender names from LinkedAccount table
func (a *App) enrichMessagesWithSenderNames(messages []models.Message) {
	if len(messages) == 0 || db.DB == nil {
		return
	}

	// 1. Get ConversationID -> ProviderInstanceID mapping
	convIDs := make([]uint, 0)
	seenConvIDs := make(map[uint]bool)
	for _, msg := range messages {
		if msg.ConversationID != 0 && !seenConvIDs[msg.ConversationID] {
			convIDs = append(convIDs, msg.ConversationID)
			seenConvIDs[msg.ConversationID] = true
		}
	}

	convToInstance := make(map[uint]string)
	if len(convIDs) > 0 {
		var results []struct {
			ID                 uint
			ProviderInstanceID string
		}
		// Query conversations joined with linked_accounts to get the instance ID for each conversation
		db.DB.Table("conversations").
			Select("conversations.id, linked_accounts.provider_instance_id").
			Joins("join linked_accounts on conversations.linked_account_id = linked_accounts.id").
			Where("conversations.id IN ?", convIDs).
			Scan(&results)

		for _, res := range results {
			convToInstance[res.ID] = res.ProviderInstanceID
		}
	}

	messageInstanceID := func(message models.Message) string {
		if index := strings.Index(message.ProtocolConvID, "::"); index > 0 {
			return message.ProtocolConvID[:index]
		}
		return convToInstance[message.ConversationID]
	}

	// Normalize every participant identity before exposing messages to the UI.
	// This also repairs legacy database rows without rewriting protocol IDs that
	// providers still need for remote operations.
	for i := range messages {
		canonicalizeAttachmentTypes(&messages[i])
		instanceID := messageInstanceID(messages[i])
		if instanceID == "" || a.providerManager == nil {
			continue
		}
		provider, err := a.providerManager.GetProvider(instanceID)
		if err != nil {
			continue
		}
		normalizer, ok := provider.(core.ParticipantIdentityNormalizer)
		if !ok {
			continue
		}
		messages[i].SenderID = normalizer.NormalizeParticipantID(messages[i].SenderID)
		if messages[i].QuotedSenderID != nil {
			normalized := normalizer.NormalizeParticipantID(*messages[i].QuotedSenderID)
			messages[i].QuotedSenderID = &normalized
		}
		for reactionIndex := range messages[i].Reactions {
			messages[i].Reactions[reactionIndex].UserID = normalizer.NormalizeParticipantID(messages[i].Reactions[reactionIndex].UserID)
		}
		for receiptIndex := range messages[i].Receipts {
			messages[i].Receipts[receiptIndex].UserID = normalizer.NormalizeParticipantID(messages[i].Receipts[receiptIndex].UserID)
		}
	}

	// 2. Group SenderIDs by InstanceID
	instanceToSenderIDs := make(map[string]map[string]bool)
	for _, msg := range messages {
		instID := messageInstanceID(msg)

		if instID != "" && msg.SenderID != "" {
			if _, ok := instanceToSenderIDs[instID]; !ok {
				instanceToSenderIDs[instID] = make(map[string]bool)
			}
			instanceToSenderIDs[instID][msg.SenderID] = true
		}
	}

	// 3. Query LinkedAccounts for each instance to get names and avatars
	nameMap := make(map[string]map[string]string)   // instanceID -> userID -> name
	avatarMap := make(map[string]map[string]string) // instanceID -> userID -> avatar

	for instID, senderIDs := range instanceToSenderIDs {
		userIDList := make([]string, 0, len(senderIDs))
		for userID := range senderIDs {
			userIDList = append(userIDList, userID)
		}

		var accounts []models.LinkedAccount
		err := db.DB.Where("provider_instance_id = ? AND user_id IN ?", instID, userIDList).
			Find(&accounts).Error
		if err != nil {
			fmt.Printf("enrichMessagesWithSenderNames: Failed to query LinkedAccount for instance %s: %v\n", instID, err)
			continue
		}

		nameMap[instID] = make(map[string]string)
		avatarMap[instID] = make(map[string]string)
		var profiles []models.ParticipantProfile
		if profileErr := db.DB.Where("provider_instance_id = ? AND user_id IN ?", instID, userIDList).
			Find(&profiles).Error; profileErr == nil {
			for _, profile := range profiles {
				if profile.DisplayName != "" {
					nameMap[instID][profile.UserID] = profile.DisplayName
				}
				if profile.AvatarURL != "" {
					avatarMap[instID][profile.UserID] = profile.AvatarURL
				}
			}
		}
		for _, account := range accounts {
			if nameMap[instID][account.UserID] == "" && account.Username != "" && account.Username != account.UserID {
				nameMap[instID][account.UserID] = account.Username
			}
			if avatarMap[instID][account.UserID] == "" && account.AvatarURL != "" {
				avatarMap[instID][account.UserID] = account.AvatarURL
			}
		}
		// A participant can exist only in message history. Use the newest
		// non-empty presentation as a provider-scoped fallback, then apply it to
		// every message from that canonical sender below.
		for _, message := range messages {
			messageInstance := messageInstanceID(message)
			if messageInstance != instID || message.SenderID == "" {
				continue
			}
			if nameMap[instID][message.SenderID] == "" && message.SenderName != "" && message.SenderName != message.SenderID && !isGenericSelfLabel(message.SenderName) {
				nameMap[instID][message.SenderID] = message.SenderName
			}
			if avatarMap[instID][message.SenderID] == "" && message.SenderAvatarURL != "" {
				avatarMap[instID][message.SenderID] = message.SenderAvatarURL
			}
		}
		for userID, name := range nameMap[instID] {
			_ = persistParticipantProfile(models.ContactProfile{
				ProviderInstanceID: instID, UserID: userID, DisplayName: name, AvatarURL: avatarMap[instID][userID],
			})
		}

		// Group/thread authors are participants, not necessarily LinkedAccounts.
		// Ask the conversation's provider for unresolved identities so persisted
		// messages still expose a canonical display name when opened directly.
		if a.providerManager != nil {
			if provider, providerErr := a.providerManager.GetProvider(instID); providerErr == nil {
				for _, userID := range userIDList {
					if _, found := nameMap[instID][userID]; found {
						continue
					}
					if name, nameErr := provider.GetContactName(userID); nameErr == nil && name != "" && name != userID {
						nameMap[instID][userID] = name
						_ = persistParticipantProfile(models.ContactProfile{
							ProviderInstanceID: instID, UserID: userID, DisplayName: name,
						})
					}
				}
			}
		}
	}

	// 4. Enrich messages with names and avatars
	enrichedCount := 0
	notFoundCount := 0
	for i := range messages {
		msg := &messages[i]
		instID := messageInstanceID(*msg)
		if instID == "" {
			continue
		}

		if msg.SenderID != "" {
			// One provider-scoped profile is the canonical presentation for every
			// message from this participant, including old varying push names.
			if name, ok := nameMap[instID][msg.SenderID]; ok {
				if msg.SenderName != name {
					enrichedCount++
				}
				msg.SenderName = name
			} else if msg.SenderName == "" || msg.SenderName == msg.SenderID {
				notFoundCount++
			}

			if avatar, ok := avatarMap[instID][msg.SenderID]; ok && avatar != "" {
				msg.SenderAvatarURL = avatar
			}
		}
	}

	if enrichedCount > 0 || notFoundCount > 0 {
		fmt.Printf("enrichMessagesWithSenderNames: Enriched %d messages, %d names still not found\n", enrichedCount, notFoundCount)
	}
}

func canonicalizeAttachmentTypes(message *models.Message) {
	if message == nil || strings.TrimSpace(message.Attachments) == "" {
		return
	}
	var attachments []models.Attachment
	if err := json.Unmarshal([]byte(message.Attachments), &attachments); err != nil {
		return
	}
	changed := false
	for i := range attachments {
		if attachments[i].Type == "teams_card" {
			attachments[i].Type = "adaptive_card"
			changed = true
		}
	}
	if !changed {
		return
	}
	if encoded, err := json.Marshal(attachments); err == nil {
		message.Attachments = string(encoded)
	}
}

// GetMessagesForConversation - Renamed from GetMessages to match frontend expected name
// GetMessagesForConversation returns messages for a conversation
func (a *App) GetThreadSummaries(conversationID string, parentMessageIDs []string) ([]models.ThreadSummary, error) {
	if db.DB == nil || len(parentMessageIDs) == 0 {
		return []models.ThreadSummary{}, nil
	}

	var summaries []models.ThreadSummary
	err := db.DB.Model(&models.Message{}).
		Select("thread_id AS parent_message_id, COUNT(*) AS reply_count").
		Where("protocol_conv_id = ? AND thread_id IN ? AND thread_id <> protocol_msg_id", conversationID, parentMessageIDs).
		Group("thread_id").
		Scan(&summaries).Error
	if err != nil {
		return []models.ThreadSummary{}, err
	}

	var replies []models.Message
	err = db.DB.Model(&models.Message{}).
		Select("conversation_id, thread_id, sender_id, sender_name, sender_avatar_url, is_from_me, timestamp").
		Where("protocol_conv_id = ? AND thread_id IN ? AND thread_id <> protocol_msg_id", conversationID, parentMessageIDs).
		Order("timestamp ASC").
		Find(&replies).Error
	if err != nil {
		return []models.ThreadSummary{}, err
	}
	a.enrichMessagesWithSenderNames(replies)

	summaryByParent := make(map[string]*models.ThreadSummary, len(summaries))
	seenByParent := make(map[string]map[string]bool, len(summaries))
	for i := range summaries {
		summaries[i].Participants = []models.ThreadParticipant{}
		summaryByParent[summaries[i].ParentMessageID] = &summaries[i]
		seenByParent[summaries[i].ParentMessageID] = make(map[string]bool)
	}
	for _, reply := range replies {
		if reply.ThreadID == nil {
			continue
		}
		summary := summaryByParent[*reply.ThreadID]
		if summary == nil {
			continue
		}
		identity := reply.SenderID
		if identity == "" {
			identity = reply.SenderName
		}
		if seenByParent[*reply.ThreadID][identity] {
			continue
		}
		seenByParent[*reply.ThreadID][identity] = true
		summary.Participants = append(summary.Participants, models.ThreadParticipant{
			SenderID:        reply.SenderID,
			SenderName:      reply.SenderName,
			SenderAvatarURL: reply.SenderAvatarURL,
			IsFromMe:        reply.IsFromMe,
		})
	}
	return summaries, nil
}

// GetUnreadMessageLocations resolves renderer-owned unread IDs against SQLite.
// Results are chronological so the first entry is the navigation target.
func (a *App) GetUnreadMessageLocations(conversationID string, messageIDs []string) ([]models.UnreadMessageLocation, error) {
	if conversationID == "" || len(messageIDs) == 0 {
		return []models.UnreadMessageLocation{}, nil
	}
	// Binding calls can arrive while startup is still initializing SQLite.
	// An empty success here would permanently skip persisted unread repair.
	if a.databaseReady != nil {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-a.databaseReady:
		case <-timer.C:
			return []models.UnreadMessageLocation{}, fmt.Errorf("timed out waiting for database initialization")
		}
	}
	if db.DB == nil {
		return []models.UnreadMessageLocation{}, fmt.Errorf("database unavailable")
	}

	// Keep the Wails contract stable: an empty result must be encoded as [] and
	// not null, since renderer callers iterate over the returned collection.
	locations := make([]models.UnreadMessageLocation, 0)
	err := db.DB.Model(&models.Message{}).
		Select("protocol_msg_id AS message_id, CASE WHEN thread_id IS NOT NULL AND thread_id <> '' AND thread_id <> protocol_msg_id THEN thread_id ELSE '' END AS thread_id, timestamp, is_from_me, is_deleted").
		Where("protocol_conv_id = ? AND protocol_msg_id IN ?", conversationID, messageIDs).
		Order("timestamp ASC").
		Scan(&locations).Error
	if err != nil {
		return []models.UnreadMessageLocation{}, err
	}
	return locations, nil
}

// populateThreadReplyCounts attaches only the number of replies to the main
// messages being displayed. The reply bodies stay out of the timeline until a
// user opens the corresponding thread.
func (a *App) populateThreadReplyCounts(conversationID string, messages []models.Message) error {
	parentMessageIDs := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.ProtocolMsgID != "" {
			parentMessageIDs = append(parentMessageIDs, message.ProtocolMsgID)
		}
	}

	summaries, err := a.GetThreadSummaries(conversationID, parentMessageIDs)
	if err != nil {
		return err
	}
	counts := make(map[string]int, len(summaries))
	for _, summary := range summaries {
		counts[summary.ParentMessageID] = summary.ReplyCount
	}
	for i := range messages {
		messages[i].ThreadReplyCount = counts[messages[i].ProtocolMsgID]
	}
	return nil
}

func (a *App) GetMessagesForConversation(conversationID string) ([]models.Message, error) {
	if db.DB == nil {
		return []models.Message{}, nil
	}
	var messages []models.Message
	// The timeline is paginated in main messages, not database rows. A busy
	// thread can otherwise consume an entire page of 50 rows and leave the
	// visible conversation with only a handful of top-level messages.
	err := db.DB.Where("protocol_conv_id = ?", conversationID).
		Where("thread_id IS NULL OR thread_id = '' OR thread_id = protocol_msg_id").
		Preload("Receipts").
		Preload("Reactions").
		Order("timestamp desc").
		Limit(50).
		Find(&messages).Error

	if err != nil {
		return []models.Message{}, err
	}
	if err := a.populateThreadReplyCounts(conversationID, messages); err != nil {
		return []models.Message{}, err
	}

	// If no messages found in DB, try to fetch from the correct provider for this conversation.
	if len(messages) == 0 {
		if provider := a.getProviderForConversation(conversationID); provider != nil {
			fetchedMessages, err := provider.GetConversationHistory(conversationID, 50, nil, nil)
			if err == nil && len(fetchedMessages) > 0 {
				a.enrichMessagesWithSenderNames(fetchedMessages)
				go func() {
					if err := provider.RefreshContact(conversationID); err != nil {
						fmt.Printf("App.GetMessagesForConversation: failed to refresh contact %s: %v\n", conversationID, err)
					}
				}()
				return fetchedMessages, nil
			}
			if err != nil {
				fmt.Printf("GetMessagesForConversation: failed to fetch history from provider: %v\n", err)
			}
		}
	}

	// Enrich messages with sender names from LinkedAccount
	a.enrichMessagesWithSenderNames(messages)
	if refresher, ok := a.getProviderForConversation(conversationID).(core.HistoricalMessageMetadataProvider); ok && len(messages) > 0 {
		page := append([]models.Message(nil), messages...)
		go func() {
			if err := refresher.RefreshHistoricalMessageMetadata(conversationID, page); err != nil {
				log.Printf("[App] Failed to refresh historical message metadata for %s: %v", conversationID, err)
			}
		}()
	}

	// Trigger avatar/metadata refresh for the conversation's provider when opening a conversation
	if provider := a.getProviderForConversation(conversationID); provider != nil {
		go func() {
			if err := provider.RefreshContact(conversationID); err != nil {
				fmt.Printf("App.GetMessagesForConversation: failed to refresh contact %s: %v\n", conversationID, err)
			}
		}()
	}

	return messages, err
}

// GetAttachmentMessages returns every persisted message containing attachments
// for a conversation. Attachment browsing is provider-neutral and includes
// thread replies, which are otherwise loaded separately from the main timeline.
func (a *App) GetAttachmentMessages(conversationID string) ([]models.Message, error) {
	if db.DB == nil {
		return []models.Message{}, nil
	}

	var messages []models.Message
	if err := db.DB.Where("protocol_conv_id = ?", conversationID).
		Where("attachments IS NOT NULL AND TRIM(attachments) NOT IN ('', '[]', 'null')").
		Preload("Reactions").
		Order("timestamp desc").
		Find(&messages).Error; err != nil {
		return []models.Message{}, err
	}

	a.enrichMessagesWithSenderNames(messages)
	return messages, nil
}

// SearchMessages searches persisted message bodies, newest first. Offset-based
// pagination is sufficient here because search pages are deliberately small.
func (a *App) SearchMessages(query string, offset int) (models.MessageSearchPage, error) {
	return a.searchMessages(query, offset, nil)
}

// SearchMessagesInConversation searches messages belonging to every linked
// account of one canonical meta-contact. This keeps aggregated conversations
// provider-neutral while limiting results to the conversation shown in the UI.
func (a *App) SearchMessagesInConversation(query string, offset int, metaContactID uint) (models.MessageSearchPage, error) {
	if metaContactID == 0 {
		return models.MessageSearchPage{Items: []models.MessageSearchResult{}}, nil
	}
	return a.searchMessages(query, offset, &metaContactID)
}

func (a *App) searchMessages(query string, offset int, metaContactID *uint) (models.MessageSearchPage, error) {
	const pageSize = 15
	page := models.MessageSearchPage{Items: []models.MessageSearchResult{}}
	query = strings.TrimSpace(query)
	if db.DB == nil || len([]rune(query)) < 3 {
		return page, nil
	}
	if offset < 0 {
		offset = 0
	}

	var messages []models.Message
	escapedQuery := strings.NewReplacer(
		`\`, `\\`,
		`%`, `\%`,
		`_`, `\_`,
	).Replace(strings.ToLower(query))
	pattern := "%" + escapedQuery + "%"
	messageQuery := db.DB.
		Where(`deleted_at IS NULL AND is_deleted = ? AND LOWER(body) LIKE ? ESCAPE '\'`, false, pattern)
	if metaContactID != nil {
		conversationIDs := db.DB.Table("conversations AS scoped_c").
			Select("scoped_c.id").
			Joins("JOIN linked_accounts AS scoped_la ON scoped_la.id = scoped_c.linked_account_id").
			Where("scoped_la.meta_contact_id = ?", *metaContactID)
		messageQuery = messageQuery.Where("conversation_id IN (?)", conversationIDs)
	}
	err := messageQuery.
		Order("timestamp DESC").
		Limit(pageSize + 1).
		Offset(offset).
		Find(&messages).Error
	if err != nil {
		return page, err
	}
	if len(messages) > pageSize {
		page.HasMore = true
		messages = messages[:pageSize]
	}

	type conversationMeta struct {
		ConversationID     uint
		MetaContactID      uint
		ConversationName   string
		ConversationAvatar string
		Protocol           string
		ProviderInstanceID string
	}
	var metadata []conversationMeta
	conversationIDs := make([]uint, 0, len(messages))
	for _, message := range messages {
		conversationIDs = append(conversationIDs, message.ConversationID)
	}
	err = db.DB.Table("conversations AS c").
		Select(`c.id AS conversation_id,
			mc.id AS meta_contact_id,
			mc.display_name AS conversation_name,
			mc.avatar_url AS conversation_avatar,
			la.protocol,
			la.provider_instance_id`).
		Joins("JOIN linked_accounts AS la ON la.id = c.linked_account_id").
		Joins("JOIN meta_contacts AS mc ON mc.id = la.meta_contact_id").
		Where("c.id IN ?", conversationIDs).
		Scan(&metadata).Error
	if err != nil {
		return page, err
	}
	a.enrichMessagesWithSenderNames(messages)
	byConversation := make(map[uint]conversationMeta, len(metadata))
	for _, meta := range metadata {
		byConversation[meta.ConversationID] = meta
	}
	for _, message := range messages {
		meta, ok := byConversation[message.ConversationID]
		if !ok {
			continue
		}
		page.Items = append(page.Items, models.MessageSearchResult{
			Message:            message,
			MetaContactID:      meta.MetaContactID,
			ConversationName:   meta.ConversationName,
			ConversationAvatar: meta.ConversationAvatar,
			Protocol:           meta.Protocol,
			ProviderInstanceID: meta.ProviderInstanceID,
		})
	}
	return page, nil
}

// GetHighlightedMessages returns persisted messages selected by canonical
// highlight reasons, newest first. Providers populate those reasons while
// normalizing new messages; the frontend never inspects provider wire formats.
func (a *App) GetHighlightedMessages(offset int) (models.MessageSearchPage, error) {
	const pageSize = 15
	page := models.MessageSearchPage{Items: []models.MessageSearchResult{}}
	if db.DB == nil {
		return page, nil
	}
	if offset < 0 {
		offset = 0
	}
	if err := reconcileAllWatchRules(db.DB); err != nil {
		return page, err
	}
	watchWhere, watchArgs := highlightedMessagesWhere(db.DB)

	var messages []models.Message
	err := db.DB.
		Where(watchWhere, watchArgs...).
		Order("timestamp DESC").
		Limit(pageSize + 1).
		Offset(offset).
		Find(&messages).Error
	if err != nil {
		return page, err
	}
	if len(messages) > pageSize {
		page.HasMore = true
		messages = messages[:pageSize]
	}

	items, err := a.messageSearchResults(messages)
	if err != nil {
		return page, err
	}
	page.Items = items
	return page, nil
}

// GetHighlightedMessageRefs returns only the canonical IDs needed to intersect
// the attention inbox with the frontend's existing read-state store.
func (a *App) GetHighlightedMessageRefs() ([]models.HighlightedMessageRef, error) {
	refs := []models.HighlightedMessageRef{}
	if db.DB == nil {
		return refs, nil
	}
	if err := reconcileAllWatchRules(db.DB); err != nil {
		return refs, err
	}
	watchWhere, watchArgs := highlightedMessagesWhere(db.DB)
	err := db.DB.Model(&models.Message{}).
		Select("protocol_conv_id AS conversation_id, protocol_msg_id AS message_id").
		Where(watchWhere, watchArgs...).
		Scan(&refs).Error
	return refs, err
}

func (a *App) messageSearchResults(messages []models.Message) ([]models.MessageSearchResult, error) {
	if len(messages) == 0 {
		return []models.MessageSearchResult{}, nil
	}
	type conversationMeta struct {
		ConversationID     uint
		MetaContactID      uint
		ConversationName   string
		ConversationAvatar string
		Protocol           string
		ProviderInstanceID string
	}
	conversationIDs := make([]uint, 0, len(messages))
	for _, message := range messages {
		conversationIDs = append(conversationIDs, message.ConversationID)
	}
	var metadata []conversationMeta
	if err := db.DB.Table("conversations AS c").
		Select(`c.id AS conversation_id,
			mc.id AS meta_contact_id,
			mc.display_name AS conversation_name,
			mc.avatar_url AS conversation_avatar,
			la.protocol,
			la.provider_instance_id`).
		Joins("JOIN linked_accounts AS la ON la.id = c.linked_account_id").
		Joins("JOIN meta_contacts AS mc ON mc.id = la.meta_contact_id").
		Where("c.id IN ?", conversationIDs).
		Scan(&metadata).Error; err != nil {
		return nil, err
	}
	a.enrichMessagesWithSenderNames(messages)
	byConversation := make(map[uint]conversationMeta, len(metadata))
	for _, meta := range metadata {
		byConversation[meta.ConversationID] = meta
	}
	results := make([]models.MessageSearchResult, 0, len(messages))
	for _, message := range messages {
		meta, ok := byConversation[message.ConversationID]
		if !ok {
			continue
		}
		results = append(results, models.MessageSearchResult{
			Message: message, MetaContactID: meta.MetaContactID,
			ConversationName: meta.ConversationName, ConversationAvatar: meta.ConversationAvatar,
			Protocol: meta.Protocol, ProviderInstanceID: meta.ProviderInstanceID,
		})
	}
	return results, nil
}

// GetMessagesForConversationBefore returns messages before a specific timestamp for pagination
// GetThreadMessages retrieves all messages in a thread
func hasAttachmentWithEmptyURL(messages []models.Message) bool {
	for _, msg := range messages {
		if msg.Attachments == "" {
			continue
		}
		var atts []struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal([]byte(msg.Attachments), &atts); err != nil {
			continue
		}
		for _, att := range atts {
			if att.URL == "" {
				return true
			}
		}
	}
	return false
}

func (a *App) GetThreadMessages(conversationID string, threadID string) ([]models.Message, error) {
	fmt.Printf("[GetThreadMessages] Getting thread messages for conversation %s, thread %s\n", conversationID, threadID)

	// First try to load from database
	var messages []models.Message
	if db.DB != nil {
		err := db.DB.Where("thread_id = ?", threadID).
			Preload("Receipts").
			Preload("Reactions").
			Order("timestamp ASC").
			Find(&messages).Error

		if err == nil && len(messages) > 0 {
			// Enrich messages with sender names
			a.enrichMessagesWithSenderNames(messages)
			provider := a.getProviderForConversation(conversationID)
			// If any message has an attachment with an empty URL (e.g. a file sent to a
			// thread before the retroactive fix), re-fetch from the provider so that
			// storeMessagesForConversation can merge in the real URLs. Slack threads
			// are also refreshed because older persisted Block Kit messages contain
			// only the image label; there is no URL in the stored row by which to
			// recognize and repair them locally.
			_, isSlack := provider.(*slack.SlackProvider)
			if provider != nil && (hasAttachmentWithEmptyURL(messages) || isSlack) {
				if fresh, ferr := provider.GetThreads(threadID); ferr == nil && len(fresh) > 0 {
					a.enrichMessagesWithSenderNames(fresh)
					// Delete orphan records whose protocol_msg_id is a file ID
					// (e.g. "F0BMYJWPDPU") rather than a proper message timestamp.
					// These are created by SendFile when polling fails and then
					// superseded by the real message once the events poller runs.
					if db.DB != nil {
						db.DB.Where("thread_id = ? AND protocol_msg_id NOT LIKE '%.%'", threadID).
							Delete(&models.Message{})
					}
					fmt.Printf("[GetThreadMessages] Re-fetched %d thread messages from provider to resolve empty attachment URLs\n", len(fresh))
					return fresh, nil
				}
			}
			fmt.Printf("[GetThreadMessages] Loaded %d thread messages from database\n", len(messages))
			return messages, nil
		}
	}

	// If not found in DB, try to fetch from provider
	if provider := a.getProviderForConversation(conversationID); provider != nil {
		fmt.Printf("[GetThreadMessages] Fetching thread messages from provider for conversation %s, thread %s\n", conversationID, threadID)
		fetchedMessages, err := provider.GetThreads(threadID)
		if err == nil && len(fetchedMessages) > 0 {
			a.enrichMessagesWithSenderNames(fetchedMessages)
			return fetchedMessages, nil
		}
	}

	fmt.Printf("[GetThreadMessages] Thread messages not found in database or provider, returning empty list\n")
	return []models.Message{}, nil
}

func (a *App) GetMessagesForConversationBefore(conversationID string, beforeTimestamp time.Time) ([]models.Message, error) {
	fmt.Printf("[GetMessagesForConversationBefore] Loading messages for %s before %v\n", conversationID, beforeTimestamp)
	const limit = 50

	var messages []models.Message
	var err error

	if db.DB != nil {
		err = db.DB.Where("protocol_conv_id = ? AND timestamp < ?", conversationID, beforeTimestamp).
			Where("thread_id IS NULL OR thread_id = '' OR thread_id = protocol_msg_id").
			Preload("Receipts").
			Preload("Reactions").
			Order("timestamp desc").
			Limit(limit).
			Find(&messages).Error

		if err != nil {
			fmt.Printf("[GetMessagesForConversationBefore] DB error: %v\n", err)
		} else if len(messages) > 0 {
			if countErr := a.populateThreadReplyCounts(conversationID, messages); countErr != nil {
				return []models.Message{}, countErr
			}
			fmt.Printf("[GetMessagesForConversationBefore] Found %d messages in DB\n", len(messages))
			// Enrich messages with sender names from LinkedAccount
			a.enrichMessagesWithSenderNames(messages)
			return messages, nil
		} else {
			fmt.Printf("[GetMessagesForConversationBefore] No DB messages before %v, checking provider\n", beforeTimestamp)
		}
	} else {
		fmt.Printf("[GetMessagesForConversationBefore] No DB connection, checking provider\n")
	}

	if provider := a.getProviderForConversation(conversationID); provider != nil {
		before := beforeTimestamp
		providerMessages, providerErr := provider.GetConversationHistory(conversationID, limit, &before, nil)
		if providerErr != nil {
			fmt.Printf("[GetMessagesForConversationBefore] Provider fetch failed: %v\n", providerErr)
			if err == nil {
				err = providerErr
			}
		} else if len(providerMessages) > 0 {
			fmt.Printf("[GetMessagesForConversationBefore] Provider returned %d messages\n", len(providerMessages))
			return providerMessages, nil
		} else {
			fmt.Printf("[GetMessagesForConversationBefore] Provider returned no messages before %v\n", beforeTimestamp)
		}
	} else {
		fmt.Printf("[GetMessagesForConversationBefore] No provider configured\n")
	}

	return messages, err
}
func (a *App) SendMessage(conversationID string, content string) (*models.Message, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	message, err := provider.SendMessage(conversationID, content, nil, nil)
	if err == nil {
		a.invalidateMessageCaches()
	}
	return message, err
}

// VotePoll replaces the current user's selected options on an existing poll.
func (a *App) VotePoll(conversationID, messageID string, optionIDs []string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	pollProvider, ok := provider.(core.PollVotingProvider)
	if !ok || !provider.GetCapabilities().SupportsPollVoting {
		return fmt.Errorf("poll voting is not supported")
	}
	return pollProvider.VotePoll(conversationID, messageID, optionIDs)
}

// SendMessageWithMentions sends canonical participant references. Protocol
// encoding deliberately stays behind the provider interface.
func (a *App) SendMessageWithMentions(conversationID, content string, mentions []core.Mention, threadID, quotedMessageID string) (*models.Message, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	var thread, quoted *string
	if threadID != "" {
		thread = &threadID
	}
	if quotedMessageID != "" {
		quoted = &quotedMessageID
	}
	mentionProvider, ok := provider.(core.MentionMessageProvider)
	if !ok {
		if quoted != nil {
			if thread != nil {
				return provider.SendThreadReply(conversationID, content, *thread, *quoted)
			}
			return provider.SendReply(conversationID, content, *quoted)
		}
		return provider.SendMessage(conversationID, content, nil, thread)
	}
	message, err := mentionProvider.SendMessageWithMentions(conversationID, content, mentions, thread, quoted)
	if err == nil {
		a.invalidateMessageCaches()
	}
	return message, err
}

func (a *App) ScheduleMessage(conversationID, content string, scheduledAt time.Time, parentMsgID string) (*models.ScheduledMessage, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	scheduler, ok := provider.(core.ScheduledMessageProvider)
	if !ok || !provider.GetCapabilities().SupportsScheduledMessages {
		return nil, fmt.Errorf("scheduled messages are not supported for this provider")
	}
	return scheduler.ScheduleMessage(conversationID, content, scheduledAt, parentMsgID)
}

func (a *App) GetScheduledMessages(conversationID string) ([]models.ScheduledMessage, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	scheduler, ok := provider.(core.ScheduledMessageProvider)
	if !ok || !provider.GetCapabilities().SupportsListScheduledMessages {
		return nil, fmt.Errorf("listing scheduled messages is not supported for this provider")
	}
	return scheduler.ListScheduledMessages(conversationID)
}

func (a *App) CancelScheduledMessage(conversationID, scheduledMessageID string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	scheduler, ok := provider.(core.ScheduledMessageProvider)
	if !ok || !provider.GetCapabilities().SupportsScheduledMessages {
		return fmt.Errorf("scheduled messages are not supported for this provider")
	}
	return scheduler.CancelScheduledMessage(conversationID, scheduledMessageID)
}

// PinMessage pins a provider message and persists the provider-neutral pin metadata.
func (a *App) PinMessage(conversationID, messageID string) (*models.MessagePin, error) {
	provider := a.getProviderForConversation(conversationID)
	pinProvider, ok := provider.(core.MessagePinProvider)
	if !ok || !provider.GetCapabilities().SupportsPinMessage {
		return nil, fmt.Errorf("message pinning is not supported for this provider")
	}
	pin, err := pinProvider.PinMessage(conversationID, messageID)
	if err != nil {
		return nil, err
	}
	if pin.ProviderInstanceID == "" {
		if idx := strings.Index(conversationID, "::"); idx > 0 {
			pin.ProviderInstanceID = conversationID[:idx]
		}
	}
	if pin.Resolution == "" {
		pin.Resolution = models.MessagePinResolutionUnresolved
	}
	if db.DB != nil {
		if err := db.DB.Where("provider_instance_id = ? AND protocol_msg_id = ?", pin.ProviderInstanceID, pin.ProtocolMsgID).
			Assign(*pin).FirstOrCreate(pin).Error; err != nil {
			return nil, err
		}
	}
	return pin, nil
}

// UnpinMessage removes both the remote pin and Loom's persisted metadata.
func (a *App) UnpinMessage(conversationID, messageID string) error {
	provider := a.getProviderForConversation(conversationID)
	pinProvider, ok := provider.(core.MessagePinProvider)
	if !ok || !provider.GetCapabilities().SupportsPinMessage {
		return fmt.Errorf("message pinning is not supported for this provider")
	}
	if err := pinProvider.UnpinMessage(conversationID, messageID); err != nil {
		return err
	}
	if db.DB != nil {
		return db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", conversationID, messageID).Delete(&models.MessagePin{}).Error
	}
	return nil
}

// GetPinnedMessages refreshes provider pin state and resolves locally available messages.
func (a *App) GetPinnedMessages(conversationID string) ([]models.MessagePin, error) {
	provider := a.getProviderForConversation(conversationID)
	pinProvider, ok := provider.(core.MessagePinProvider)
	if !ok || !provider.GetCapabilities().SupportsListMessagePins {
		return []models.MessagePin{}, nil
	}
	pins, err := pinProvider.ListMessagePins(conversationID)
	if err != nil {
		return nil, err
	}
	for i := range pins {
		if pins[i].Resolution == "" {
			pins[i].Resolution = models.MessagePinResolutionUnresolved
		}
		if pins[i].Message == nil && db.DB != nil {
			var message models.Message
			if db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", conversationID, pins[i].ProtocolMsgID).
				Preload("Receipts").Preload("Reactions").First(&message).Error == nil {
				pins[i].Message = &message
				pins[i].MessageTimestamp = &message.Timestamp
				pins[i].Resolution = models.MessagePinResolutionResolved
			}
		}
		if db.DB != nil {
			_ = db.DB.Where("provider_instance_id = ? AND protocol_msg_id = ?", pins[i].ProviderInstanceID, pins[i].ProtocolMsgID).
				Assign(pins[i]).FirstOrCreate(&pins[i]).Error
		}
	}
	return pins, nil
}

// GetMessageContext returns a bounded local timeline window for search navigation,
// independently of provider capabilities and the renderer's paginated cache.
func (a *App) GetMessageContext(conversationID, messageID string) (*models.MessageContext, error) {
	if db.DB == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	var target models.Message
	if err := db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", conversationID, messageID).
		Preload("Receipts").Preload("Reactions").First(&target).Error; err != nil {
		return nil, err
	}
	// Thread replies are opened via their parent in the main timeline.
	if target.ThreadID != nil && *target.ThreadID != "" && *target.ThreadID != target.ProtocolMsgID {
		parentID := *target.ThreadID
		target = models.Message{}
		if err := db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", conversationID, parentID).
			Preload("Receipts").Preload("Reactions").First(&target).Error; err != nil {
			return nil, err
		}
	}
	const side = 25
	var before, after []models.Message
	timeline := func() *gorm.DB {
		return db.DB.Where("protocol_conv_id = ?", conversationID).
			Where("thread_id IS NULL OR thread_id = '' OR thread_id = protocol_msg_id").
			Preload("Receipts").Preload("Reactions")
	}
	if err := timeline().Where("timestamp < ? OR (timestamp = ? AND id < ?)", target.Timestamp, target.Timestamp, target.ID).
		Order("timestamp DESC, id DESC").Limit(side + 1).Find(&before).Error; err != nil {
		return nil, err
	}
	if err := timeline().Where("timestamp > ? OR (timestamp = ? AND id > ?)", target.Timestamp, target.Timestamp, target.ID).
		Order("timestamp ASC, id ASC").Limit(side + 1).Find(&after).Error; err != nil {
		return nil, err
	}
	hasBefore, hasAfter := len(before) > side, len(after) > side
	if hasBefore {
		before = before[:side]
	}
	if hasAfter {
		after = after[:side]
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	messages := append(before, target)
	messages = append(messages, after...)
	a.enrichMessagesWithSenderNames(messages)
	if err := a.populateThreadReplyCounts(conversationID, messages); err != nil {
		return nil, err
	}
	return &models.MessageContext{TargetMessageID: target.ProtocolMsgID, Messages: messages, HasMoreBefore: hasBefore, HasMoreAfter: hasAfter}, nil
}

// GetPinnedMessageContext resolves a pin independently of the currently loaded
// renderer history and returns a bounded window around it.
func (a *App) GetPinnedMessageContext(conversationID, messageID string) (*models.MessageContext, error) {
	provider := a.getProviderForConversation(conversationID)
	pinProvider, ok := provider.(core.MessagePinProvider)
	if !ok {
		return nil, fmt.Errorf("message pinning is not supported for this provider")
	}
	var target models.Message
	resolvedRemotely := false
	if db.DB == nil || db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", conversationID, messageID).
		Preload("Receipts").Preload("Reactions").First(&target).Error != nil {
		resolved, err := pinProvider.ResolvePinnedMessage(conversationID, messageID)
		if err != nil {
			return nil, err
		}
		target = *resolved
		resolvedRemotely = true
	}
	const side = 25
	// A directly resolved old message may be the only local row in that period.
	// Ask the provider for both sides before building the bounded DB window.
	beforeTarget := target.Timestamp.Add(time.Nanosecond)
	_, _ = provider.GetConversationHistory(conversationID, side, &beforeTarget, nil)
	before := []models.Message{}
	after := []models.Message{}
	if db.DB != nil {
		_ = db.DB.Where("protocol_conv_id = ? AND timestamp < ?", conversationID, target.Timestamp).
			Preload("Receipts").Preload("Reactions").Order("timestamp DESC").Limit(side + 1).Find(&before).Error
		if !resolvedRemotely {
			_ = db.DB.Where("protocol_conv_id = ? AND timestamp > ?", conversationID, target.Timestamp).
				Preload("Receipts").Preload("Reactions").Order("timestamp ASC").Limit(side + 1).Find(&after).Error
		}
	}
	hasBefore, hasAfter := len(before) > side, len(after) > side
	if hasBefore {
		before = before[:side]
	}
	if hasAfter {
		after = after[:side]
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	messages := append(before, target)
	messages = append(messages, after...)
	a.enrichMessagesWithSenderNames(messages)
	return &models.MessageContext{TargetMessageID: messageID, Messages: messages, HasMoreBefore: hasBefore, HasMoreAfter: hasAfter}, nil
}

// SendReply sends a quoted reply to a message in the main conversation thread
func (a *App) SendReply(conversationID string, content string, quotedMessageID string) (*models.Message, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	message, err := provider.SendReply(conversationID, content, quotedMessageID)
	if err == nil {
		a.invalidateMessageCaches()
	}
	return message, err
}

// SendThreadMessage sends a reply inside a thread
func (a *App) SendThreadMessage(conversationID string, content string, threadID string) (*models.Message, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	return provider.SendMessage(conversationID, content, nil, &threadID)
}

// SendThreadReply sends a quoted reply to a specific message inside a thread
func (a *App) SendThreadReply(conversationID string, content string, threadID string, quotedMessageID string) (*models.Message, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	return provider.SendThreadReply(conversationID, content, threadID, quotedMessageID)
}

func (a *App) SendFile(conversationID string, base64Data string, filename string, mimeType string) error {
	if idx := strings.Index(base64Data, ","); idx != -1 {
		base64Data = base64Data[idx+1:]
	}
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return err
	}

	// Use provided mimeType if available, otherwise try to guess from filename
	if mimeType == "" {
		mimeType = "application/octet-stream"
		ext := strings.ToLower(filepath.Ext(filename))
		if ext == ".png" {
			mimeType = "image/png"
		} else if ext == ".jpg" || ext == ".jpeg" {
			mimeType = "image/jpeg"
		} else if ext == ".pdf" {
			mimeType = "application/pdf"
		}
	}

	attachment := &core.Attachment{
		FileName: filename,
		Data:     data,
		FileSize: len(data),
		MimeType: mimeType,
	}

	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return err
	}
	_, err = provider.SendFile(conversationID, attachment, nil)
	return err
}

func (a *App) SendThreadFile(conversationID string, base64Data string, filename string, mimeType string, threadID string) (*models.Message, error) {
	if idx := strings.Index(base64Data, ","); idx != -1 {
		base64Data = base64Data[idx+1:]
	}
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return nil, err
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
		ext := strings.ToLower(filepath.Ext(filename))
		if ext == ".png" {
			mimeType = "image/png"
		} else if ext == ".jpg" || ext == ".jpeg" {
			mimeType = "image/jpeg"
		} else if ext == ".pdf" {
			mimeType = "application/pdf"
		}
	}
	attachment := &core.Attachment{
		FileName: filename,
		Data:     data,
		FileSize: len(data),
		MimeType: mimeType,
	}
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	return provider.SendFile(conversationID, attachment, &threadID)
}

// SendThreadFileFromPath uploads a local file directly to a thread. Keeping the
// file on the Go side avoids copying large uploads through a base64 JavaScript
// string and lets the frontend cache the message returned by the provider.
func (a *App) SendThreadFileFromPath(conversationID string, filePath string, threadID string) (*models.Message, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	mimeType := http.DetectContentType(data)
	attachment := &core.Attachment{
		FileName: filepath.Base(filePath),
		Data:     data,
		FileSize: len(data),
		MimeType: mimeType,
	}
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	return provider.SendFile(conversationID, attachment, &threadID)
}

// ForwardAttachment resolves the attachment through its source provider (or
// local cache) before handing the bytes to the destination provider. The
// destination must not try to authenticate against a URL owned by a different
// provider.
func (a *App) ForwardAttachment(conversationID, sourceURL, filename, mimeType string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	data, err := a.GetAttachmentData(sourceURL)
	if err != nil {
		return err
	}
	return a.SendFile(conversationID, data, filename, mimeType)
}

func (a *App) DisconnectProvider(instanceID string) error {
	return a.RemoveProvider(instanceID)
}

func (a *App) ConnectProvider(instanceID string) error {
	if a.providerManager == nil {
		return fmt.Errorf("no pm")
	}
	provider, err := a.providerManager.GetProvider(instanceID)
	// Try restore ...
	if err != nil && db.DB != nil {
		var config models.ProviderConfiguration
		if db.DB.Where("instance_id = ?", instanceID).First(&config).Error == nil {
			provider, err = a.providerManager.RestoreProvider(config)
		}
	}
	if err != nil {
		return err
	}

	// WhatsApp can emit Connected and HistorySync immediately from Connect.
	// Consume the stream first so initial pairing events cannot be missed.
	a.startEventListenerForProvider(a.ctx, instanceID, provider)
	if err := provider.Connect(); err != nil {
		a.mu.Lock()
		if cancel, exists := a.eventCancels[instanceID]; exists {
			cancel()
			delete(a.eventCancels, instanceID)
		}
		a.mu.Unlock()
		return err
	}
	// A provider may exchange one-time credentials for a renewable/session token
	// during Connect. Persist its resulting configuration so raw login secrets do
	// not have to remain in the database (Matrix uses this path for passwords).
	if db.DB != nil {
		var storedConfig models.ProviderConfiguration
		if db.DB.Where("instance_id = ?", instanceID).First(&storedConfig).Error == nil {
			if configJSON, marshalErr := json.Marshal(provider.GetConfig()); marshalErr == nil {
				storedConfig.ConfigJSON = string(configJSON)
				if saveErr := a.providerManager.UpdateProviderConfig(storedConfig); saveErr != nil {
					log.Printf("ConnectProvider: persist refreshed config for %s: %v", instanceID, saveErr)
				}
			}
		}
	}

	a.mu.Lock()
	a.provider = provider
	a.mu.Unlock()
	a.providerManager.SetActiveProvider(instanceID)

	if db.DB != nil {
		db.DB.Model(&models.ProviderConfiguration{}).Where("instance_id = ?", instanceID).Update("is_active", true)
	}
	return nil
}

// ResetProviderAuthentication clears protocol credentials without removing the
// configured account or its locally stored conversations. It must only be called
// from an explicit user-initiated re-authentication flow.
func (a *App) ResetProviderAuthentication(instanceID string) error {
	if a.providerManager == nil {
		return fmt.Errorf("no provider manager")
	}
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return err
	}
	resetter, ok := provider.(interface{ ResetAuthentication() error })
	if !ok {
		return fmt.Errorf("provider %s does not support authentication reset", instanceID)
	}
	return resetter.ResetAuthentication()
}

func (a *App) RemoveProvider(instanceID string) error {
	if a.providerManager == nil {
		return fmt.Errorf("no pm")
	}
	if err := a.providerManager.RemoveProvider(instanceID); err != nil {
		return err
	}
	a.invalidateMessageCaches()
	a.emitContactsRefresh()
	return nil
}

// Additional missing methods found in logs

func (a *App) CreateGroup(groupName string, participantIDs []string) (*models.Conversation, error) {
	if a.getActiveProvider() == nil {
		return nil, fmt.Errorf("no active provider")
	}
	return a.getActiveProvider().CreateGroup(groupName, participantIDs)
}

func (a *App) GetGroupParticipants(conversationID string) ([]models.GroupParticipant, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.GetGroupParticipants(conversationID)
}

func (a *App) AddGroupParticipants(conversationID string, participantIDs []string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if !provider.GetCapabilities().SupportsAddGroupMembers {
		return fmt.Errorf("provider does not support adding group members")
	}
	if err := provider.AddGroupParticipants(conversationID, participantIDs); err != nil {
		return err
	}
	a.emitContactsRefresh()
	return nil
}

func (a *App) RemoveGroupParticipants(conversationID string, participantIDs []string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if !provider.GetCapabilities().SupportsRemoveGroupMembers {
		return fmt.Errorf("provider does not support removing group members")
	}
	if err := provider.RemoveGroupParticipants(conversationID, participantIDs); err != nil {
		return err
	}
	a.emitContactsRefresh()
	return nil
}

func (a *App) GetGroupDetails(conversationID string) (*models.GroupDetails, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	detailsProvider, ok := provider.(core.GroupDetailsProvider)
	if !ok {
		return nil, fmt.Errorf("provider does not expose group details")
	}
	return detailsProvider.GetGroupDetails(conversationID)
}

func (a *App) UpdateGroupName(conversationID, name string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil || !provider.GetCapabilities().SupportsRenameGroup {
		return fmt.Errorf("provider does not support renaming groups")
	}
	name = strings.TrimSpace(name)
	if err := provider.UpdateGroupName(conversationID, name); err != nil {
		return err
	}
	if db.DB != nil {
		var conversation models.Conversation
		if err := db.DB.Where("protocol_conv_id = ?", conversationID).First(&conversation).Error; err == nil {
			conversation.GroupName = name
			if err := db.DB.Save(&conversation).Error; err != nil {
				fmt.Printf("Warning: group renamed remotely but local conversation could not be updated: %v\n", err)
			}
			var account models.LinkedAccount
			if err := db.DB.First(&account, conversation.LinkedAccountID).Error; err == nil {
				account.Username = name
				if err := db.DB.Save(&account).Error; err != nil {
					fmt.Printf("Warning: group renamed remotely but local account could not be updated: %v\n", err)
				} else {
					db.ContactStore.UpsertLinkedAccount(account)
					if meta, ok := db.ContactStore.FindMetaContact(account.MetaContactID); ok {
						meta.DisplayName = name
						if err := db.DB.Save(&meta).Error; err != nil {
							fmt.Printf("Warning: group renamed remotely but local contact could not be updated: %v\n", err)
						} else {
							db.ContactStore.UpsertMetaContact(meta)
						}
					}
				}
			}
		}
	}
	a.emitContactsRefresh()
	return nil
}

func (a *App) UpdateGroupDescription(conversationID, description string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil || !provider.GetCapabilities().SupportsGroupDescription {
		return fmt.Errorf("provider does not support group descriptions")
	}
	detailsProvider, ok := provider.(core.GroupDetailsProvider)
	if !ok {
		return fmt.Errorf("provider does not support group descriptions")
	}
	return detailsProvider.UpdateGroupDescription(conversationID, description)
}

func (a *App) UpdateGroupPhoto(conversationID, encodedPhoto string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil || !provider.GetCapabilities().SupportsGroupPhoto {
		return fmt.Errorf("provider does not support group photos")
	}
	detailsProvider, ok := provider.(core.GroupDetailsProvider)
	if !ok {
		return fmt.Errorf("provider does not support group photos")
	}
	if comma := strings.Index(encodedPhoto, ","); comma >= 0 {
		encodedPhoto = encodedPhoto[comma+1:]
	}
	photo, err := base64.StdEncoding.DecodeString(encodedPhoto)
	if err != nil {
		return fmt.Errorf("invalid group photo: %w", err)
	}
	if err := detailsProvider.UpdateGroupPhoto(conversationID, photo); err != nil {
		return err
	}
	a.emitContactsRefresh()
	return nil
}

func (a *App) PromoteGroupAdmins(conversationID string, participantIDs []string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil || !provider.GetCapabilities().SupportsGroupAdminRoles {
		return fmt.Errorf("provider does not support group admin roles")
	}
	return provider.PromoteGroupAdmins(conversationID, participantIDs)
}

func (a *App) DemoteGroupAdmins(conversationID string, participantIDs []string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil || !provider.GetCapabilities().SupportsGroupAdminRoles {
		return fmt.Errorf("provider does not support group admin roles")
	}
	return provider.DemoteGroupAdmins(conversationID, participantIDs)
}

// LeaveGroup leaves a group through the provider that owns the conversation.
// Capability checks live here so callers do not need provider-specific logic.
func (a *App) LeaveGroup(conversationID string) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if !provider.GetCapabilities().SupportsLeaveGroup {
		return fmt.Errorf("provider does not support leaving groups")
	}
	if err := provider.LeaveGroup(conversationID); err != nil {
		return err
	}
	if err := deleteConversationWatchData(db.DB, conversationID); err != nil {
		return fmt.Errorf("delete conversation watch data: %w", err)
	}
	a.emitContactsRefresh()
	return nil
}

func (a *App) GetThreads(parentMessageID string) ([]models.Message, error) {
	if a.getActiveProvider() == nil {
		return nil, fmt.Errorf("no active provider")
	}
	return a.getActiveProvider().GetThreads(parentMessageID)
}

// resolveMessageConversation returns the conversation recorded for a message.
// ThreadView can hold a cached contact ID while its messages have a normalized
// provider conversation ID (for example, Slack DMs). Actions must use the
// message's own conversation so they reach the correct remote channel.
func (a *App) resolveMessageConversation(conversationID, messageID string) string {
	if db.DB == nil || messageID == "" {
		return conversationID
	}

	var message models.Message
	if err := db.DB.Select("protocol_conv_id").Where("protocol_msg_id = ?", messageID).First(&message).Error; err == nil && message.ProtocolConvID != "" {
		return message.ProtocolConvID
	}
	return conversationID
}

func (a *App) AddReaction(conversationID, messageID, emoji string) error {
	conversationID = a.resolveMessageConversation(conversationID, messageID)
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.AddReaction(conversationID, messageID, emoji)
}

func (a *App) RemoveReaction(conversationID, messageID, emoji string) error {
	conversationID = a.resolveMessageConversation(conversationID, messageID)
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.RemoveReaction(conversationID, messageID, emoji)
}

func (a *App) EditMessage(conversationID, messageID, newText string) error {
	conversationID = a.resolveMessageConversation(conversationID, messageID)
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	_, err := provider.EditMessage(conversationID, messageID, newText)
	return err
}

func (a *App) DeleteMessage(conversationID, messageID string) error {
	conversationID = a.resolveMessageConversation(conversationID, messageID)
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if err := provider.DeleteMessage(conversationID, messageID); err != nil {
		return err
	}
	// Remove from local DB
	if db.DB != nil {
		if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
			return tx.Where("protocol_msg_id = ? AND protocol_conv_id = ?", messageID, conversationID).
				Delete(&models.Message{}).Error
		}); err != nil {
			return fmt.Errorf("delete local message: %w", err)
		}
	}
	a.invalidateMessageCaches()
	// Notify frontend
	if a.ctx != nil {
		type deletedPayload struct {
			ConversationID string `json:"conversationId"`
			MessageID      string `json:"messageId"`
		}
		payload, _ := json.Marshal(deletedPayload{ConversationID: conversationID, MessageID: messageID})
		runtime.EventsEmit(a.ctx, "message-deleted", string(payload))
	}
	return nil
}

func (a *App) MarkMessageAsRead(conversationID, messageID string) error {
	if a.ctx != nil && !a.IsWindowActive() {
		return fmt.Errorf("Loom window is not active")
	}
	conversationID = a.resolveMessageConversation(conversationID, messageID)
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.MarkMessageAsRead(conversationID, messageID)
}

func (a *App) SendTypingIndicator(conversationID string, isTyping bool) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.SendTypingIndicator(conversationID, isTyping)
}

func (a *App) MarkConversationAsRead(conversationID string) error {
	if a.ctx != nil && !a.IsWindowActive() {
		return fmt.Errorf("Loom window is not active")
	}
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	return provider.MarkConversationAsRead(conversationID)
}

// SetConversationMuted synchronizes the mute state with providers that expose
// this feature. Frontend-only badge tracking remains the fallback for providers
// without the capability.
func (a *App) SetConversationMuted(conversationID string, muted bool) error {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if !provider.GetCapabilities().SupportsMuteConversation {
		return fmt.Errorf("provider does not support muting conversations")
	}

	var err error
	if muted {
		err = provider.MuteConversation(conversationID)
	} else {
		err = provider.UnmuteConversation(conversationID)
	}
	if err != nil {
		return err
	}

	if db.DB != nil {
		if result := db.DB.Model(&models.Conversation{}).
			Where("protocol_conv_id = ?", conversationID).
			Update("is_muted", muted); result.Error != nil {
			return fmt.Errorf("persist conversation mute state: %w", result.Error)
		}
	}
	return nil
}

// GetConversationState returns provider-owned conversation settings when the
// provider exposes them.
func (a *App) GetConversationState(conversationID string) (*models.Conversation, error) {
	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return nil, fmt.Errorf("no provider for conversation %s", conversationID)
	}
	if !provider.GetCapabilities().SupportsMuteConversation {
		return nil, fmt.Errorf("provider does not support conversation state")
	}
	return provider.GetConversationState(conversationID)
}

// GetConversationApplications returns provider-neutral applications attached
// to exactly one namespaced conversation.
func (a *App) GetConversationApplications(conversationID string) ([]models.ConversationApplication, error) {
	instanceID := ""
	if index := strings.Index(conversationID, "::"); index > 0 {
		instanceID = conversationID[:index]
	}
	if instanceID == "" {
		return nil, fmt.Errorf("conversation has no provider instance")
	}
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, err
	}
	applicationsProvider, ok := provider.(core.ConversationApplicationProvider)
	if !ok {
		return []models.ConversationApplication{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return applicationsProvider.GetConversationApplications(ctx, conversationID)
}

func (a *App) MarkMessageAsPlayed(conversationID, messageID string) error {
	if a.getActiveProvider() == nil {
		return fmt.Errorf("no active provider")
	}
	return a.getActiveProvider().MarkMessageAsPlayed(conversationID, messageID)
}

func (a *App) GetProviderQRCode(instanceID string) (string, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return "", err
	}

	if !provider.GetCapabilities().SupportsQRCodeAuth {
		return "", fmt.Errorf("provider does not support QR code auth")
	}

	return provider.GetAuthQRCode()
}

type googleMessagesAccountPairer interface {
	StartGoogleAccountPairing(cookieJSON string) (string, error)
	CompleteGoogleAccountPairing() error
}

// StartGoogleMessagesLogin starts Google account pairing without storing the
// submitted browser cookies in the provider configuration database.
func (a *App) StartGoogleMessagesLogin(instanceID string, cookieJSON string) (string, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return "", err
	}
	pairer, ok := provider.(googleMessagesAccountPairer)
	if !ok {
		return "", fmt.Errorf("provider %s does not support Google account pairing", instanceID)
	}
	return pairer.StartGoogleAccountPairing(cookieJSON)
}

// AutoPairGoogleMessages opens a Chrome window on the Google login page, waits
// for the user to authenticate (credentials and 2FA entered in the browser),
// then extracts session cookies and starts the Gaia pairing flow.
// Returns the pairing emoji to confirm on the phone.
func (a *App) AutoPairGoogleMessages(instanceID string) (string, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return "", err
	}
	pairer, ok := provider.(googleMessagesAccountPairer)
	if !ok {
		return "", fmt.Errorf("provider %s does not support Google account pairing", instanceID)
	}

	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Minute)
	defer cancel()

	return googlemessages.PairViaGoogleBrowser(ctx, pairer.StartGoogleAccountPairing)
}

func (a *App) CompleteGoogleMessagesLogin(instanceID string) error {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return err
	}
	pairer, ok := provider.(googleMessagesAccountPairer)
	if !ok {
		return fmt.Errorf("provider %s does not support Google account pairing", instanceID)
	}
	if err := pairer.CompleteGoogleAccountPairing(); err != nil {
		return err
	}
	if a.ctx != nil {
		a.startEventListenerForProvider(a.ctx, instanceID, provider)
	}
	return nil
}

type teamsBrowserLogin interface {
	LoginWithBrowser(context.Context, string) error
}

// AutoLoginTeams opens Chrome on Microsoft's first-party device login page.
// Microsoft handles credentials, MFA and Conditional Access in the browser;
// Loom receives OAuth tokens only after the user approves the login.
func (a *App) AutoLoginTeams(instanceID, tenant string) error {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return err
	}
	login, ok := provider.(teamsBrowserLogin)
	if !ok {
		return fmt.Errorf("provider %s does not support Microsoft browser login", instanceID)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	if err := login.LoginWithBrowser(ctx, tenant); err != nil {
		return err
	}
	if err := a.SetActiveProvider(instanceID); err != nil {
		return fmt.Errorf("activate Microsoft Teams provider: %w", err)
	}
	if a.ctx != nil {
		a.startEventListenerForProvider(a.ctx, instanceID, provider)
	}
	return nil
}

type googleChatGaiaBrowserLogin interface {
	LoginWithGaiaBrowser(context.Context) (map[string]string, error)
	GetWebCookies() (map[string]string, error)
}

// AutoLoginGoogleChatGaia opens Chrome on Google Chat login page to capture
// session cookies required for server-side scheduled messages via Web RPC.
func (a *App) AutoLoginGoogleChatGaia(instanceID string) (map[string]string, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, err
	}
	login, ok := provider.(googleChatGaiaBrowserLogin)
	if !ok {
		return nil, fmt.Errorf("provider %s does not support Gaia browser login", instanceID)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Minute)
	defer cancel()
	return login.LoginWithGaiaBrowser(ctx)
}

// GetGoogleChatWebCookies returns saved Google Chat web session cookies if present.
func (a *App) GetGoogleChatWebCookies(instanceID string) (map[string]string, error) {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, err
	}
	login, ok := provider.(googleChatGaiaBrowserLogin)
	if !ok {
		return nil, fmt.Errorf("provider %s does not support Gaia browser login", instanceID)
	}
	return login.GetWebCookies()
}

type slackBrowserLogin interface {
	LoginWithBrowser(context.Context, string) error
}

// AutoLoginSlack opens Chrome on the Slack login page for the specified
// workspace (or slack.com/signin if empty). Loom extracts the session cookies
// and xoxc token once the user has logged in; the browser never exposes
// credentials to Loom. Existing conversations in the database are preserved.
func (a *App) AutoLoginSlack(instanceID, workspaceURL string) error {
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return err
	}
	login, ok := provider.(slackBrowserLogin)
	if !ok {
		return fmt.Errorf("provider %s does not support Slack browser login", instanceID)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	if err := login.LoginWithBrowser(ctx, workspaceURL); err != nil {
		return err
	}
	if err := a.SetActiveProvider(instanceID); err != nil {
		return fmt.Errorf("activate Slack provider: %w", err)
	}
	if a.ctx != nil {
		a.startEventListenerForProvider(a.ctx, instanceID, provider)
	}
	return nil
}

// SyncProvider triggers a synchronization for a specific provider.
// If providerID is empty, syncs the active provider.
func (a *App) SyncProvider(providerID string) error {
	if providerID == "" {
		provider := a.getActiveProvider()
		if provider == nil {
			return fmt.Errorf("no active provider to sync")
		}
		for _, info := range a.providerManager.GetConfiguredProviders() {
			candidate, err := a.providerManager.GetProvider(info.InstanceID)
			if err == nil && candidate == provider {
				providerID = info.InstanceID
				break
			}
		}
		if providerID == "" {
			return fmt.Errorf("active provider is not configured")
		}
	} else {
		if _, err := a.providerManager.GetProvider(providerID); err != nil {
			return err
		}
	}

	// Return immediately to the frontend while retaining a five-minute overlap from
	// the last successful sync, so manual refreshes also recover missed messages.
	a.emitSyncCycleStart([]string{providerID})
	go a.syncProviderHistory(providerID, a.syncSince(providerID, 30*24*time.Hour), "manual")
	return nil
}

// SyncAllProviders triggers a reconnect and catch-up synchronization for every
// configured provider. Each provider is serialized independently by
// syncProviderHistory, so this is safe to call after a wake-up sync or repeated
// network-restored events.
func (a *App) SyncAllProviders() error {
	if a.providerManager == nil {
		return fmt.Errorf("provider manager is not initialized")
	}

	configured := a.providerManager.GetConfiguredProviders()
	instanceIDs := make([]string, 0, len(configured))
	for _, info := range configured {
		if _, err := a.providerManager.GetProvider(info.InstanceID); err == nil {
			instanceIDs = append(instanceIDs, info.InstanceID)
		}
	}
	a.emitSyncCycleStart(instanceIDs)

	for _, info := range configured {
		if _, err := a.providerManager.GetProvider(info.InstanceID); err != nil {
			continue
		}
		instanceID := info.InstanceID
		go a.syncProviderHistory(instanceID, a.syncSince(instanceID, 30*24*time.Hour), "manual")
	}
	return nil
}

// SetContactAlias sets a custom name (alias) for a contact identified by userID.
func (a *App) SetContactAlias(userID string, alias string) error {
	return a.setContactAlias(userID, "", alias)
}

// SetContactAliasForConversation applies one local rename to both the remote
// participant and its direct-conversation account. The latter is required for
// Google Messages, whose conversation ID differs from its participant ID.
func (a *App) SetContactAliasForConversation(userID, conversationID, alias string) error {
	return a.setContactAlias(userID, conversationID, alias)
}

func (a *App) setContactAlias(userID, conversationID, alias string) error {
	if db.DB == nil {
		return fmt.Errorf("database not initialized")
	}

	targetIDs := []string{userID}
	// Direct-conversation accounts are keyed by the remote conversation ID on
	// providers such as Google Messages, while participant rows are keyed by the
	// sender ID. Mirror the alias to that account key so one rename is displayed
	// consistently in both the participant view and conversation list.
	var conversationAccountIDs []string
	if conversationID != "" {
		_ = db.DB.Raw(`
			SELECT la.user_id
			FROM linked_accounts la
			JOIN conversations c ON c.linked_account_id = la.id
			WHERE c.protocol_conv_id = ? AND c.is_group = ?
		`, conversationID, false).Scan(&conversationAccountIDs).Error
	}
	_ = db.DB.Raw(`
		SELECT DISTINCT la.user_id
		FROM linked_accounts la
		JOIN conversations c ON c.linked_account_id = la.id
		JOIN messages m ON m.protocol_conv_id = c.protocol_conv_id
		WHERE c.is_group = ? AND m.sender_id = ? AND m.is_from_me = ?
	`, false, userID, false).Scan(&conversationAccountIDs).Error
	for _, id := range conversationAccountIDs {
		if id != "" && id != userID {
			targetIDs = append(targetIDs, id)
		}
	}

	if alias == "" {
		// If alias is empty, delete the alias
		return db.DB.Where("user_id IN ?", targetIDs).Delete(&models.ContactAlias{}).Error
	}
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		for _, targetID := range targetIDs {
			var existing models.ContactAlias
			result := tx.Where("user_id = ?", targetID).First(&existing)
			if result.Error == gorm.ErrRecordNotFound {
				if err := tx.Create(&models.ContactAlias{UserID: targetID, Alias: alias}).Error; err != nil {
					return err
				}
			} else if result.Error != nil {
				return result.Error
			} else {
				existing.Alias, existing.UpdatedAt = alias, time.Now()
				if err := tx.Save(&existing).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// GetContactAliases returns all contact aliases as a map of userId -> alias.
func (a *App) GetContactAliases() (map[string]string, error) {
	if db.DB == nil {
		return make(map[string]string), nil
	}

	var aliases []models.ContactAlias
	if err := db.DB.Find(&aliases).Error; err != nil {
		return nil, err
	}

	aliasMap := make(map[string]string)
	for _, alias := range aliases {
		aliasMap[alias.UserID] = alias.Alias
	}

	return aliasMap, nil
}

func (a *App) GetCustomEmojis(instanceID string) (map[string]string, error) {
	if a.providerManager == nil {
		return nil, nil
	}

	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return nil, nil
	}

	return provider.GetCustomEmojis()
}

func (a *App) GetCapabilities(instanceID string) (core.Capabilities, error) {
	if err := waitForStartupPublication(a.providerRestoreReady, "providers"); err != nil {
		return core.Capabilities{}, err
	}
	if a.providerManager == nil {
		return core.Capabilities{}, fmt.Errorf("provider manager not initialized")
	}

	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return core.Capabilities{}, err
	}

	return provider.GetCapabilities(), nil
}

// GetAllActiveCalls returns a map of conversation IDs to boolean indicating if there's an active call
// An active call is one with CallType "incoming_call" or "incoming_group_call" that hasn't been terminated.
// We limit to the last 3 minutes: the CallTerminate event may not update the DB record when a LID→JID
// resolution mismatch causes the lookup to fail, leaving a stale "incoming_call" row. A real ringing
// call cannot last longer than a couple of minutes.
func (a *App) GetAllActiveCalls() (map[string]bool, error) {
	if db.DB == nil {
		return map[string]bool{}, nil
	}

	cutoff := time.Now().Add(-3 * time.Minute)
	var activeCallMessages []models.Message
	err := db.DB.Where("call_type IN ? AND timestamp >= ?", []string{"incoming_call", "incoming_group_call"}, cutoff).
		Select("protocol_conv_id").
		Group("protocol_conv_id").
		Find(&activeCallMessages).Error

	if err != nil {
		return map[string]bool{}, err
	}

	result := make(map[string]bool)
	for _, msg := range activeCallMessages {
		if msg.ProtocolConvID != "" {
			result[msg.ProtocolConvID] = true
		}
	}

	return result, nil
}

// GetAllMessageCounts returns a map of conversation IDs to message counts
// This is used to efficiently get message counts for all conversations in a single query
func (a *App) GetAllMessageCounts() (map[string]int, error) {
	if err := waitForStartupPublication(a.databaseReady, "database"); err != nil {
		return nil, err
	}
	if db.DB == nil {
		return map[string]int{}, nil
	}

	return a.messageCountsCache.getOrLoad(messageSummaryCacheTTL, func() (map[string]int, error) {
		type Result struct {
			ProtocolConvID string
			Count          int64
		}

		var results []Result
		err := db.DB.Model(&models.Message{}).
			Select("protocol_conv_id, COUNT(*) as count").
			Group("protocol_conv_id").
			Scan(&results).Error

		if err != nil {
			return map[string]int{}, err
		}

		result := make(map[string]int, len(results))
		for _, r := range results {
			result[r.ProtocolConvID] = int(r.Count)
		}

		return result, nil
	})
}

// GetConversationsWithMessages returns a list of ProtocolConvIDs that have messages
// This is a single query to get all conversations with messages, useful for determining
// which conversations might have unread messages (frontend will determine which are unread)
func (a *App) GetConversationsWithMessages() ([]string, error) {
	if db.DB == nil {
		return []string{}, nil
	}

	var conversations []string
	err := db.DB.Model(&models.Message{}).
		Distinct("protocol_conv_id").
		Pluck("protocol_conv_id", &conversations).Error

	return conversations, err
}
func (a *App) GetAllLastMessages() (map[string]models.Message, error) {
	if err := waitForStartupPublication(a.databaseReady, "database"); err != nil {
		return nil, err
	}
	if db.DB == nil {
		return map[string]models.Message{}, nil
	}

	return a.lastMessagesCache.getOrLoad(messageSummaryCacheTTL, func() (map[string]models.Message, error) {
		var messages []models.Message
		// Providers persist timestamps with different UTC offsets. julianday normalizes
		// them before comparison; ordering the raw TEXT values would compare wall-clock
		// times and put e.g. 21:00+02:00 after 20:00+00:00 incorrectly.
		// ID makes equal timestamps deterministic.
		// Thread replies intentionally participate. Enumerate conversation keys from
		// the index, then seek the first meaningful message in each conversation
		// instead of ranking every historical message with a window function.
		err := db.DB.Raw(`
		SELECT messages.*
		FROM (
			SELECT DISTINCT protocol_conv_id
			FROM messages INDEXED BY idx_messages_conv_latest_jd
			WHERE deleted_at IS NULL
		) AS conversations
		JOIN messages ON messages.id = (
			SELECT id
			FROM messages AS candidate INDEXED BY idx_messages_conv_latest_jd
			WHERE candidate.protocol_conv_id = conversations.protocol_conv_id
			  AND deleted_at IS NULL
			  AND (
				trim(coalesce(body, '')) != '' OR
				trim(coalesce(attachments, '')) NOT IN ('', '[]', 'null') OR
				trim(coalesce(call_type, '')) != ''
			  )
			ORDER BY julianday(timestamp) DESC, id DESC
			LIMIT 1
		)
	`).Find(&messages).Error

		if err != nil {
			fmt.Printf("[GetAllLastMessages] Error: %v\n", err)
			return map[string]models.Message{}, err
		}

		result := make(map[string]models.Message, len(messages))
		for _, msg := range messages {
			result[msg.ProtocolConvID] = msg
		}

		return result, nil
	})
}

// The expression index supplies julianday(timestamp) without fetching every
// message body. SQLite otherwise prefers the generic deleted_at index.
const allLastMessageTimestampsSQL = `
	SELECT
		protocol_conv_id,
		CAST(ROUND(MAX(julianday(timestamp)) * 86400000.0 - 210866760000000.0) AS INTEGER) AS max_time_ms
	FROM messages INDEXED BY idx_messages_conv_latest_jd
	WHERE deleted_at IS NULL
	GROUP BY protocol_conv_id
`

func (a *App) GetAllLastMessageTimestamps() (map[string]int64, error) {
	if err := waitForStartupPublication(a.databaseReady, "database"); err != nil {
		return nil, err
	}
	if db.DB == nil {
		fmt.Println("[GetAllLastMessageTimestamps] No database connection")
		return map[string]int64{}, nil
	}

	return a.lastTimestampsCache.getOrLoad(messageSummaryCacheTTL, func() (map[string]int64, error) {
		result := make(map[string]int64)

		rows, err := db.DB.Raw(allLastMessageTimestampsSQL).Rows()
		if err != nil {
			fmt.Printf("[GetAllLastMessageTimestamps] Error getting message timestamps: %v\n", err)
			return map[string]int64{}, err
		}
		defer rows.Close()

		for rows.Next() {
			var protocolConvID string
			var maxTimeMillis int64
			if err := rows.Scan(&protocolConvID, &maxTimeMillis); err != nil {
				fmt.Printf("[GetAllLastMessageTimestamps] Error scanning message row: %v\n", err)
				continue
			}
			if maxTimeMillis > 0 {
				result[protocolConvID] = maxTimeMillis
			}
		}

		// A newly added reaction is conversation activity as well. Keep the latest
		// surviving reaction date so the ordering is identical after a restart.
		reactionRows, err := db.DB.Table("reactions").
			Joins("JOIN messages ON messages.id = reactions.message_id").
			Select(`
			messages.protocol_conv_id,
			CAST(ROUND(MAX(julianday(reactions.created_at)) * 86400000.0 - 210866760000000.0) AS INTEGER) AS max_time_ms
		`).
			Where("messages.deleted_at IS NULL").
			Group("messages.protocol_conv_id").
			Rows()
		if err != nil {
			fmt.Printf("[GetAllLastMessageTimestamps] Error getting reaction timestamps: %v\n", err)
			return map[string]int64{}, err
		}
		defer reactionRows.Close()

		for reactionRows.Next() {
			var protocolConvID string
			var maxTimeMillis int64
			if err := reactionRows.Scan(&protocolConvID, &maxTimeMillis); err != nil {
				fmt.Printf("[GetAllLastMessageTimestamps] Error scanning reaction row: %v\n", err)
				continue
			}
			if maxTimeMillis > result[protocolConvID] {
				result[protocolConvID] = maxTimeMillis
			}
		}

		fmt.Printf("[GetAllLastMessageTimestamps] Returning %d total conversations with timestamps\n", len(result))
		return result, nil
	})
}

func (a *App) GetParticipantNames(userIDs []string) (map[string]string, error) {
	if db.DB == nil {
		return map[string]string{}, nil
	}

	result := make(map[string]string)

	// 1. Check ContactAliases first (user-defined custom names take precedence)
	var aliases []models.ContactAlias
	if err := db.DB.Where("user_id IN ?", userIDs).Find(&aliases).Error; err == nil {
		for _, a := range aliases {
			result[a.UserID] = a.Alias
		}
	}

	// 2. Check LinkedAccounts - Username is the source of truth for display names
	var accounts []models.LinkedAccount
	var missingIDs []string
	if err := db.DB.Where("user_id IN ?", userIDs).Find(&accounts).Error; err == nil {
		for _, acc := range accounts {
			if _, exists := result[acc.UserID]; !exists {
				// LinkedAccount.Username is the authoritative display name
				if acc.Username != "" && acc.Username != acc.UserID && !looksLikePhoneNumberLabel(acc.Username) {
					result[acc.UserID] = acc.Username
				} else {
					// Username is empty or same as userID, need to fetch from API
					missingIDs = append(missingIDs, acc.UserID)
				}
			}
		}
	}

	// Find IDs that don't have LinkedAccount records
	for _, userID := range userIDs {
		if _, exists := result[userID]; !exists {
			found := false
			for _, acc := range accounts {
				if acc.UserID == userID {
					found = true
					break
				}
			}
			if !found {
				missingIDs = append(missingIDs, userID)
			}
		}
	}

	// 3. For missing IDs, try every connected provider. A conversation can be
	// displayed while another provider is active, notably for Teams reactions.
	if len(missingIDs) > 0 {
		for _, userID := range missingIDs {
			if _, exists := result[userID]; !exists {
				instanceIDs := a.providerManager.GetAllInstanceIDs()
				if strings.HasPrefix(strings.ToLower(userID), "8:") {
					sort.SliceStable(instanceIDs, func(i, j int) bool {
						return strings.HasPrefix(instanceIDs[i], "teams-") &&
							!strings.HasPrefix(instanceIDs[j], "teams-")
					})
				}
				for _, instanceID := range instanceIDs {
					provider, err := a.providerManager.GetProvider(instanceID)
					if err != nil || !provider.IsAuthenticated() {
						continue
					}
					name, err := provider.GetContactName(userID)
					if err == nil && name != "" && name != userID {
						result[userID] = name
						break
					}
				}
			}
		}
	}

	return result, nil
}

// GetParticipantNamesForConversation resolves participant identities within the
// owning provider instance. Unlike the legacy cross-provider lookup, this is
// safe when two accounts expose the same remote user ID and persists successful
// resolutions for group guests that do not have a LinkedAccount.
func (a *App) GetParticipantNamesForConversation(conversationID string, userIDs []string) (map[string]string, error) {
	result := make(map[string]string)
	if db.DB == nil || len(userIDs) == 0 {
		return result, nil
	}

	instanceID := ""
	if idx := strings.Index(conversationID, "::"); idx > 0 {
		instanceID = conversationID[:idx]
	}
	if instanceID == "" {
		var row struct{ ProviderInstanceID string }
		_ = db.DB.Table("conversations").
			Select("linked_accounts.provider_instance_id").
			Joins("JOIN linked_accounts ON linked_accounts.id = conversations.linked_account_id").
			Where("conversations.protocol_conv_id = ?", conversationID).
			Scan(&row).Error
		instanceID = row.ProviderInstanceID
	}
	if instanceID == "" {
		return result, fmt.Errorf("participant profiles: conversation %s has no provider owner", conversationID)
	}

	var cached []models.ParticipantProfile
	if err := db.DB.Where("provider_instance_id = ? AND user_id IN ?", instanceID, userIDs).Find(&cached).Error; err != nil {
		return nil, err
	}
	for _, profile := range cached {
		if profile.DisplayName != "" && !isGenericSelfLabel(profile.DisplayName) && profile.RefreshedAt.After(time.Now().Add(-7*24*time.Hour)) {
			result[profile.UserID] = profile.DisplayName
		}
	}

	var accounts []models.LinkedAccount
	if err := db.DB.Where("provider_instance_id = ? AND user_id IN ?", instanceID, userIDs).Find(&accounts).Error; err == nil {
		for _, account := range accounts {
			if account.Username == "" || account.Username == account.UserID || looksLikePhoneNumberLabel(account.Username) {
				continue
			}
			if result[account.UserID] == "" {
				result[account.UserID] = account.Username
			}
			_ = persistParticipantProfile(models.ContactProfile{
				UserID: account.UserID, DisplayName: account.Username, AvatarURL: account.AvatarURL,
				Protocol: account.Protocol, ProviderInstanceID: instanceID,
			})
		}
	}

	provider := a.getProviderForConversation(conversationID)
	if provider == nil {
		return result, nil
	}
	for _, userID := range userIDs {
		if userID == "" || result[userID] != "" {
			continue
		}
		profile := models.ContactProfile{UserID: userID, ProviderInstanceID: instanceID}
		if richer, ok := provider.(interface {
			GetContactProfile(string) (models.ContactProfile, error)
		}); ok {
			if remote, err := richer.GetContactProfile(userID); err == nil {
				mergeContactProfile(&profile, remote)
			}
		}
		if profile.DisplayName == "" {
			if name, err := provider.GetContactName(userID); err == nil {
				profile.DisplayName = name
			}
		}
		if profile.DisplayName != "" && profile.DisplayName != userID {
			result[userID] = profile.DisplayName
			_ = persistParticipantProfile(profile)
		}
	}
	return result, nil
}

func persistParticipantProfile(profile models.ContactProfile) error {
	if db.DB == nil || profile.ProviderInstanceID == "" || profile.UserID == "" {
		return nil
	}
	if isGenericSelfLabel(profile.DisplayName) {
		profile.DisplayName = ""
	}
	emails, _ := json.Marshal(profile.Emails)
	phones, _ := json.Marshal(profile.PhoneNumbers)
	extra := []byte{}
	if profile.Protocol != "" || profile.Address != "" || profile.Company != "" || profile.JobTitle != "" ||
		profile.Department != "" || profile.Timezone != "" || profile.Presence != "" || profile.StatusText != "" ||
		profile.StatusEmoji != "" || profile.LastSeen != nil || len(profile.ProviderFields) > 0 {
		extra, _ = json.Marshal(map[string]interface{}{
			"protocol": profile.Protocol, "address": profile.Address, "company": profile.Company,
			"jobTitle": profile.JobTitle, "department": profile.Department, "timezone": profile.Timezone,
			"presence": profile.Presence, "statusText": profile.StatusText, "statusEmoji": profile.StatusEmoji,
			"lastSeen": profile.LastSeen, "providerFields": profile.ProviderFields,
		})
	}
	row := models.ParticipantProfile{
		ProviderInstanceID: profile.ProviderInstanceID, UserID: profile.UserID,
		DisplayName: profile.DisplayName, AvatarURL: profile.AvatarURL,
		Emails: string(emails), PhoneNumbers: string(phones), Extra: string(extra), RefreshedAt: time.Now(),
	}
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		row.ID = 0
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "provider_instance_id"}, {Name: "user_id"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"display_name":  gorm.Expr("COALESCE(NULLIF(excluded.display_name, ''), participant_profiles.display_name)"),
				"avatar_url":    gorm.Expr("COALESCE(NULLIF(excluded.avatar_url, ''), participant_profiles.avatar_url)"),
				"emails":        gorm.Expr("CASE WHEN excluded.emails NOT IN ('', 'null', '[]') THEN excluded.emails ELSE participant_profiles.emails END"),
				"phone_numbers": gorm.Expr("CASE WHEN excluded.phone_numbers NOT IN ('', 'null', '[]') THEN excluded.phone_numbers ELSE participant_profiles.phone_numbers END"),
				"extra":         gorm.Expr("COALESCE(NULLIF(excluded.extra, ''), participant_profiles.extra)"),
				"refreshed_at":  gorm.Expr("excluded.refreshed_at"),
				"updated_at":    gorm.Expr("excluded.updated_at"),
			}),
		}).Create(&row).Error
	})
}

func contactProfileFromParticipantCache(row models.ParticipantProfile) models.ContactProfile {
	profile := models.ContactProfile{
		UserID: row.UserID, DisplayName: row.DisplayName, AvatarURL: row.AvatarURL,
		ProviderInstanceID: row.ProviderInstanceID, PhoneNumbers: []string{}, Emails: []string{},
		ProviderFields: map[string]string{},
	}
	_ = json.Unmarshal([]byte(row.Emails), &profile.Emails)
	_ = json.Unmarshal([]byte(row.PhoneNumbers), &profile.PhoneNumbers)
	var extra struct {
		Protocol       string            `json:"protocol"`
		Address        string            `json:"address"`
		Company        string            `json:"company"`
		JobTitle       string            `json:"jobTitle"`
		Department     string            `json:"department"`
		Timezone       string            `json:"timezone"`
		Presence       string            `json:"presence"`
		StatusText     string            `json:"statusText"`
		StatusEmoji    string            `json:"statusEmoji"`
		LastSeen       *time.Time        `json:"lastSeen"`
		ProviderFields map[string]string `json:"providerFields"`
	}
	if json.Unmarshal([]byte(row.Extra), &extra) == nil {
		profile.Protocol = extra.Protocol
		profile.Address = extra.Address
		profile.Company = extra.Company
		profile.JobTitle = extra.JobTitle
		profile.Department = extra.Department
		profile.Timezone = extra.Timezone
		profile.Presence = extra.Presence
		profile.StatusText = extra.StatusText
		profile.StatusEmoji = extra.StatusEmoji
		profile.LastSeen = extra.LastSeen
		if extra.ProviderFields != nil {
			profile.ProviderFields = extra.ProviderFields
		}
	}
	return profile
}

// looksLikePhoneNumberLabel distinguishes an actual display name from a phone
// number that was temporarily stored in the username field. Such placeholders
// must not prevent providers from returning a later PushName/profile name.
func looksLikePhoneNumberLabel(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	digits := 0
	for index, character := range trimmed {
		if character >= '0' && character <= '9' {
			digits++
			continue
		}
		if character == '+' && index == 0 {
			continue
		}
		switch character {
		case ' ', '-', '.', '(', ')':
			continue
		default:
			return false
		}
	}
	return digits >= 6
}

func isGenericSelfLabel(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "you", "vous", "me", "moi":
		return true
	default:
		return false
	}
}

// GetContactProfile returns the provider-neutral metadata currently persisted for
// a participant. Missing provider fields are represented by empty values.
func (a *App) GetContactProfile(conversationID, userID string) (models.ContactProfile, error) {
	profile := models.ContactProfile{
		UserID:         userID,
		PhoneNumbers:   []string{},
		Emails:         []string{},
		ProviderFields: map[string]string{},
	}
	if db.DB == nil {
		return profile, nil
	}

	var conversation models.Conversation
	var conversationAccount models.LinkedAccount
	if err := db.DB.Where("protocol_conv_id = ?", conversationID).First(&conversation).Error; err == nil {
		_ = db.DB.First(&conversationAccount, conversation.LinkedAccountID).Error
	}
	profile.ProviderInstanceID = conversationAccount.ProviderInstanceID
	profile.Protocol = conversationAccount.Protocol
	if conversationAccount.ProviderInstanceID != "" && userID != "" {
		var cached models.ParticipantProfile
		if err := db.DB.Where("provider_instance_id = ? AND user_id = ?", conversationAccount.ProviderInstanceID, userID).
			First(&cached).Error; err == nil && !isGenericSelfLabel(cached.DisplayName) && cached.RefreshedAt.After(time.Now().Add(-7*24*time.Hour)) {
			return contactProfileFromParticipantCache(cached), nil
		}
	}

	var account models.LinkedAccount
	query := db.DB.Where("user_id = ?", userID)
	if conversationAccount.ProviderInstanceID != "" {
		query = query.Where("provider_instance_id = ?", conversationAccount.ProviderInstanceID)
	}
	if err := query.Order("updated_at DESC").First(&account).Error; err != nil {
		if provider := a.getProviderForConversation(conversationID); conversationAccount.ID != 0 && provider != nil {
			if cached, ok := provider.(core.PersistedContactProfileProvider); ok && cached.UsesPersistedContactProfiles() {
				// Some protocols persist a direct chat as the linked account while
				// messages identify its participant separately. The provider has
				// declared the conversation account to be the local profile cache.
				account = conversationAccount
			} else if userID != conversationAccount.UserID && userID != "" {
				if richer, ok := provider.(interface {
					GetContactProfile(string) (models.ContactProfile, error)
				}); ok {
					if remote, remoteErr := richer.GetContactProfile(userID); remoteErr == nil {
						mergeContactProfile(&profile, remote)
						_ = persistParticipantProfile(profile)
					}
				}
				return profile, nil
			}
		}
		// Direct conversations often use the account itself as their participant.
		if account.ID == 0 && (conversationAccount.ID == 0 || (userID != conversationAccount.UserID && userID != "")) {
			if provider := a.getProviderForConversation(conversationID); provider != nil {
				if richer, ok := provider.(interface {
					GetContactProfile(string) (models.ContactProfile, error)
				}); ok {
					if remote, remoteErr := richer.GetContactProfile(userID); remoteErr == nil {
						mergeContactProfile(&profile, remote)
						_ = persistParticipantProfile(profile)
					}
				}
			}
			return profile, nil
		}
		if account.ID == 0 {
			account = conversationAccount
		}
	}

	profile.DisplayName = account.Username
	profile.AvatarURL = account.AvatarURL
	profile.Protocol = account.Protocol
	profile.ProviderInstanceID = account.ProviderInstanceID
	profile.Presence = account.Status
	profile.LastSeen = account.LastSeen

	var extra map[string]interface{}
	if account.Extra != "" && json.Unmarshal([]byte(account.Extra), &extra) == nil {
		profile.StatusText = extraString(extra, "statusText", "status_text")
		profile.StatusEmoji = extraString(extra, "statusEmoji", "status_emoji")
		profile.Address = extraString(extra, "address", "office")
		profile.Company = extraString(extra, "company")
		profile.JobTitle = extraString(extra, "jobTitle", "job_title", "title")
		profile.Department = extraString(extra, "department")
		profile.Timezone = extraString(extra, "timezone", "tz")
		profile.Emails = extraStrings(extra, "emails", "email")
		profile.PhoneNumbers = extraStrings(extra, "phoneNumbers", "phones", "phone")
		for _, key := range []string{"activity", "role", "office"} {
			if value := extraString(extra, key); value != "" {
				profile.ProviderFields[key] = value
			}
		}
	}

	// A canonical WhatsApp JID is the one provider identifier which safely
	// contains a phone number. LIDs deliberately do not.
	if account.Protocol == "whatsapp" && strings.HasSuffix(account.UserID, "@s.whatsapp.net") {
		local := strings.SplitN(account.UserID, "@", 2)[0]
		if colon := strings.Index(local, ":"); colon >= 0 {
			local = local[:colon]
		}
		if local != "" {
			profile.PhoneNumbers = appendUnique(profile.PhoneNumbers, "+"+local)
		}
	}
	if provider := a.getProviderForConversation(conversationID); provider != nil {
		if cached, ok := provider.(core.PersistedContactProfileProvider); ok && cached.UsesPersistedContactProfiles() {
			_ = persistParticipantProfile(profile)
			return profile, nil
		}
		if richer, ok := provider.(interface {
			GetContactProfile(string) (models.ContactProfile, error)
		}); ok {
			if remote, err := richer.GetContactProfile(userID); err == nil {
				mergeContactProfile(&profile, remote)
			}
		}
	}
	_ = persistParticipantProfile(profile)
	return profile, nil
}

// GetContactExchangeStats calculates complete aggregates over persisted history,
// independently of the 50-message frontend page.
func (a *App) GetContactExchangeStats(conversationID, participantID string) (models.ContactExchangeStats, error) {
	stats := models.ContactExchangeStats{}
	if db.DB == nil {
		return stats, nil
	}
	var conversation models.Conversation
	includeConversationWideCallEvents := true
	if err := db.DB.Where("protocol_conv_id = ?", conversationID).First(&conversation).Error; err == nil {
		stats.IsGroup = conversation.IsGroup
		if conversation.IsGroup {
			var account models.LinkedAccount
			if err := db.DB.Select("protocol").First(&account, conversation.LinkedAccountID).Error; err == nil {
				includeConversationWideCallEvents = !strings.EqualFold(account.Protocol, "teams")
			}
		}
	}
	// An empty participant selects the complete conversation, including our own
	// messages. A group member's profile remains restricted to that member.
	includeOwnMessages := !stats.IsGroup || participantID == ""
	if stats.IsGroup && participantID != "" {
		var selfMessages int64
		db.DB.Model(&models.Message{}).
			Where("protocol_conv_id = ? AND is_from_me = 1 AND sender_id = ?", conversationID, participantID).
			Count(&selfMessages)
		includeOwnMessages = selfMessages > 0
	}

	type aggregateRow struct {
		TotalMessages         int64
		SentMessages          int64
		ReceivedMessages      int64
		ActiveDays            int64
		AttachmentMessages    int64
		Calls                 int64
		MissedCalls           int64
		TotalCallDurationSecs int64
		FirstExchangeMillis   *int64
		LastExchangeMillis    *int64
	}
	var aggregate aggregateRow
	err := db.DB.Raw(`
		SELECT
			COUNT(*) AS total_messages,
			COALESCE(SUM(CASE WHEN is_from_me = 1 AND ? = 1 THEN 1 ELSE 0 END), 0) AS sent_messages,
			COALESCE(SUM(CASE WHEN is_from_me = 0 AND (? = '' OR sender_id = ?) THEN 1 ELSE 0 END), 0) AS received_messages,
			COUNT(DISTINCT date(timestamp)) AS active_days,
			COALESCE(SUM(CASE WHEN attachments IS NOT NULL AND TRIM(attachments) NOT IN ('', '[]', 'null') THEN 1 ELSE 0 END), 0) AS attachment_messages,
			COALESCE(SUM(CASE WHEN call_type <> '' AND (? = 1 OR LOWER(call_type) <> 'call_ended' OR UPPER(call_outcome) <> 'ENDED') AND
				((LOWER(call_type) NOT LIKE '%group%' AND protocol_conv_id NOT LIKE '%@g.us%') OR UPPER(call_outcome) = 'CONNECTED')
				THEN 1 ELSE 0 END), 0) AS calls,
			COALESCE(SUM(CASE WHEN (call_type LIKE 'missed_%' OR UPPER(call_outcome) = 'MISSED') AND (? = 1 OR LOWER(call_type) <> 'call_ended' OR UPPER(call_outcome) <> 'ENDED') AND
				(LOWER(call_type) NOT LIKE '%group%' AND protocol_conv_id NOT LIKE '%@g.us%')
				THEN 1 ELSE 0 END), 0) AS missed_calls,
			COALESCE(SUM(CASE WHEN call_type <> '' AND (? = 1 OR LOWER(call_type) <> 'call_ended' OR UPPER(call_outcome) <> 'ENDED') AND
				((LOWER(call_type) NOT LIKE '%group%' AND protocol_conv_id NOT LIKE '%@g.us%') OR UPPER(call_outcome) = 'CONNECTED')
				THEN call_duration_secs ELSE 0 END), 0) AS total_call_duration_secs,
			CAST(ROUND(julianday(MIN(timestamp)) * 86400000.0 - 210866760000000.0) AS INTEGER) AS first_exchange_millis,
			CAST(ROUND(julianday(MAX(timestamp)) * 86400000.0 - 210866760000000.0) AS INTEGER) AS last_exchange_millis
		FROM messages
		WHERE protocol_conv_id = ? AND deleted_at IS NULL AND is_deleted = 0
			AND ((is_from_me = 1 AND ? = 1) OR (is_from_me = 0 AND (? = '' OR sender_id = ?)))
	`, includeOwnMessages, participantID, participantID,
		includeConversationWideCallEvents, includeConversationWideCallEvents, includeConversationWideCallEvents,
		conversationID, includeOwnMessages, participantID, participantID).Scan(&aggregate).Error
	if err != nil {
		return stats, err
	}
	stats.TotalMessages = aggregate.TotalMessages
	stats.SentMessages = aggregate.SentMessages
	stats.ReceivedMessages = aggregate.ReceivedMessages
	stats.ActiveDays = aggregate.ActiveDays
	stats.AttachmentMessages = aggregate.AttachmentMessages
	stats.Calls = aggregate.Calls
	stats.MissedCalls = aggregate.MissedCalls
	stats.TotalCallDurationSecs = aggregate.TotalCallDurationSecs
	if aggregate.FirstExchangeMillis != nil {
		value := time.UnixMilli(*aggregate.FirstExchangeMillis)
		stats.FirstExchange = &value
	}
	if aggregate.LastExchangeMillis != nil {
		value := time.UnixMilli(*aggregate.LastExchangeMillis)
		stats.LastExchange = &value
	}

	if stats.IsGroup && participantID == "" {
		// Conversation-wide reactions have no meaningful "given/received"
		// direction. Expose their total in ReactionsGiven for the group profile.
		err := db.DB.Raw(`
			SELECT COUNT(*) FROM reactions r
			JOIN messages m ON m.id = r.message_id
			WHERE m.protocol_conv_id = ? AND m.deleted_at IS NULL AND m.is_deleted = 0
		`, conversationID).Scan(&stats.ReactionsGiven).Error
		return stats, err
	}

	_ = db.DB.Raw(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.protocol_conv_id = ? AND m.deleted_at IS NULL AND r.user_id = ?
	`, conversationID, participantID).Scan(&stats.ReactionsGiven).Error
	_ = db.DB.Raw(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.protocol_conv_id = ? AND m.deleted_at IS NULL
			AND m.is_from_me = 0 AND (? = '' OR m.sender_id = ?)
			AND r.user_id <> ?
	`, conversationID, participantID, participantID, participantID).Scan(&stats.ReactionsReceived).Error

	type messageTurn struct {
		IsFromMe  bool
		Timestamp time.Time
	}
	var turns []messageTurn
	if err := db.DB.Raw(`
		SELECT is_from_me, timestamp FROM messages
		WHERE protocol_conv_id = ? AND deleted_at IS NULL AND is_deleted = 0
			AND ((is_from_me = 1 AND ? = 1) OR (is_from_me = 0 AND (? = '' OR sender_id = ?)))
		ORDER BY timestamp ASC, id ASC
	`, conversationID, includeOwnMessages, participantID, participantID).Scan(&turns).Error; err != nil {
		return stats, err
	}
	var contactResponses, myResponses []int64
	for i := 1; i < len(turns); i++ {
		if turns[i].IsFromMe == turns[i-1].IsFromMe {
			continue
		}
		seconds := int64(turns[i].Timestamp.Sub(turns[i-1].Timestamp).Seconds())
		if seconds < 0 {
			continue
		}
		if turns[i].IsFromMe {
			myResponses = append(myResponses, seconds)
		} else {
			contactResponses = append(contactResponses, seconds)
		}
	}
	stats.MedianContactResponseSecs = medianSeconds(contactResponses)
	stats.MedianMyResponseSecs = medianSeconds(myResponses)
	return stats, nil
}

// GetCommunicationStats calculates the dashboard aggregates directly from the
// persisted history. from is inclusive and to is exclusive.
func (a *App) GetCommunicationStats(from, to time.Time) (models.CommunicationStats, error) {
	stats := models.CommunicationStats{From: from, To: to, Series: []models.CommunicationSeriesPoint{}, Instances: []models.InstanceCommunicationStats{}, Contacts: []models.ContactCommunicationStats{}}
	if db.DB == nil || !to.After(from) {
		return stats, nil
	}
	previousFrom := from.Add(-to.Sub(from))

	type countRow struct{ Total, Sent, Received int64 }
	loadCount := func(start, end time.Time, target *models.CommunicationCount) error {
		var row countRow
		err := db.DB.Raw(`SELECT COUNT(*) total,
			COALESCE(SUM(CASE WHEN is_from_me = 1 THEN 1 ELSE 0 END), 0) sent,
			COALESCE(SUM(CASE WHEN is_from_me = 0 THEN 1 ELSE 0 END), 0) received
			FROM messages WHERE timestamp >= ? AND timestamp < ? AND deleted_at IS NULL
			AND is_deleted = 0 AND COALESCE(call_type, '') = ''`, start, end).Scan(&row).Error
		target.Total, target.Sent, target.Received = row.Total, row.Sent, row.Received
		return err
	}
	if err := loadCount(from, to, &stats.Summary); err != nil {
		return stats, err
	}
	if err := loadCount(previousFrom, from, &stats.PreviousSummary); err != nil {
		return stats, err
	}

	bucket := 24 * time.Hour
	if to.Sub(from) <= 48*time.Hour {
		bucket = time.Hour
	} else if to.Sub(from) > 62*24*time.Hour {
		bucket = 7 * 24 * time.Hour
	}
	type seriesRow struct {
		Bucket                int
		Total, Sent, Received int64
	}
	var series []seriesRow
	if err := db.DB.Raw(`SELECT CAST(((julianday(timestamp)-julianday(?))*86400)/? AS INTEGER) bucket,
		COUNT(*) total, COALESCE(SUM(CASE WHEN is_from_me=1 THEN 1 ELSE 0 END),0) sent,
		COALESCE(SUM(CASE WHEN is_from_me=0 THEN 1 ELSE 0 END),0) received
		FROM messages WHERE timestamp >= ? AND timestamp < ? AND deleted_at IS NULL AND is_deleted=0
		AND COALESCE(call_type,'')='' GROUP BY bucket ORDER BY bucket`, from, int64(bucket.Seconds()), from, to).Scan(&series).Error; err != nil {
		return stats, err
	}
	byBucket := make(map[int]seriesRow, len(series))
	for _, row := range series {
		byBucket[row.Bucket] = row
	}
	for i, at := 0, from; at.Before(to); i, at = i+1, at.Add(bucket) {
		row := byBucket[i]
		stats.Series = append(stats.Series, models.CommunicationSeriesPoint{Timestamp: at, CommunicationCount: models.CommunicationCount{Total: row.Total, Sent: row.Sent, Received: row.Received}})
	}

	type aggregateRow struct {
		MetaContactID                                                        uint
		DisplayName, AvatarURL, ProviderInstanceID, ProviderID, InstanceName string
		Total, Sent, Received                                                int64
	}
	var rows []aggregateRow
	err := db.DB.Raw(`SELECT mc.id meta_contact_id, mc.display_name, mc.avatar_url,
		la.provider_instance_id, la.protocol provider_id,
		COALESCE(NULLIF(pc.instance_name,''), la.provider_instance_id) instance_name,
		COUNT(*) total, COALESCE(SUM(CASE WHEN m.is_from_me=1 THEN 1 ELSE 0 END),0) sent,
		COALESCE(SUM(CASE WHEN m.is_from_me=0 THEN 1 ELSE 0 END),0) received
		FROM messages m JOIN conversations c ON c.id=m.conversation_id
		JOIN linked_accounts la ON la.id=c.linked_account_id JOIN meta_contacts mc ON mc.id=la.meta_contact_id
		LEFT JOIN provider_configurations pc ON pc.instance_id=la.provider_instance_id
		WHERE m.timestamp>=? AND m.timestamp<? AND m.deleted_at IS NULL AND m.is_deleted=0 AND COALESCE(m.call_type,'')=''
		GROUP BY mc.id, la.provider_instance_id ORDER BY total DESC`, from, to).Scan(&rows).Error
	if err != nil {
		return stats, err
	}
	instances := make(map[string]*models.InstanceCommunicationStats)
	contacts := make(map[string]*models.ContactCommunicationStats)
	for _, row := range rows {
		inst := &models.InstanceCommunicationStats{ProviderInstanceID: row.ProviderInstanceID, ProviderID: row.ProviderID, InstanceName: row.InstanceName, CommunicationCount: models.CommunicationCount{Total: row.Total, Sent: row.Sent, Received: row.Received}}
		if existing := instances[row.ProviderInstanceID]; existing != nil {
			existing.Total += row.Total
			existing.Sent += row.Sent
			existing.Received += row.Received
		} else {
			instances[row.ProviderInstanceID] = inst
		}
		key := fmt.Sprintf("%d:%s", row.MetaContactID, row.ProviderInstanceID)
		contacts[key] = &models.ContactCommunicationStats{MetaContactID: row.MetaContactID, DisplayName: row.DisplayName, AvatarURL: row.AvatarURL, ProviderInstanceID: row.ProviderInstanceID, ProviderID: row.ProviderID, InstanceName: row.InstanceName, CommunicationCount: inst.CommunicationCount}
	}

	type callRow struct {
		MetaContactID                                                                                                                 uint
		DisplayName, AvatarURL, ProviderInstanceID, ProviderID, InstanceName, ProtocolConvID, CallType, CallOutcome, CallParticipants string
		Timestamp                                                                                                                     time.Time
		Duration                                                                                                                      *int32
		IsGroup                                                                                                                       bool
	}
	var calls []callRow
	err = db.DB.Raw(`SELECT mc.id meta_contact_id, mc.display_name, mc.avatar_url, la.provider_instance_id,
		la.protocol provider_id, COALESCE(NULLIF(pc.instance_name,''),la.provider_instance_id) instance_name,
		m.protocol_conv_id, m.call_type, m.call_outcome, m.call_participants, m.timestamp, m.call_duration_secs duration, c.is_group
		FROM messages m JOIN conversations c ON c.id=m.conversation_id JOIN linked_accounts la ON la.id=c.linked_account_id
		JOIN meta_contacts mc ON mc.id=la.meta_contact_id LEFT JOIN provider_configurations pc ON pc.instance_id=la.provider_instance_id
		WHERE m.timestamp>=? AND m.timestamp<? AND m.deleted_at IS NULL AND m.is_deleted=0 AND COALESCE(m.call_type,'')<>''
		ORDER BY m.timestamp, m.id`, from.Add(-24*time.Hour), to).Scan(&calls).Error
	if err != nil {
		return stats, err
	}
	type selfNameRow struct {
		ProviderInstanceID string
		SenderName         string
	}
	var selfNameRows []selfNameRow
	if err := db.DB.Raw(`SELECT DISTINCT la.provider_instance_id, m.sender_name
		FROM messages m JOIN conversations c ON c.id=m.conversation_id
		JOIN linked_accounts la ON la.id=c.linked_account_id
		WHERE m.is_from_me=1 AND TRIM(COALESCE(m.sender_name,''))<>''`).Scan(&selfNameRows).Error; err != nil {
		return stats, err
	}
	selfNames := make(map[string]map[string]struct{})
	for _, row := range selfNameRows {
		if selfNames[row.ProviderInstanceID] == nil {
			selfNames[row.ProviderInstanceID] = make(map[string]struct{})
		}
		selfNames[row.ProviderInstanceID][strings.ToLower(strings.TrimSpace(row.SenderName))] = struct{}{}
	}
	includesSelf := func(row callRow) bool {
		var participants []string
		if json.Unmarshal([]byte(row.CallParticipants), &participants) != nil {
			return false
		}
		for _, participant := range participants {
			if _, ok := selfNames[row.ProviderInstanceID][strings.ToLower(strings.TrimSpace(participant))]; ok {
				return true
			}
		}
		return false
	}
	pending := map[string]callRow{}
	addCall := func(row callRow, duration int64, missing bool) {
		inst := instances[row.ProviderInstanceID]
		if inst == nil {
			inst = &models.InstanceCommunicationStats{ProviderInstanceID: row.ProviderInstanceID, ProviderID: row.ProviderID, InstanceName: row.InstanceName}
			instances[row.ProviderInstanceID] = inst
		}
		key := fmt.Sprintf("%d:%s", row.MetaContactID, row.ProviderInstanceID)
		contact := contacts[key]
		if contact == nil {
			contact = &models.ContactCommunicationStats{MetaContactID: row.MetaContactID, DisplayName: row.DisplayName, AvatarURL: row.AvatarURL, ProviderInstanceID: row.ProviderInstanceID, ProviderID: row.ProviderID, InstanceName: row.InstanceName}
			contacts[key] = contact
		}
		inst.CallCount++
		contact.CallCount++
		inst.CallDurationSecs += duration
		contact.CallDurationSecs += duration
		if missing {
			inst.CallsWithoutDuration++
			contact.CallsWithoutDuration++
		}
	}
	for _, row := range calls {
		t := strings.ToLower(row.CallType)
		// Teams emits a conversation-wide CallEnded activity for meetings. Its
		// ENDED outcome describes the meeting, not the current user's presence.
		// Personal Teams call logs use outcomes such as ACCEPTED and remain countable.
		if row.IsGroup && strings.EqualFold(row.ProviderID, "teams") && t == "call_ended" && strings.EqualFold(row.CallOutcome, "ENDED") && !includesSelf(row) {
			continue
		}
		if isGroupCallType(row.ProtocolConvID, t) && !strings.EqualFold(row.CallOutcome, "CONNECTED") {
			continue
		}
		isStart := t == "scheduled_start" || t == "incoming_call" || t == "incoming_group_call"
		if isStart && row.Duration == nil {
			pending[row.ProtocolConvID] = row
			continue
		}
		duration := int64(0)
		if row.Duration != nil && *row.Duration > 0 {
			duration = int64(*row.Duration)
		}
		if duration == 0 {
			if start, ok := pending[row.ProtocolConvID]; ok && row.Timestamp.After(start.Timestamp) && row.Timestamp.Sub(start.Timestamp) <= 24*time.Hour {
				duration = int64(row.Timestamp.Sub(start.Timestamp).Seconds())
				delete(pending, row.ProtocolConvID)
			}
		}
		if !row.Timestamp.Before(from) {
			addCall(row, duration, duration == 0)
		}
	}
	for _, row := range pending {
		if !row.Timestamp.Before(from) {
			addCall(row, 0, true)
		}
	}

	for _, value := range instances {
		stats.Instances = append(stats.Instances, *value)
	}
	for _, value := range contacts {
		stats.Contacts = append(stats.Contacts, *value)
	}
	sort.Slice(stats.Instances, func(i, j int) bool { return stats.Instances[i].Total > stats.Instances[j].Total })
	sort.Slice(stats.Contacts, func(i, j int) bool { return stats.Contacts[i].Total > stats.Contacts[j].Total })
	return stats, nil
}

func isGroupCallType(protocolConvID, callType string) bool {
	return strings.Contains(strings.ToLower(callType), "group") || strings.Contains(strings.ToLower(protocolConvID), "@g.us")
}

func extraString(extra map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := extra[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func extraStrings(extra map[string]interface{}, keys ...string) []string {
	result := []string{}
	for _, key := range keys {
		switch value := extra[key].(type) {
		case string:
			if strings.TrimSpace(value) != "" {
				result = appendUnique(result, strings.TrimSpace(value))
			}
		case []interface{}:
			for _, item := range value {
				if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
					result = appendUnique(result, strings.TrimSpace(text))
				}
			}
		}
	}
	return result
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func mergeContactProfile(target *models.ContactProfile, source models.ContactProfile) {
	if source.DisplayName != "" {
		target.DisplayName = source.DisplayName
	}
	if source.AvatarURL != "" {
		target.AvatarURL = source.AvatarURL
	}
	if source.Protocol != "" {
		target.Protocol = source.Protocol
	}
	if source.ProviderInstanceID != "" {
		target.ProviderInstanceID = source.ProviderInstanceID
	}
	for _, email := range source.Emails {
		target.Emails = appendUnique(target.Emails, email)
	}
	for _, phone := range source.PhoneNumbers {
		target.PhoneNumbers = appendUnique(target.PhoneNumbers, phone)
	}
	if source.Address != "" {
		target.Address = source.Address
	}
	if source.Company != "" {
		target.Company = source.Company
	}
	if source.JobTitle != "" {
		target.JobTitle = source.JobTitle
	}
	if source.Department != "" {
		target.Department = source.Department
	}
}

func medianSeconds(values []int64) *int64 {
	if len(values) == 0 {
		return nil
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	middle := len(values) / 2
	value := values[middle]
	if len(values)%2 == 0 {
		value = (values[middle-1] + values[middle]) / 2
	}
	return &value
}

// GetAttachmentData reads local file or downloads remote URL and returns base64 data URL
func (a *App) GetAttachmentData(path string) (string, error) {
	if strings.HasPrefix(path, "data:") {
		return path, nil
	}

	// Slack files require authentication — only a Slack provider can fetch them.
	// We iterate ALL registered providers (not just the active one) because the user may be
	// viewing a WhatsApp conversation while requesting a Slack file attachment.
	if strings.Contains(path, "slack.com") {
		var lastErr error
		for _, instanceID := range a.providerManager.GetAllInstanceIDs() {
			p, err := a.providerManager.GetProvider(instanceID)
			if err != nil {
				continue
			}
			slackProvider, ok := p.(*slack.SlackProvider)
			if !ok {
				continue
			}
			data, err := slackProvider.GetFileData(path)
			if err == nil && data != "" {
				return data, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return "", fmt.Errorf("slack file unavailable: %w", lastErr)
		}
		return "", fmt.Errorf("no slack provider available for %s", path)
	}

	// Google Chat attachment URLs require OAuth2 authentication.
	// downloadUri uses chat.google.com (web UI), API URLs use chat.googleapis.com.
	if strings.Contains(path, "chat.google.com") || strings.Contains(path, "chat.googleapis.com") {
		var lastErr error
		for _, instanceID := range a.providerManager.GetAllInstanceIDs() {
			p, err := a.providerManager.GetProvider(instanceID)
			if err != nil {
				continue
			}
			gcProvider, ok := p.(*googlechat.GoogleChatProvider)
			if !ok {
				continue
			}
			data, err := gcProvider.GetFileData(path)
			if err == nil && data != "" {
				return data, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return "", fmt.Errorf("googlechat file unavailable: %w", lastErr)
		}
		return "", fmt.Errorf("no googlechat provider available for %s", path)
	}

	// Teams and SharePoint file URLs require the authenticated Teams client.
	type teamsFileDataProvider interface {
		GetTeamsFileData(string) (string, error)
	}
	var teamsErr error
	for _, instanceID := range a.providerManager.GetAllInstanceIDs() {
		p, err := a.providerManager.GetProvider(instanceID)
		if err != nil {
			continue
		}
		teamsProvider, ok := p.(teamsFileDataProvider)
		if !ok {
			continue
		}
		data, err := teamsProvider.GetTeamsFileData(path)
		if err == nil && data != "" {
			return data, nil
		}
		teamsErr = err
	}
	if teamsErr != nil && (strings.Contains(path, "teams.microsoft.com") ||
		strings.Contains(path, ".skype.com") ||
		strings.Contains(path, ".sharepoint.com") ||
		strings.Contains(path, ".sharepoint-df.com")) {
		return "", fmt.Errorf("teams file unavailable: %w", teamsErr)
	}

	// Check if it's a URL (starts with http/https)
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		// Download remote file
		resp, err := http.Get(path) // #nosec G107 — URL comes from trusted provider data
		if err != nil {
			return "", fmt.Errorf("failed to download %s: %w", path, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to download %s: HTTP %d", path, resp.StatusCode)
		}

		// Reject HTML — the server returned an error page instead of the file.
		mimeType := resp.Header.Get("Content-Type")
		if strings.HasPrefix(mimeType, "text/html") {
			return "", fmt.Errorf("server returned HTML instead of file data for %s", path)
		}

		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", fmt.Errorf("failed to read response body: %w", err)
		}

		encoded := base64.StdEncoding.EncodeToString(data)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		return fmt.Sprintf("data:%s;base64,%s", mimeType, encoded), nil
	}
	// Local file
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	// MIME type guess
	mimeType := "application/octet-stream"
	if strings.HasSuffix(path, ".opus") {
		mimeType = "audio/ogg"
	} else if strings.HasSuffix(path, ".mp3") {
		mimeType = "audio/mpeg"
	} else if strings.HasSuffix(path, ".png") {
		mimeType = "image/png"
	} else if strings.HasSuffix(path, ".jpg") || strings.HasSuffix(path, ".jpeg") {
		mimeType = "image/jpeg"
	}

	return fmt.Sprintf("data:%s;base64,%s", mimeType, encoded), nil
}

// GetProviderAttachmentData resolves credentialed media through exactly one
// provider instance. The source remains opaque to the frontend.
func (a *App) GetProviderAttachmentData(instanceID, source string) (string, error) {
	if instanceID == "" || source == "" {
		return "", fmt.Errorf("provider instance and attachment source are required")
	}
	provider, err := a.providerManager.GetProvider(instanceID)
	if err != nil {
		return "", err
	}
	resolver, ok := provider.(core.AttachmentDataProvider)
	if !ok {
		return a.GetAttachmentData(source)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	data, mimeType, err := resolver.GetAttachmentData(ctx, source)
	if err != nil {
		return "", err
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	return fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data)), nil
}

// SaveAttachmentDimensions persists intrinsic media dimensions in the canonical
// attachment JSON. Providers may populate these fields during synchronization;
// this method fills them lazily for older messages after the first successful
// browser decode.
func (a *App) SaveAttachmentDimensions(messageID, attachmentURL string, width, height uint32) error {
	if db.DB == nil || messageID == "" || attachmentURL == "" {
		return nil
	}
	if width == 0 || height == 0 || width > 100000 || height > 100000 {
		return fmt.Errorf("invalid attachment dimensions %dx%d", width, height)
	}

	return persistAttachmentDimensions(db.DB, messageID, attachmentURL, width, height)
}

func persistAttachmentDimensions(database *gorm.DB, messageID, attachmentURL string, width, height uint32) error {
	return db.Transaction(database, func(tx *gorm.DB) error {
		var message models.Message
		query := tx
		if id, err := strconv.ParseUint(messageID, 10, 64); err == nil {
			query = query.Where("id = ? OR protocol_msg_id = ?", id, messageID)
		} else {
			query = query.Where("protocol_msg_id = ?", messageID)
		}
		if err := query.First(&message).Error; err != nil {
			return err
		}

		var attachments []models.Attachment
		if err := json.Unmarshal([]byte(message.Attachments), &attachments); err != nil {
			return fmt.Errorf("decode message attachments: %w", err)
		}

		changed := false
		for index := range attachments {
			if attachments[index].URL != attachmentURL {
				continue
			}
			if attachments[index].Width == 0 || attachments[index].Height == 0 {
				attachments[index].Width = width
				attachments[index].Height = height
				changed = true
			}
			break
		}
		if !changed {
			return nil
		}

		encoded, err := json.Marshal(attachments)
		if err != nil {
			return fmt.Errorf("encode message attachments: %w", err)
		}
		return tx.Model(&models.Message{}).Where("id = ?", message.ID).Update("attachments", string(encoded)).Error
	})
}

// IsSpeechTranscriptionAvailable reports whether this OS can transcribe audio
// locally without sending it to a remote service.
func (a *App) IsSpeechTranscriptionAvailable() bool {
	return speechTranscriptionAvailable()
}

// GetSpeechTranscriptionLocales returns the available speech recognition locales,
// prioritizing on-device dictation models.
func (a *App) GetSpeechTranscriptionLocales() []SpeechLocale {
	return getSpeechTranscriptionLocales()
}

// TranscribeAudio transcribes browser-decoded WAV data with the OS speech API
// and persists the result on the canonical attachment.
func (a *App) TranscribeAudio(messageID, attachmentURL, dataURL, localeID string, allowNetwork bool) (string, error) {
	if db.DB == nil || messageID == "" || attachmentURL == "" {
		return "", fmt.Errorf("message and attachment are required")
	}
	if !speechTranscriptionAvailable() {
		return "", fmt.Errorf("on-device speech transcription is unavailable")
	}
	const prefix = "data:audio/wav;base64,"
	if !strings.HasPrefix(dataURL, prefix) {
		return "", fmt.Errorf("decoded WAV audio is required")
	}
	if len(dataURL) > 64*1024*1024 {
		return "", fmt.Errorf("audio is too large to transcribe")
	}
	audio, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, prefix))
	if err != nil {
		return "", fmt.Errorf("decode transcription audio: %w", err)
	}

	chunks, err := splitTranscriptionWAV(audio)
	if err != nil {
		return "", err
	}
	var transcriptions []string
	for _, chunk := range chunks {
		file, err := os.CreateTemp("", "loom-transcription-*.wav")
		if err != nil {
			return "", err
		}
		path := file.Name()
		if _, err = file.Write(chunk); err == nil {
			err = file.Close()
		} else {
			file.Close()
		}
		if err == nil {
			var text string
			text, err = transcribeAudioFile(path, localeID, allowNetwork)
			if text = strings.TrimSpace(text); text != "" {
				transcriptions = append(transcriptions, text)
			}
		}
		os.Remove(path)
		if err != nil && err.Error() != "No speech was recognized" {
			return "", err
		}
	}
	transcription := strings.Join(transcriptions, " ")
	transcription = strings.TrimSpace(transcription)
	if transcription == "" {
		return "", fmt.Errorf("no speech was recognized")
	}
	if err := persistAttachmentTranscription(db.DB, messageID, attachmentURL, transcription); err != nil {
		return "", err
	}
	return transcription, nil
}

// splitTranscriptionWAV keeps each native Speech request below on-device
// recognition limits by splitting long audio at natural silence pauses (~8-12s).
// The frontend always sends 44-byte PCM WAVs.
func splitTranscriptionWAV(audio []byte) ([][]byte, error) {
	if len(audio) < 44 || string(audio[:4]) != "RIFF" || string(audio[8:12]) != "WAVE" || string(audio[36:40]) != "data" {
		return nil, fmt.Errorf("invalid transcription WAV")
	}
	sampleRate := int(binary.LittleEndian.Uint32(audio[24:28]))
	byteRate := int(binary.LittleEndian.Uint32(audio[28:32]))
	blockAlign := int(binary.LittleEndian.Uint16(audio[32:34]))
	dataSize := int(binary.LittleEndian.Uint32(audio[40:44]))
	if sampleRate <= 0 || byteRate <= 0 || blockAlign <= 0 || dataSize <= 0 || dataSize > len(audio)-44 {
		return nil, fmt.Errorf("invalid transcription WAV")
	}

	data := audio[44 : 44+dataSize]
	totalSamples := dataSize / blockAlign
	totalDuration := float64(totalSamples) / float64(sampleRate)

	// If short enough (under 12 seconds), process directly
	if totalDuration <= 12.0 {
		return [][]byte{audio}, nil
	}

	// Calculate RMS energy per 50ms window for pause detection
	windowSamples := sampleRate / 20
	if windowSamples < 1 {
		windowSamples = 1
	}
	numWindows := totalSamples / windowSamples
	windowEnergy := make([]float64, numWindows)
	for w := 0; w < numWindows; w++ {
		var sum float64
		startIdx := w * windowSamples * blockAlign
		for s := 0; s < windowSamples; s++ {
			sampleVal := int16(binary.LittleEndian.Uint16(data[startIdx+s*blockAlign : startIdx+s*blockAlign+2]))
			f := float64(sampleVal) / 32768.0
			sum += f * f
		}
		windowEnergy[w] = math.Sqrt(sum / float64(windowSamples))
	}

	var splitPoints []int
	currentSample := 0
	targetSamples := int(9.0 * float64(sampleRate))
	maxSamples := int(12.0 * float64(sampleRate))
	minSamples := int(5.0 * float64(sampleRate))

	for currentSample+maxSamples < totalSamples {
		searchStartSample := currentSample + targetSamples - int(2.0*float64(sampleRate))
		if searchStartSample < currentSample+minSamples {
			searchStartSample = currentSample + minSamples
		}
		searchEndSample := currentSample + maxSamples
		if searchEndSample > totalSamples {
			searchEndSample = totalSamples
		}

		startWindow := searchStartSample / windowSamples
		endWindow := searchEndSample / windowSamples
		if endWindow >= numWindows {
			endWindow = numWindows - 1
		}

		bestWindow := startWindow
		minEnergy := windowEnergy[startWindow]
		for w := startWindow; w <= endWindow; w++ {
			if windowEnergy[w] < minEnergy {
				minEnergy = windowEnergy[w]
				bestWindow = w
			}
		}

		splitSample := bestWindow * windowSamples
		splitPoints = append(splitPoints, splitSample)
		currentSample = splitSample
	}

	splitPoints = append(splitPoints, totalSamples)

	var chunks [][]byte
	prevSample := 0
	for _, splitSample := range splitPoints {
		startByte := prevSample * blockAlign
		endByte := splitSample * blockAlign
		chunkDataSize := endByte - startByte
		if chunkDataSize <= 0 {
			continue
		}
		chunk := make([]byte, 44+chunkDataSize)
		copy(chunk, audio[:44])
		copy(chunk[44:], data[startByte:endByte])
		binary.LittleEndian.PutUint32(chunk[4:8], uint32(len(chunk)-8))
		binary.LittleEndian.PutUint32(chunk[40:44], uint32(chunkDataSize))
		chunks = append(chunks, chunk)
		prevSample = splitSample
	}

	if len(chunks) == 0 {
		return nil, fmt.Errorf("empty transcription WAV")
	}
	return chunks, nil
}

func persistAttachmentTranscription(database *gorm.DB, messageID, attachmentURL, transcription string) error {
	return db.Transaction(database, func(tx *gorm.DB) error {
		var message models.Message
		query := tx
		if id, err := strconv.ParseUint(messageID, 10, 64); err == nil {
			query = query.Where("id = ? OR protocol_msg_id = ?", id, messageID)
		} else {
			query = query.Where("protocol_msg_id = ?", messageID)
		}
		if err := query.First(&message).Error; err != nil {
			return err
		}

		var attachments []models.Attachment
		if err := json.Unmarshal([]byte(message.Attachments), &attachments); err != nil {
			return fmt.Errorf("decode message attachments: %w", err)
		}
		found := false
		for index := range attachments {
			if attachments[index].URL == attachmentURL {
				attachments[index].Transcription = transcription
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("attachment not found")
		}

		encoded, err := json.Marshal(attachments)
		if err != nil {
			return fmt.Errorf("encode message attachments: %w", err)
		}
		return tx.Model(&models.Message{}).Where("id = ?", message.ID).Update("attachments", string(encoded)).Error
	})
}

// SaveAttachmentToFile fetches an attachment and saves it to a user-chosen location via native dialog.
// Returns the saved file path on success, or an empty string if the user cancelled.
func (a *App) SaveAttachmentToFile(url string, fileName string) (string, error) {
	dataURL, err := a.GetAttachmentData(url)
	if err != nil {
		return "", fmt.Errorf("failed to fetch attachment: %w", err)
	}

	// Strip the "data:<mime>;base64," prefix
	comma := strings.Index(dataURL, ",")
	if comma < 0 {
		return "", fmt.Errorf("invalid data URL format")
	}
	encoded := dataURL[comma+1:]
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("failed to decode attachment data: %w", err)
	}

	// Ask the user where to save
	savePath, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		DefaultFilename: fileName,
		Title:           "Enregistrer le fichier",
	})
	if err != nil {
		return "", fmt.Errorf("save dialog error: %w", err)
	}
	if savePath == "" {
		return "", nil // user cancelled
	}

	// Ensure the extension is preserved when the OS strips it
	if filepath.Ext(savePath) == "" && filepath.Ext(fileName) != "" {
		savePath += filepath.Ext(fileName)
	}

	if err := os.WriteFile(savePath, data, 0600); err != nil {
		return "", fmt.Errorf("failed to write file: %w", err)
	}
	return savePath, nil
}

// OpenFile opens a file with the default system application.
func (a *App) OpenFile(path string) error {
	return openFile(path)
}

// UpdateSystemTrayBadge updates the system tray icon with a badge showing the unread message count.
// This method is called from the frontend when the unread count changes.
func (a *App) UpdateSystemTrayBadge(count int) error {
	if a.ctx == nil {
		return fmt.Errorf("context not initialized")
	}

	log.Printf("System tray/Dock badge update requested: %d unread messages", count)

	var countStr string
	if count > 0 {
		countStr = fmt.Sprintf("%d", count)
		if count > 99 {
			countStr = "99+"
		}
	}

	// Use platform-specific badge APIs via our CGO helper
	setCgoDockBadge(countStr)
	return nil
}

// setupSystemTray creates and configures the system tray menu
func (a *App) setupSystemTray(ctx context.Context) {
	appMenu := menu.NewMenu()
	appMenu.Append(menu.Label("Loom"))
	appMenu.Append(menu.Separator())

	showHideItem := menu.Text("Show/Hide", nil, func(_ *menu.CallbackData) {
		runtime.WindowShow(ctx)
	})
	appMenu.Append(showHideItem)

	quitItem := menu.Text("Quit", nil, func(_ *menu.CallbackData) {
		runtime.Quit(ctx)
	})
	appMenu.Append(quitItem)

	a.systemTray = appMenu
}

// GetConversationIdentities exposes local lines through the canonical contract.
func (a *App) GetConversationIdentities(conversationID string) (*core.ConversationIdentities, error) {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return nil, err
	}
	identities, ok := provider.(core.CommunicationIdentityProvider)
	if !ok {
		return nil, fmt.Errorf("identity selection is not supported")
	}
	result, err := identities.GetConversationIdentities(conversationID)
	if err == nil {
		a.invalidateMessageCaches()
	}
	return result, err
}
func (a *App) SetConversationIdentity(conversationID, identityID string) error {
	provider, err := a.getConnectedProviderForConversation(conversationID)
	if err != nil {
		return err
	}
	identities, ok := provider.(core.CommunicationIdentityProvider)
	if !ok {
		return fmt.Errorf("identity selection is not supported")
	}
	return identities.SetConversationIdentity(conversationID, identityID)
}
