package whatsapp

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"context"
	"fmt"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"gorm.io/gorm"
)

func (w *WhatsAppProvider) loadLastSyncTimestamp() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loadLastSyncTimestampLocked()
}

func (w *WhatsAppProvider) loadLastSyncTimestampLocked() {
	w.reactionCatchUpSince = nil
	if db.DB == nil {
		return
	}
	instanceID, _ := w.config["_instance_id"].(string)
	if instanceID == "" {
		w.log("WhatsApp: Cannot load last sync timestamp without an instance ID\n")
		return
	}

	var config models.ProviderConfiguration
	err := db.DB.Where("instance_id = ?", instanceID).First(&config).Error
	if err == nil && config.LastSyncAt != nil {
		w.lastSyncTimestamp = config.LastSyncAt
		startupTimestamp := *config.LastSyncAt
		w.reactionCatchUpSince = &startupTimestamp
		w.hadSyncAtStartup = true
		w.log("WhatsApp: Loaded last sync timestamp: %s\n", config.LastSyncAt.Format("2006-01-02 15:04:05"))
	} else {
		w.hadSyncAtStartup = false
		w.log("WhatsApp: No previous sync timestamp found (first sync)\n")
	}
}

func (w *WhatsAppProvider) saveLastSyncTimestamp(timestamp time.Time) {
	if db.DB == nil {
		return
	}
	instanceID := w.getInstanceId()
	if instanceID == "" {
		w.log("WhatsApp: Cannot save last sync timestamp without an instance ID\n")
		return
	}

	w.mu.Lock()
	w.lastSyncTimestamp = &timestamp
	w.mu.Unlock()

	var config models.ProviderConfiguration
	err := db.DB.Where("instance_id = ?", instanceID).First(&config).Error
	if err == nil {
		// Update existing
		config.LastSyncAt = &timestamp
		config.UpdatedAt = time.Now()
		if err := db.DB.Save(&config).Error; err != nil {
			w.log("WhatsApp: Failed to save last sync timestamp: %v\n", err)
		} else {
			w.log("WhatsApp: Saved last sync timestamp: %s\n", timestamp.Format("2006-01-02 15:04:05"))
		}
	} else {
		// Create new
		config = models.ProviderConfiguration{
			ProviderID:   "whatsapp",
			InstanceID:   instanceID,
			InstanceName: instanceID,
			IsActive:     true,
			LastSyncAt:   &timestamp,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
		if err := db.DB.Create(&config).Error; err != nil {
			w.log("WhatsApp: Failed to create provider configuration: %v\n", err)
		} else {
			w.log("WhatsApp: Created provider configuration with last sync timestamp: %s\n", timestamp.Format("2006-01-02 15:04:05"))
		}
	}
}

func (w *WhatsAppProvider) waitForConnection(ctx context.Context, timeout time.Duration) error {
	w.mu.RLock()
	client := w.client
	w.mu.RUnlock()
	if client == nil {
		return fmt.Errorf("client not initialized")
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		if client.IsConnected() && client.IsLoggedIn() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.ctx.Done():
			return fmt.Errorf("provider disconnected")
		case <-timer.C:
			if client.IsConnected() && client.IsLoggedIn() {
				return nil
			}
			return fmt.Errorf("timeout waiting for WhatsApp connection")
		case <-ticker.C:
		}
	}
}

func (w *WhatsAppProvider) SyncHistoryContext(ctx context.Context, since time.Time) error {
	w.mu.RLock()
	client := w.client
	w.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("client not initialized")
	}

	// Wait for WhatsApp connection and authentication before syncing history
	if err := w.waitForConnection(ctx, 20*time.Second); err != nil {
		w.log("WhatsApp: SyncHistoryContext failed waiting for connection: %v\n", err)
		return err
	}

	w.mu.RLock()
	lastSync := w.lastSyncTimestamp
	w.mu.RUnlock()

	if since.IsZero() || since.Before(time.Now().Add(-24*time.Hour)) {
		if lastSync != nil {
			since = *lastSync
			w.log("WhatsApp: Using last sync timestamp: %s\n", since.Format("2006-01-02 15:04:05"))
		} else {
			// First sync - sync from 30 days ago
			since = time.Now().Add(-30 * 24 * time.Hour)
			w.log("WhatsApp: First sync - syncing from 30 days ago: %s\n", since.Format("2006-01-02 15:04:05"))
		}
	}

	// Emit sync status event
	w.emitSyncStatus(core.SyncStatusFetchingHistory, fmt.Sprintf("Syncing history since %s...", since.Format("2006-01-02 15:04:05")), -1)

	w.log("WhatsApp: SyncHistory called for messages since %s\n", since.Format("2006-01-02 15:04:05"))

	// Reconnecting normally recovers offline events, but WhatsApp can omit reactions
	// that arrived while this linked device was asleep. Ask the primary phone for the
	// recent conversations explicitly so their authoritative reaction list is replayed.
	if db.DB != nil && client.IsConnected() && client.IsLoggedIn() {
		requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		repairSince := since
		if floor := time.Now().Add(-30 * 24 * time.Hour); repairSince.After(floor) {
			repairSince = floor
		}
		if err := w.requestHistorySince(requestCtx, repairSince, "wake history repair"); err != nil {
			w.log("WhatsApp: Wake history repair returned: %v\n", err)
			w.emitSyncStatus(core.SyncStatusError, "WhatsApp history recovery failed", -1)
			return fmt.Errorf("WhatsApp history recovery failed: %w", err)
		}
	}

	// On subsequent syncs, re-scan the lookback window so the contact list reflects any
	// messages that were stored in a prior HistorySync but never individually emitted. The
	// targeted phone request above repairs remote gaps; this pass refreshes local UI state.
	if lastSync != nil {
		go w.finishHistoryLookback()
	}

	return nil
}

func (w *WhatsAppProvider) SyncHistory(since time.Time) error {
	baseCtx := w.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return w.SyncHistoryContext(baseCtx, since)
}

// finishHistoryLookback closes the status transition opened by SyncHistory.
// Connection/offline-sync events have their own terminal transition, but a
// startup catch-up can begin after that completion and must not leave the last
// visible provider state at fetching_history forever.
func (w *WhatsAppProvider) finishHistoryLookback() {
	w.lookbackSync()
	w.emitSyncStatus(core.SyncStatusCompleted, "WhatsApp history is up to date", 100)
}

// SyncAllHistory performs the expensive, user-requested audit of the whole
// WhatsApp instance. Reconnecting recovers messages newer than our local tip;
// these on-demand requests additionally ask the primary phone for the 50
// messages preceding each conversation's local tip, which repairs holes in an
// otherwise partially delivered offline sync.
func (w *WhatsAppProvider) SyncAllHistory(since time.Time) error {
	if err := w.SyncHistory(since); err != nil {
		return err
	}
	if db.DB == nil {
		return nil
	}

	w.mu.RLock()
	client := w.client
	w.mu.RUnlock()
	if client == nil || !client.IsConnected() || !client.IsLoggedIn() {
		return fmt.Errorf("client is not connected")
	}

	// Peer history requests are device-to-device control messages. Asking for
	// history of the account's chat with itself can make WhatsApp echo those
	// control envelopes back as empty, freshly timestamped messages. Repair rows
	// created by older versions and never audit that synthetic conversation.
	selfConversationID := core.BuildConvID(w.getInstanceId(), client.Store.ID.ToNonAD().String())
	w.cleanupEmptySelfHistoryMessages(selfConversationID)

	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	if err := w.requestHistorySince(w.ctx, cutoff, "global history audit"); err != nil {
		return err
	}

	// A reply contains the exact ID and sender of its quoted source. Repair
	// recent references whose source row is absent even when the normal 50-item
	// history window fails to include that individual message.
	prefix := w.getInstanceId() + "::%"
	type missingQuote struct {
		ProtocolConvID string
		MessageID      string
		SenderID       string
	}
	var missingQuotes []missingQuote
	if queryErr := db.DB.Raw(`
		SELECT DISTINCT reply.protocol_conv_id,
			reply.quoted_message_id AS message_id,
			reply.quoted_sender_id AS sender_id
		FROM messages AS reply
		LEFT JOIN messages AS source
			ON source.protocol_conv_id = reply.protocol_conv_id
			AND source.protocol_msg_id = reply.quoted_message_id
		WHERE reply.protocol_conv_id LIKE ?
			AND reply.timestamp >= ?
			AND reply.quoted_message_id IS NOT NULL AND reply.quoted_message_id != ''
			AND reply.quoted_sender_id IS NOT NULL AND reply.quoted_sender_id != ''
			AND source.id IS NULL
		ORDER BY reply.timestamp DESC
		LIMIT 25`, prefix, cutoff).Scan(&missingQuotes).Error; queryErr != nil {
		w.log("WhatsApp: Failed to inspect missing quoted messages: %v\n", queryErr)
	} else {
		quotedRequested := 0
		for _, missing := range missingQuotes {
			if w.requestMissingQuotedMessage(missing.ProtocolConvID, missing.MessageID, missing.SenderID) {
				quotedRequested++
			}
		}
		if quotedRequested > 0 {
			w.log("WhatsApp: Requested %d missing quoted message(s)\n", quotedRequested)
		}
	}

	return nil
}

type historyAnchor struct {
	ProtocolConvID string
	ProtocolMsgID  string
	SenderID       string
	Timestamp      time.Time
	IsFromMe       bool
}

func (w *WhatsAppProvider) loadHistoryAnchors(since time.Time, selfConversationID string) ([]historyAnchor, error) {
	cutoff := since
	if cutoff.IsZero() {
		cutoff = time.Now().Add(-30 * 24 * time.Hour)
	}
	ranked := db.ForProvider(db.DB, w.getInstanceId()).Messages().
		Select("protocol_conv_id, protocol_msg_id, sender_id, timestamp, is_from_me, ROW_NUMBER() OVER (PARTITION BY protocol_conv_id ORDER BY timestamp DESC, id DESC) AS row_num").
		Where("protocol_conv_id != ? AND protocol_msg_id NOT LIKE 'call_%' AND is_deleted = ?", selfConversationID, false)
	var anchors []historyAnchor
	err := db.DB.Table("(?) AS ranked_messages", ranked).
		Select("protocol_conv_id, protocol_msg_id, sender_id, timestamp, is_from_me").
		Where("row_num = 1 AND timestamp >= ?", cutoff).Order("timestamp DESC").Scan(&anchors).Error
	return anchors, err
}

func (w *WhatsAppProvider) requestHistorySince(ctx context.Context, since time.Time, label string) error {
	w.mu.RLock()
	client := w.client
	w.mu.RUnlock()
	if client == nil || client.Store == nil || client.Store.ID == nil {
		return fmt.Errorf("client is not connected")
	}

	selfConversationID := core.BuildConvID(w.getInstanceId(), client.Store.ID.ToNonAD().String())
	anchors, err := w.loadHistoryAnchors(since, selfConversationID)
	if err != nil {
		return fmt.Errorf("load history anchors: %w", err)
	}
	w.log("WhatsApp: %s requesting recent history for %d conversations\n", label, len(anchors))
	requested, failed := 0, 0
	for _, anchor := range anchors {
		if ctx.Err() != nil {
			break
		}
		rawConvID := strings.TrimPrefix(anchor.ProtocolConvID, w.getInstanceId()+"::")
		chatJID, parseErr := types.ParseJID(rawConvID)
		if parseErr != nil {
			failed++
			continue
		}
		senderJID, _ := types.ParseJID(anchor.SenderID)
		if senderJID.Server == types.DefaultUserServer && client.Store.LIDs != nil {
			if lid, mapErr := client.Store.LIDs.GetLIDForPN(ctx, senderJID); mapErr == nil && !lid.IsEmpty() {
				senderJID = lid
			}
		}
		request := client.BuildHistorySyncRequest(&types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chatJID,
				Sender:   senderJID,
				IsFromMe: anchor.IsFromMe,
				IsGroup:  chatJID.Server == types.GroupServer,
			},
			ID:        types.MessageID(anchor.ProtocolMsgID),
			Timestamp: anchor.Timestamp,
		}, 50)
		if _, sendErr := client.SendPeerMessage(ctx, request); sendErr != nil {
			failed++
			w.log("WhatsApp: %s request failed for %s: %v\n", label, rawConvID, sendErr)
			continue
		}
		requested++
		time.Sleep(200 * time.Millisecond)
	}
	w.log("WhatsApp: %s sent %d requests (%d failed)\n", label, requested, failed)
	if requested == 0 && failed > 0 {
		return fmt.Errorf("all %d history requests failed", failed)
	}
	return nil
}

func isEmptyWhatsAppSelfHistoryArtifact(message models.Message, selfConversationID string) bool {
	return selfConversationID != "" &&
		message.ProtocolConvID == selfConversationID &&
		message.IsFromMe &&
		message.Body == "" &&
		message.Attachments == "" &&
		message.CallType == "" &&
		message.Poll == nil &&
		!message.IsDeleted
}

func (w *WhatsAppProvider) cleanupEmptySelfHistoryMessages(selfConversationID string) {
	if db.DB == nil || selfConversationID == "" {
		return
	}

	var candidates []models.Message
	if err := db.DB.Where("protocol_conv_id = ? AND is_from_me = ? AND body = '' AND attachments = '' AND call_type = '' AND (poll IS NULL OR poll = '') AND is_deleted = ?",
		selfConversationID, true, false).Find(&candidates).Error; err != nil {
		w.log("WhatsApp: Failed to inspect empty self-chat history rows: %v\n", err)
		return
	}
	artifacts := make([]models.Message, 0, len(candidates))
	ids := make([]uint, 0, len(candidates))
	for _, message := range candidates {
		if isEmptyWhatsAppSelfHistoryArtifact(message, selfConversationID) {
			artifacts = append(artifacts, message)
			ids = append(ids, message.ID)
		}
	}
	if len(ids) == 0 {
		return
	}

	// Clear any renderer-owned unread flags before removing the invisible rows.
	select {
	case w.eventChan <- core.MessageBatchEvent{
		InstanceID:     w.getInstanceId(),
		ConversationID: selfConversationID,
		Messages:       artifacts,
		IsHistorical:   true,
		ForceRead:      true,
	}:
	case <-w.ctx.Done():
		return
	}

	if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		return tx.Unscoped().Where("id IN ?", ids).Delete(&models.Message{}).Error
	}); err != nil {
		w.log("WhatsApp: Failed to remove empty self-chat history rows: %v\n", err)
		return
	}
	w.log("WhatsApp: Removed %d empty self-chat history artifacts from %s\n", len(ids), selfConversationID)
}

// lookbackSync re-emits the most recent message per conversation for those that had
// activity in the last 24 hours. This keeps contact-list previews and unread counts
// consistent after a sync that only delivered partial history via HistorySync events.
func (w *WhatsAppProvider) lookbackSync() {
	if db.DB == nil {
		return
	}

	lookbackSince := time.Now().Add(-24 * time.Hour)

	type convRow struct {
		ProtocolConvID string
	}
	var rows []convRow
	scope := db.ForProvider(db.DB, w.getInstanceId())
	scope.Messages().
		Select("DISTINCT protocol_conv_id").
		Where("protocol_conv_id != '' AND timestamp > ?", lookbackSince).
		Scan(&rows)
	// A reaction can be newer than the message it targets. Include those
	// conversations so an own reaction on an older message can repair the local
	// read boundary after restart as well.
	var reactionRows []convRow
	scope.Messages().
		Select("DISTINCT messages.protocol_conv_id").
		Joins("JOIN reactions ON reactions.message_id = messages.id").
		Where("messages.protocol_conv_id != '' AND reactions.created_at > ?", lookbackSince).
		Scan(&reactionRows)
	seen := make(map[string]struct{}, len(rows)+len(reactionRows))
	for _, row := range rows {
		seen[row.ProtocolConvID] = struct{}{}
	}
	for _, row := range reactionRows {
		if _, exists := seen[row.ProtocolConvID]; !exists {
			rows = append(rows, row)
			seen[row.ProtocolConvID] = struct{}{}
		}
	}

	w.log("WhatsApp: lookbackSync: triggering contacts refresh for %d recent conversations\n", len(rows))
	for _, row := range rows {
		w.emitStoredReadThroughOwnMessage(row.ProtocolConvID)
	}

	if len(rows) > 0 {
		// Emit a single refresh event instead of one MessageEvent per conversation.
		// MessageEvents would go through registerIncomingMessage on the frontend and be
		// incorrectly marked as unread (no ConversationReadStatusEvent exists for WhatsApp).
		// A contacts-refresh triggers GetAllLastMessages() which reads from DB directly.
		select {
		case w.eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "sync_complete"}:
		default:
		}
	}
}

// emitStoredReadThroughOwnMessage repairs stale local unread state even when
// WhatsApp does not resend an already-consumed HistorySync payload. The read
// store is bounded to the same per-conversation scale as this query.
func (w *WhatsAppProvider) emitStoredReadThroughOwnMessage(conversationID string) {
	if db.DB == nil || conversationID == "" {
		return
	}
	var messages []models.Message
	if err := db.DB.Preload("Reactions").Where("protocol_conv_id = ? AND deleted_at IS NULL", conversationID).
		Order("timestamp DESC").Limit(maxMessagesPerConversation).Find(&messages).Error; err != nil || len(messages) == 0 {
		return
	}
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	messages = w.historyMessagesReadThroughOwnActivity(messages)
	if len(messages) == 0 {
		return
	}
	event := core.MessageBatchEvent{
		InstanceID:     w.getInstanceId(),
		ConversationID: conversationID,
		Messages:       messages,
		IsHistorical:   true,
		ForceRead:      true,
	}
	// This is a correctness repair, not a best-effort UI refresh. In particular,
	// a reconnect can fill the provider queue with history batches whose stale
	// unread cursor this event is meant to override. Wait for the listener to
	// accept it instead of silently retaining the stale unread state.
	select {
	case w.eventChan <- event:
	case <-w.ctx.Done():
	}
}

// convertHistoryReactions converts WhatsApp reaction data from history sync to our Reaction model.
func (w *WhatsAppProvider) convertHistoryReactions(reactions []*waProto.Reaction, messageID string) []models.Reaction {
	converted, _ := w.historyReactionSnapshot(reactions, messageID, "")
	return converted
}

func (w *WhatsAppProvider) historyReactionSnapshot(reactions []*waProto.Reaction, messageID, conversationID string) ([]models.Reaction, []core.ReactionEvent) {
	if len(reactions) == 0 {
		return nil, nil
	}

	rows := make([]models.Reaction, 0, len(reactions))
	converted := make([]core.ReactionEvent, 0, len(reactions))
	for _, reaction := range reactions {
		if reaction == nil {
			continue
		}

		// Get the reaction key to identify the sender
		key := reaction.GetKey()
		if key == nil {
			w.log("WhatsApp: Reaction has no key, skipping\n")
			continue
		}

		// Extract sender information
		senderJID := key.GetFromMe()
		var userID string
		if senderJID {
			// Reaction from current user
			w.mu.RLock()
			if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
				userID = w.client.Store.ID.String()
			}
			w.mu.RUnlock()
		} else {
			// Reaction from another user - get participant ID
			participantJID := key.GetParticipant()
			if participantJID != "" {
				userID = participantJID
			} else {
				// For 1-on-1 chats, the sender might be in the RemoteJID
				remoteJID := key.GetRemoteJID()
				if remoteJID != "" {
					userID = remoteJID
				}
			}
		}

		if userID == "" {
			w.log("WhatsApp: Could not determine user ID for reaction, skipping\n")
			continue
		}
		userID = w.canonicalReactionUserID(userID)

		// Get emoji text
		emoji := reaction.GetText()

		// Get timestamp
		timestampMS := reaction.GetSenderTimestampMS()
		timestamp := time.Unix(0, timestampMS*int64(time.Millisecond))

		w.log("WhatsApp: Converting history reaction: user=%s, emoji=%s, timestamp=%v\n", userID, emoji, timestamp)
		if emoji != "" {
			rows = append(rows, models.Reaction{UserID: userID, Emoji: emoji, CreatedAt: timestamp, UpdatedAt: timestamp})
		}

		converted = append(converted, core.ReactionEvent{
			InstanceID: w.getInstanceId(), ConversationID: conversationID, MessageID: messageID,
			UserID: userID, Emoji: emoji, Added: emoji != "", Historical: true, Timestamp: timestamp.Unix(),
		})
	}

	return rows, converted
}

// convertMessageStatus converts WhatsApp message status from history sync to MessageReceipt models.
// Status values: ERROR=0, PENDING=1, SERVER_ACK=2, DELIVERY_ACK=3, READ=4, PLAYED=5
func (w *WhatsAppProvider) convertMessageStatus(status waProto.WebMessageInfo_Status, messageID string, conversationID string, messageTimestamp time.Time) []models.MessageReceipt {
	// Only create receipts for delivered or read status
	// For 1-on-1 chats, we create a receipt for the other participant
	// For group chats, we would need participant info which isn't available in status alone

	if status != waProto.WebMessageInfo_DELIVERY_ACK && status != waProto.WebMessageInfo_READ && status != waProto.WebMessageInfo_PLAYED {
		// Status is ERROR, PENDING, or SERVER_ACK - no receipts to create
		return nil
	}

	// Determine receipt type
	var receiptType string
	if status == waProto.WebMessageInfo_READ || status == waProto.WebMessageInfo_PLAYED {
		receiptType = "read"
	} else if status == waProto.WebMessageInfo_DELIVERY_ACK {
		receiptType = "delivery"
	}

	// For 1-on-1 chats, extract the other participant's ID from conversation ID
	// For group chats, we can't determine individual participants from status alone
	// so we skip creating receipts (they would need to come from individual receipt events)

	// Check if this is a group chat (ends with @g.us)
	if len(conversationID) > 5 && conversationID[len(conversationID)-5:] == "@g.us" {
		// Group chat - we can't determine individual participants from status alone
		// Skip creating receipts for groups from history sync status
		w.log("WhatsApp: Skipping receipt creation for group chat %s (status: %v)\n", conversationID, status)
		return nil
	}

	// 1-on-1 chat - create a receipt for the other participant
	userID := conversationID

	// Use message timestamp as receipt timestamp (we don't have exact receipt time from status)
	receipt := models.MessageReceipt{
		UserID:      userID,
		ReceiptType: receiptType,
		Timestamp:   messageTimestamp,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	w.log("WhatsApp: Created %s receipt for message %s from status %v\n", receiptType, messageID, status)

	return []models.MessageReceipt{receipt}
}
