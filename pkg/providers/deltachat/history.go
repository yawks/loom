package deltachat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func number(id uint32) string { return strconv.FormatUint(uint64(id), 10) }

// Chat and contact numeric IDs are independent in core. LinkedAccounts here
// represent chats, never people; they must not alias message SenderIDs.
func chatAccountID(id uint32) string        { return "chat-" + number(id) }
func (p *Provider) convID(id uint32) string { return core.BuildConvID(p.instanceID, number(id)) }
func (p *Provider) msgID(id uint32) string  { return core.BuildConvID(p.instanceID, "msg-"+number(id)) }

func (p *Provider) parseID(value string, message bool) (uint32, error) {
	raw := value
	if strings.Contains(value, "::") {
		prefix := p.instanceID + "::"
		if !strings.HasPrefix(value, prefix) {
			return 0, errors.New("deltachat: identifier belongs to another provider")
		}
		raw = strings.TrimPrefix(value, prefix)
	}
	if message {
		if !strings.HasPrefix(raw, "msg-") {
			return 0, errors.New("deltachat: invalid message identifier")
		}
		raw = strings.TrimPrefix(raw, "msg-")
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || n == 0 {
		return 0, errors.New("deltachat: invalid identifier")
	}
	return uint32(n), nil
}

func chatItems(rpc *dc.Rpc, account uint32) ([]*dc.ChatListItemFetchResultChatListItem, error) {
	var out []*dc.ChatListItemFetchResultChatListItem
	for _, flags := range []uint32{dc.ChatListFlagNoSpecials, dc.ChatListFlagNoSpecials | dc.ChatListFlagArchivedOnly} {
		ids, err := rpc.GetChatlistEntries(account, &flags, nil, nil)
		if err != nil {
			return nil, err
		}
		for start := 0; start < len(ids); start += 100 {
			batch := ids[start:min(start+100, len(ids))]
			items, err := rpc.GetChatlistItemsByEntries(account, batch)
			if err != nil {
				return nil, err
			}
			for _, id := range batch {
				switch item := items[number(id)].(type) {
				case *dc.ChatListItemFetchResultChatListItem:
					out = append(out, item)
				case *dc.ChatListItemFetchResultError:
					return nil, fmt.Errorf("deltachat: chat %d: %s", id, item.Error)
				default:
					return nil, fmt.Errorf("deltachat: missing chat %d", id)
				}
			}
		}
	}
	return out, nil
}

func (p *Provider) GetContacts() ([]models.LinkedAccount, error) {
	rpc, account, cancel, err := p.session(30 * time.Second)
	if err != nil {
		return nil, err
	}
	defer cancel()
	items, err := chatItems(rpc, account)
	if err != nil {
		return nil, err
	}
	out := make([]models.LinkedAccount, 0, len(items))
	for _, item := range items {
		avatar, avatarErr := p.avatarDataURL(item.AvatarPath)
		if avatarErr != nil && db.ContactStore != nil {
			if cached, ok := db.ContactStore.FindByProviderUser(p.instanceID, chatAccountID(item.Id)); ok {
				avatar = cached.AvatarURL
			}
		}
		out = append(out, models.LinkedAccount{Protocol: "deltachat", ProviderInstanceID: p.instanceID, UserID: chatAccountID(item.Id),
			Username: item.Name, AvatarURL: avatar, IsGroup: item.ChatType != dc.ChatTypeSingle, ConversationID: p.convID(item.Id), Status: "offline"})
	}
	return out, nil
}

func (p *Provider) SyncHistory(_ time.Time) error {
	p.mu.RLock()
	ctx := p.ctx
	p.mu.RUnlock()
	if ctx == nil {
		return errors.New("deltachat: disconnected")
	}
	return p.SyncHistoryContext(ctx, time.Time{})
}
func (p *Provider) SyncHistoryContext(ctx context.Context, _ time.Time) error {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	// Always enumerate the imported local history, regardless of Loom's default
	// lookback. The relay is not an archive, and old backup messages matter.
	p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, Status: core.SyncStatusFetchingHistory, Message: "Importing Delta Chat profile history"})
	err := p.syncChats(ctx, map[uint32]bool{0: true}, nil)
	status, message := core.SyncStatusCompleted, "Delta Chat synchronization complete"
	if err != nil {
		status, message = core.SyncStatusError, "Delta Chat synchronization failed: "+err.Error()
	}
	p.emit(ctx, core.SyncStatusEvent{InstanceID: p.instanceID, Status: status, Message: message, Progress: 100})
	return err
}

func (p *Provider) syncChats(ctx context.Context, dirty map[uint32]bool, refresh map[uint32]map[uint32]bool) error {
	rpc, account, cancel, err := p.session(10 * time.Minute)
	if err != nil {
		return err
	}
	defer cancel()
	// Bound both cancellation sources: app sync cancellation and engine lifetime.
	callCtx, callCancel := context.WithCancel(rpc.Context)
	stop := context.AfterFunc(ctx, callCancel)
	defer stop()
	defer callCancel()
	rpc.Context = callCtx
	items, err := chatItems(rpc, account)
	if err != nil {
		return err
	}
	selected := make([]*dc.ChatListItemFetchResultChatListItem, 0, len(items))
	for _, item := range items {
		if _, requested := dirty[item.Id]; !dirty[0] && !requested {
			continue
		}
		selected = append(selected, item)
	}
	conversations, err := p.persistChats(selected)
	if err != nil {
		return err
	}
	var snapshots []chatSnapshot
	for _, item := range selected {
		if err = callCtx.Err(); err != nil {
			return err
		}
		conversation := conversations[item.Id]
		// Sends can be persisted by the app while a core snapshot is in flight.
		// Only rows already present before that snapshot are deletion candidates.
		var highWater uint
		if err = db.ForProvider(db.DB, p.instanceID).MessagesForConversation(conversation.ProtocolConvID).
			Select("COALESCE(MAX(id), 0)").Scan(&highWater).Error; err != nil {
			return err
		}
		ids, err := rpc.GetMessageIds(account, item.Id, false, false)
		if err != nil {
			return err
		}
		work := make([]uint32, 0, len(ids))
		for _, id := range ids {
			_, known := p.readStates[p.msgID(id)]
			if dirty[0] || dirty[item.Id] || !known || refresh[item.Id][id] {
				work = append(work, id)
			}
		}
		for start := 0; start < len(work); start += 100 {
			batch := work[start:min(start+100, len(work))]
			loaded, err := rpc.GetMessages(account, batch)
			if err != nil {
				return err
			}
			var messages []models.Message
			fresh := make(map[string]bool)
			for _, id := range batch {
				item, ok := loaded[number(id)].(*dc.MessageLoadResultMessage)
				if !ok {
					return fmt.Errorf("deltachat: could not load message %d", id)
				}
				if item.ChatId != conversationChatID(conversation.ProtocolConvID) {
					return errors.New("deltachat: message returned for wrong chat")
				}
				msg := p.canonicalMessage(dc.Message(*item))
				msg.ConversationID = conversation.ID
				messages = append(messages, msg)
				fresh[msg.ProtocolMsgID] = item.State == dc.MsgStateInFresh
			}
			changed, err := p.persistMessages(messages, fresh)
			if err != nil {
				return err
			}
			var read, unread []models.Message
			for _, msg := range changed {
				if fresh[msg.ProtocolMsgID] {
					unread = append(unread, msg)
				} else {
					read = append(read, msg)
				}
			}
			for _, group := range []struct {
				messages []models.Message
				unread   bool
			}{{read, false}, {unread, true}} {
				if len(group.messages) == 0 {
					continue
				}
				p.emit(callCtx, core.MessageBatchEvent{InstanceID: p.instanceID, ConversationID: conversation.ProtocolConvID,
					Messages: group.messages, IsHistorical: !p.historyLoaded, ForceRead: !group.unread, ForceUnread: group.unread})
			}
		}
		snapshots = append(snapshots, chatSnapshot{conversation.ProtocolConvID, ids, highWater})
	}
	if err = p.reconcileDeleted(callCtx, snapshots); err != nil {
		return err
	}
	p.historyLoaded = true
	p.emit(callCtx, core.ContactStatusEvent{InstanceID: p.instanceID, UserID: "refresh", Status: "sync_complete"})
	return nil
}

func conversationChatID(id string) uint32 {
	n, _ := strconv.ParseUint(core.StripConvID(id), 10, 32)
	return uint32(n)
}

func (p *Provider) persistChats(items []*dc.ChatListItemFetchResultChatListItem) (map[uint32]models.Conversation, error) {
	if db.DB == nil || p.instanceID == "" {
		return nil, errors.New("deltachat: missing database or provider scope")
	}
	out := make(map[uint32]models.Conversation, len(items))
	for start := 0; start < len(items); start += 100 {
		batch := items[start:min(start+100, len(items))]
		// Local enrichment is optional. A missing/unreadable file must not fail
		// history synchronization or erase a previously cached avatar.
		avatars := make(map[string]string, len(batch))
		for _, item := range batch {
			if avatar, err := p.avatarDataURL(item.AvatarPath); err == nil {
				avatars[chatAccountID(item.Id)] = avatar
			}
		}
		var committedMetas []models.MetaContact
		var committedAccounts []models.LinkedAccount
		var committedConversations []models.Conversation
		err := db.Transaction(db.DB, func(tx *gorm.DB) error {
			// Preload keys once and build batch upserts, not SELECT/CREATE per chat.
			var keys, convKeys []string
			for _, item := range batch {
				// Legacy compatibility: earlier Loom versions keyed chat accounts
				// by bare chat IDs. Migrate those records in place, retaining links.
				keys = append(keys, chatAccountID(item.Id), number(item.Id))
				convKeys = append(convKeys, p.convID(item.Id))
			}
			var existingAccounts []models.LinkedAccount
			var existingConversations []models.Conversation
			if err := db.ForProvider(tx, p.instanceID).LinkedAccounts().Where("user_id IN ?", keys).Find(&existingAccounts).Error; err != nil {
				return err
			}
			if err := db.ForProvider(tx, p.instanceID).Conversations().Where("protocol_conv_id IN ?", convKeys).Find(&existingConversations).Error; err != nil {
				return err
			}
			accountByKey := make(map[string]models.LinkedAccount)
			convByKey := make(map[string]models.Conversation)
			var metaIDs []uint
			for _, a := range existingAccounts {
				key := a.UserID
				if _, err := strconv.ParseUint(key, 10, 32); err == nil {
					key = "chat-" + key
				}
				if old, exists := accountByKey[key]; !exists || old.UserID != key {
					accountByKey[key] = a
				}
				metaIDs = append(metaIDs, a.MetaContactID)
			}
			for _, c := range existingConversations {
				convByKey[c.ProtocolConvID] = c
			}
			var existingMetas []models.MetaContact
			if len(metaIDs) > 0 {
				if err := tx.Where("id IN ?", metaIDs).Find(&existingMetas).Error; err != nil {
					return err
				}
			}
			var newMetas []models.MetaContact
			newMetaIndex := make(map[string]int)
			for _, item := range batch {
				if _, ok := accountByKey[chatAccountID(item.Id)]; !ok {
					newMetaIndex[chatAccountID(item.Id)] = len(newMetas)
					newMetas = append(newMetas, models.MetaContact{DisplayName: item.Name, AvatarURL: avatars[chatAccountID(item.Id)]})
				}
			}
			if len(newMetas) > 0 {
				if err := tx.CreateInBatches(&newMetas, 100).Error; err != nil {
					return err
				}
			}
			accounts := make([]models.LinkedAccount, 0, len(batch))
			for _, item := range batch {
				key := chatAccountID(item.Id)
				a, exists := accountByKey[key]
				if !exists {
					a = models.LinkedAccount{MetaContactID: newMetas[newMetaIndex[key]].ID, Protocol: "deltachat", ProviderInstanceID: p.instanceID, UserID: key, Status: "offline"}
				}
				a.UserID = key
				a.Username, a.IsGroup = item.Name, item.ChatType != dc.ChatTypeSingle
				if avatar, known := avatars[key]; known {
					a.AvatarURL = avatar
				}
				accounts = append(accounts, a)
			}
			if err := tx.Omit(clause.Associations).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}},
				DoUpdates: clause.AssignmentColumns([]string{"user_id", "username", "is_group", "avatar_url"})}).CreateInBatches(&accounts, 100).Error; err != nil {
				return err
			}
			byMeta := make(map[uint]string)
			for _, a := range accounts {
				if avatar, known := avatars[a.UserID]; known {
					byMeta[a.MetaContactID] = avatar
				}
			}
			var updatedMetas []models.MetaContact
			for i := range existingMetas {
				if avatar, known := byMeta[existingMetas[i].ID]; known && existingMetas[i].AvatarURL != avatar {
					existingMetas[i].AvatarURL = avatar
					updatedMetas = append(updatedMetas, existingMetas[i])
				}
			}
			if len(updatedMetas) > 0 {
				if err := tx.Omit(clause.Associations).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}},
					DoUpdates: clause.AssignmentColumns([]string{"avatar_url"})}).CreateInBatches(&updatedMetas, 100).Error; err != nil {
					return err
				}
			}
			conversations := make([]models.Conversation, 0, len(batch))
			for i, item := range batch {
				c := convByKey[p.convID(item.Id)]
				c.LinkedAccountID, c.ProtocolConvID, c.IsGroup = accounts[i].ID, p.convID(item.Id), accounts[i].IsGroup
				c.IsMuted, c.IsPinned = item.IsMuted, item.IsPinned
				if c.IsGroup {
					c.GroupName = item.Name
					c.ConversationType = "group"
				}
				conversations = append(conversations, c)
			}
			if err := tx.Omit(clause.Associations).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "protocol_conv_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"linked_account_id", "is_group", "is_muted", "is_pinned", "group_name", "conversation_type"})}).
				CreateInBatches(&conversations, 100).Error; err != nil {
				return err
			}
			committedMetas = append(existingMetas, newMetas...)
			committedAccounts, committedConversations = accounts, conversations
			return nil
		})
		if err != nil {
			return nil, err
		}
		for i, c := range committedConversations {
			out[batch[i].Id] = c
		}
		if db.ContactStore != nil {
			for _, m := range committedMetas {
				db.ContactStore.UpsertMetaContact(m)
			}
			for i, a := range committedAccounts {
				db.ContactStore.UpsertLinkedAccount(a)
				db.ContactStore.UpsertConversation(a.ID, committedConversations[i].ProtocolConvID)
			}
		}
	}
	return out, nil
}

func (p *Provider) persistMessages(messages []models.Message, fresh map[string]bool) ([]models.Message, error) {
	if len(messages) == 0 {
		return nil, nil
	}
	if p.instanceID == "" || db.DB == nil {
		return nil, errors.New("deltachat: missing database or provider scope")
	}
	var changed []models.Message
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		// All GORM-mutated structs must be recreated on a SQLITE_BUSY retry.
		attempt := append([]models.Message(nil), messages...)
		var ids []string
		for _, m := range attempt {
			ids = append(ids, m.ProtocolMsgID)
		}
		// Message sender data is authoritative for contact identity. Repair
		// participant names polluted by the former chat/contact ID collision,
		// even when the message body itself has not changed.
		profilesByID := make(map[string]models.ParticipantProfile)
		for _, m := range attempt {
			if m.SenderID == "" || m.SenderName == "" || m.IsFromMe {
				continue
			}
			profilesByID[m.SenderID] = models.ParticipantProfile{
				ProviderInstanceID: p.instanceID, UserID: m.SenderID,
				DisplayName: m.SenderName, RefreshedAt: time.Now(),
			}
		}
		profiles := make([]models.ParticipantProfile, 0, len(profilesByID))
		for _, profile := range profilesByID {
			profiles = append(profiles, profile)
		}
		if len(profiles) > 0 {
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_instance_id"}, {Name: "user_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"display_name", "refreshed_at"})}).CreateInBatches(&profiles, 100).Error; err != nil {
				return err
			}
		}
		var existing []models.Message
		if err := db.ForProvider(tx, p.instanceID).Messages().Where("protocol_msg_id IN ?", ids).Find(&existing).Error; err != nil {
			return err
		}
		byID := make(map[string]models.Message, len(existing))
		for _, m := range existing {
			byID[m.ProtocolMsgID] = m
		}
		var updates []models.Message
		for _, m := range attempt {
			if !strings.HasPrefix(m.ProtocolMsgID, p.instanceID+"::msg-") ||
				!db.ForProvider(tx, p.instanceID).OwnsConversation(m.ProtocolConvID) {
				return errors.New("deltachat: message outside provider scope")
			}
			old, ok := byID[m.ProtocolMsgID]
			m.ID = old.ID
			oldFresh, known := p.readStates[m.ProtocolMsgID]
			if !ok || !known || !sameMessage(old, m) || oldFresh != fresh[m.ProtocolMsgID] {
				updates = append(updates, m)
			}
		}
		if len(updates) > 0 {
			err := tx.Omit(clause.Associations).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "protocol_msg_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"conversation_id", "body", "sender_id", "sender_name", "is_from_me", "timestamp", "attachments", "is_edited", "is_forwarded", "quoted_message_id", "quoted_body", "quoted_sender_name"})}).CreateInBatches(&updates, 50).Error
			if err != nil {
				return err
			}
		}
		changed = updates
		return nil
	})
	if err == nil {
		for _, m := range messages {
			p.readStates[m.ProtocolMsgID] = fresh[m.ProtocolMsgID]
		}
	}
	return changed, err
}

// Missing IDs are reconciled only after a complete successful core snapshot.
// Clear decrypted content as well as hiding the canonical message.
type chatSnapshot struct {
	conversationID string
	messageIDs     []uint32
	highWater      uint
}

func (p *Provider) reconcileDeleted(ctx context.Context, snapshots []chatSnapshot) error {
	if len(snapshots) == 0 {
		return nil
	}
	type boundary struct {
		known     map[string]bool
		highWater uint
	}
	byChat := make(map[string]boundary, len(snapshots))
	var conversations []string
	for _, snapshot := range snapshots {
		known := make(map[string]bool, len(snapshot.messageIDs))
		for _, id := range snapshot.messageIDs {
			known[p.msgID(id)] = true
		}
		byChat[snapshot.conversationID] = boundary{known, snapshot.highWater}
		conversations = append(conversations, snapshot.conversationID)
	}
	var removed []models.Message
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		var local []models.Message
		for start := 0; start < len(conversations); start += 100 {
			var batch []models.Message
			if err := db.ForProvider(tx, p.instanceID).Messages().
				Select("id", "protocol_conv_id", "protocol_msg_id", "sender_id", "timestamp", "is_from_me").
				Where("protocol_conv_id IN ? AND is_deleted = ?", conversations[start:min(start+100, len(conversations))], false).Find(&batch).Error; err != nil {
				return err
			}
			local = append(local, batch...)
		}
		var ids []uint
		attempt := make([]models.Message, 0)
		for _, m := range local {
			snapshot := byChat[m.ProtocolConvID]
			if snapshot.known[m.ProtocolMsgID] || m.ID > snapshot.highWater {
				continue
			}
			m.IsDeleted = true
			m.Body = ""
			m.Attachments = "[]"
			m.QuotedBody = nil
			ids = append(ids, m.ID)
			attempt = append(attempt, m)
		}
		for start := 0; start < len(ids); start += 100 {
			if err := db.ForProvider(tx, p.instanceID).Messages().
				Where("id IN ?", ids[start:min(start+100, len(ids))]).
				Updates(map[string]any{"is_deleted": true, "body": "", "attachments": "[]", "quoted_body": nil}).Error; err != nil {
				return err
			}
		}
		removed = attempt
		return nil
	})
	if err != nil {
		return err
	}
	for _, m := range removed {
		p.emit(ctx, core.MessageEvent{InstanceID: p.instanceID, Message: m, IsUpdate: true})
		delete(p.readStates, m.ProtocolMsgID)
	}
	return nil
}
func sameMessage(a, b models.Message) bool {
	return a.Body == b.Body && a.Attachments == b.Attachments && a.IsEdited == b.IsEdited &&
		a.SenderName == b.SenderName && a.SenderID == b.SenderID && a.IsFromMe == b.IsFromMe && a.Timestamp.Equal(b.Timestamp) &&
		a.QuotedSenderName == b.QuotedSenderName && a.IsForwarded == b.IsForwarded &&
		ptrValue(a.QuotedMessageID) == ptrValue(b.QuotedMessageID) && ptrValue(a.QuotedBody) == ptrValue(b.QuotedBody)
}
func ptrValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (p *Provider) canonicalMessage(m dc.Message) models.Message {
	out := models.Message{ProtocolConvID: p.convID(m.ChatId), ProtocolMsgID: p.msgID(m.Id), SenderID: number(m.FromId),
		SenderName: m.Sender.DisplayName, Body: m.Text, Timestamp: time.Unix(m.Timestamp, 0), IsFromMe: m.FromId == dc.ContactSelf,
		IsEdited: m.IsEdited, IsForwarded: m.IsForwarded, Attachments: "[]"}
	if out.SenderName == "" {
		out.SenderName = m.Sender.Name
	}
	if m.OverrideSenderName != nil {
		out.SenderName = *m.OverrideSenderName
	}
	if m.Quote != nil {
		switch q := (*m.Quote).(type) {
		case *dc.MessageQuoteWithMessage:
			id := p.msgID(q.MessageId)
			out.QuotedMessageID, out.QuotedBody, out.QuotedSenderName = &id, &q.Text, q.AuthorDisplayName
		case *dc.MessageQuoteJustText:
			out.QuotedBody = &q.Text
		}
	}
	if m.File != nil && *m.File != "" && m.DownloadState == dc.DownloadStateDone {
		// Only core-owned blobs are exposed as local attachments.
		path, err := filepath.Abs(*m.File)
		rel, relErr := filepath.Rel(p.directory, path)
		if err == nil && relErr == nil && filepath.IsLocal(rel) {
			mime := ptrValue(m.FileMime)
			kind := "document"
			for _, k := range []string{"image", "video", "audio"} {
				if strings.HasPrefix(mime, k+"/") {
					kind = k
				}
			}
			if m.ViewType == dc.ViewtypeSticker {
				kind = "sticker"
			}
			a := models.Attachment{Type: kind, URL: path, FileName: ptrValue(m.FileName), FileSize: int64(m.FileBytes), MimeType: mime,
				Width: uint32(max(0, m.DimensionsWidth)), Height: uint32(max(0, m.DimensionsHeight)), Duration: uint32(max(0, m.Duration) / 1000)}
			raw, _ := json.Marshal([]models.Attachment{a})
			out.Attachments = string(raw)
		}
	}
	return out
}

func (p *Provider) GetConversationHistory(value string, limit int, before, since *time.Time) ([]models.Message, error) {
	id, err := p.parseID(value, false)
	if err != nil {
		return nil, err
	}
	if db.DB == nil {
		return nil, errors.New("deltachat: database not initialized")
	}
	query := db.ForProvider(db.DB, p.instanceID).MessagesForConversation(p.convID(id))
	if before != nil {
		query = query.Where("timestamp < ?", *before)
	}
	if since != nil {
		query = query.Where("timestamp >= ?", *since)
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	var out []models.Message
	err = query.Order("timestamp DESC").Find(&out).Error
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out, err
}
