package teams

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-teams/pkg/msteams"
	"gorm.io/gorm"
)

func (p *Provider) storeConversation(account models.LinkedAccount) error {
	if p.instance == "" || account.ProviderInstanceID != p.instance {
		return fmt.Errorf("invalid Teams conversation ownership")
	}
	if db.DB == nil {
		return nil
	}
	var stored models.LinkedAccount
	var conversation models.Conversation
	var metaToCache *models.MetaContact
	var oldLinkedAccountID uint
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		// GORM fills IDs during Create, so retry with fresh values after SQLITE_BUSY.
		stored = models.LinkedAccount{}
		conversation = models.Conversation{}
		metaToCache = nil
		oldLinkedAccountID = 0
		retryAccount := account

		result := db.ForProvider(tx, p.instance).LinkedAccounts().Where("user_id = ?", retryAccount.UserID).First(&stored)
		if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
			return fmt.Errorf("%s: find conversation account: %w", providerID, result.Error)
		}
		if result.Error == gorm.ErrRecordNotFound {
			if retryAccount.Status == "" {
				retryAccount.Status = "offline"
			}
			meta := models.MetaContact{DisplayName: retryAccount.Username, AvatarURL: retryAccount.AvatarURL}
			if err := tx.Create(&meta).Error; err != nil {
				return fmt.Errorf("%s: create conversation contact: %w", providerID, err)
			}
			metaToCache = &meta
			retryAccount.MetaContactID = meta.ID
			if err := tx.Create(&retryAccount).Error; err != nil {
				return fmt.Errorf("%s: store conversation account: %w", providerID, err)
			}
			stored = retryAccount
		} else {
			stored.Username = retryAccount.Username
			stored.AvatarURL = retryAccount.AvatarURL
			stored.IsGroup = retryAccount.IsGroup
			if retryAccount.Status != "" {
				stored.Status = retryAccount.Status
			}
			if err := tx.Save(&stored).Error; err != nil {
				return fmt.Errorf("%s: update conversation account: %w", providerID, err)
			}
			if stored.MetaContactID != 0 {
				var meta models.MetaContact
				if err := tx.First(&meta, stored.MetaContactID).Error; err == nil {
					meta.DisplayName = retryAccount.Username
					meta.AvatarURL = retryAccount.AvatarURL
					if err := tx.Save(&meta).Error; err != nil {
						return fmt.Errorf("%s: update conversation contact: %w", providerID, err)
					}
					metaToCache = &meta
				}
			}
		}

		nsConvID := core.BuildConvID(p.instance, retryAccount.ConversationID)
		result = db.ForProvider(tx, p.instance).Conversations().Where("protocol_conv_id = ?", nsConvID).First(&conversation)
		if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
			return fmt.Errorf("%s: find conversation: %w", providerID, result.Error)
		}
		if result.Error == gorm.ErrRecordNotFound {
			conversation = models.Conversation{LinkedAccountID: stored.ID, ProtocolConvID: nsConvID, IsGroup: retryAccount.IsGroup}
			if retryAccount.IsGroup {
				conversation.GroupName = retryAccount.Username
			}
			if err := tx.Create(&conversation).Error; err != nil {
				return fmt.Errorf("%s: create conversation: %w", providerID, err)
			}
			return nil
		}
		oldLinkedAccountID = conversation.LinkedAccountID
		conversation.LinkedAccountID = stored.ID
		if conversation.IsGroup {
			conversation.GroupName = retryAccount.Username
		}
		if oldLinkedAccountID != stored.ID || conversation.IsGroup {
			if err := tx.Save(&conversation).Error; err != nil {
				return fmt.Errorf("%s: update conversation: %w", providerID, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if metaToCache != nil {
		db.ContactStore.UpsertMetaContact(*metaToCache)
	}
	db.ContactStore.UpsertLinkedAccount(stored)
	if oldLinkedAccountID != 0 && oldLinkedAccountID != stored.ID {
		db.ContactStore.SetConversation(oldLinkedAccountID, "")
	}
	db.ContactStore.UpsertConversation(stored.ID, conversation.ProtocolConvID)
	return nil
}

// storeDirectoryContact persists a people-picker result without inventing a
// Conversation record. A conversation is attached only when it is opened.
func (p *Provider) storeDirectoryContact(account models.LinkedAccount) error {
	if db.DB == nil || account.UserID == "" {
		return nil
	}
	var stored models.LinkedAccount
	result := db.DB.Where("provider_instance_id = ? AND user_id = ?", p.instance, account.UserID).First(&stored)
	if result.Error != nil && result.Error != gorm.ErrRecordNotFound {
		return result.Error
	}
	if result.Error == gorm.ErrRecordNotFound {
		meta := models.MetaContact{DisplayName: account.Username, AvatarURL: account.AvatarURL}
		if err := db.DB.Create(&meta).Error; err != nil {
			return err
		}
		db.ContactStore.UpsertMetaContact(meta)
		account.MetaContactID = meta.ID
		if account.Status == "" {
			account.Status = "offline"
		}
		if err := db.DB.Create(&account).Error; err != nil {
			return err
		}
		stored = account
	} else {
		stored.Username = account.Username
		if account.AvatarURL != "" {
			stored.AvatarURL = account.AvatarURL
		}
		if account.Extra != "" {
			stored.Extra = account.Extra
		}
		if err := db.DB.Save(&stored).Error; err != nil {
			return err
		}
		if meta, ok := db.ContactStore.FindMetaContact(stored.MetaContactID); ok {
			meta.DisplayName = stored.Username
			if stored.AvatarURL != "" {
				meta.AvatarURL = stored.AvatarURL
			}
			if err := db.DB.Save(&meta).Error; err != nil {
				return err
			}
			db.ContactStore.UpsertMetaContact(meta)
		}
	}
	db.ContactStore.UpsertLinkedAccount(stored)
	if account.ConversationID != "" {
		nsConvID := core.BuildConvID(p.instance, account.ConversationID)
		var conversation models.Conversation
		result := db.DB.Where("protocol_conv_id = ?", nsConvID).First(&conversation)
		if result.Error == gorm.ErrRecordNotFound {
			conversation = models.Conversation{LinkedAccountID: stored.ID, ProtocolConvID: nsConvID, IsGroup: false}
			if err := db.DB.Create(&conversation).Error; err != nil {
				return err
			}
		} else if result.Error != nil {
			return result.Error
		} else if conversation.LinkedAccountID != stored.ID {
			oldLinkedAccountID := conversation.LinkedAccountID
			conversation.LinkedAccountID = stored.ID
			if err := db.DB.Save(&conversation).Error; err != nil {
				return err
			}
			db.ContactStore.SetConversation(oldLinkedAccountID, "")
		}
		db.ContactStore.SetConversation(stored.ID, nsConvID)
	}
	return nil
}

func (p *Provider) updateConversationPresence(chatID, status, activity string) (bool, error) {
	if db.DB == nil || chatID == "" {
		return false, nil
	}
	var account models.LinkedAccount
	if err := db.DB.Where(
		"provider_instance_id = ? AND user_id = ? AND is_group = ?",
		p.instance, chatID, false,
	).First(&account).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return false, nil
		}
		return false, err
	}
	extraBytes, _ := json.Marshal(map[string]string{"activity": activity})
	extra := string(extraBytes)
	if account.Status == status && account.Extra == extra {
		return false, nil
	}
	account.Status = status
	// Teams' provider-specific activity remains backend metadata. The
	// frontend only consumes the generic Status value.
	account.Extra = extra
	if err := db.DB.Model(&account).Updates(map[string]any{
		"status": status,
		"extra":  extra,
	}).Error; err != nil {
		return false, err
	}
	db.ContactStore.UpsertLinkedAccount(account)
	return true, nil
}

func (p *Provider) ensureConversationStored(client *msteams.Client, threadID string) (bool, error) {
	if db.DB == nil || threadID == "" || isVirtualTeamsThread(threadID) {
		return false, nil
	}
	namespacedID := core.BuildConvID(p.instance, threadID)
	var count int64
	if err := db.DB.Model(&models.Conversation{}).
		Where("protocol_conv_id = ?", namespacedID).
		Count(&count).Error; err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}
	// A membership event often arrives before the new chat is reflected by the
	// paginated conversation list. Fetching the announced thread directly avoids
	// waiting for the next manual/full synchronization.
	if chat, err := client.GetChat(context.Background(), threadID); err == nil && chat != nil {
		if err := p.storeConversation(p.linkedAccount(client, *chat)); err != nil {
			return false, err
		}
		return true, nil
	}
	chats, err := client.ListChats(context.Background())
	if err != nil {
		return false, err
	}
	for _, chat := range chats {
		if chat.ID != threadID {
			continue
		}
		if err := p.storeConversation(p.linkedAccount(client, chat)); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (p *Provider) discoverNewConversations(ctx context.Context, client *msteams.Client) (int, error) {
	if db.DB == nil {
		return 0, nil
	}
	chats, err := client.ListChats(ctx)
	if err != nil {
		return 0, err
	}
	discovered := 0
	for _, chat := range chats {
		if chat.ID == "" || isVirtualTeamsThread(chat.ID) {
			continue
		}
		namespacedID := core.BuildConvID(p.instance, chat.ID)
		var count int64
		if err := db.DB.Model(&models.Conversation{}).
			Where("protocol_conv_id = ?", namespacedID).
			Count(&count).Error; err != nil {
			return discovered, err
		}
		if count > 0 {
			continue
		}
		if err := p.storeConversation(p.linkedAccount(client, chat)); err != nil {
			return discovered, err
		}
		discovered++
	}
	return discovered, nil
}

// History can still contain a message after its successful local deletion.
func (p *Provider) excludeLocallyDeletedMessages(messages []models.Message) ([]models.Message, error) {
	if len(messages) == 0 || db.DB == nil {
		return messages, nil
	}
	if p.instance == "" {
		return nil, fmt.Errorf("missing Teams provider instance ID")
	}
	ids := make([]string, 0, len(messages))
	for _, message := range messages {
		ids = append(ids, message.ProtocolMsgID)
	}
	var deleted []models.Message
	if err := db.ForProvider(db.DB, p.instance).Messages().Unscoped().
		Select("protocol_conv_id", "protocol_msg_id").
		Where("deleted_at IS NOT NULL AND protocol_msg_id IN ?", ids).Find(&deleted).Error; err != nil {
		return nil, err
	}
	tombstones := make(map[[2]string]bool, len(deleted))
	for _, message := range deleted {
		tombstones[[2]string{message.ProtocolConvID, message.ProtocolMsgID}] = true
	}
	visible := messages[:0]
	for _, message := range messages {
		if !tombstones[[2]string{message.ProtocolConvID, message.ProtocolMsgID}] {
			visible = append(visible, message)
		}
	}
	return visible, nil
}

func (p *Provider) storeMessages(messages []models.Message) error {
	if db.DB == nil {
		return nil
	}
	originals := append([]models.Message(nil), messages...)
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		copy(messages, originals)
		for index := range messages {
			message := &messages[index]
			if message.ProtocolMsgID == "" || message.ProtocolConvID == "" {
				continue
			}
			var conversation models.Conversation
			if err := tx.Where("protocol_conv_id = ?", message.ProtocolConvID).First(&conversation).Error; err != nil {
				if err == gorm.ErrRecordNotFound {
					continue
				}
				return err
			}
			message.ConversationID = conversation.ID

			var stored models.Message
			err := tx.Unscoped().Where(
				"protocol_msg_id = ? AND protocol_conv_id = ?",
				message.ProtocolMsgID, message.ProtocolConvID,
			).First(&stored).Error
			switch err {
			case nil:
				// Local deletions remain authoritative over delayed Teams echoes.
				if stored.DeletedAt.Valid {
					*message = stored
					continue
				}
				stored.Body = message.Body
				stored.IsForwarded = stored.IsForwarded || message.IsForwarded
				stored.Mentions = message.Mentions
				stored.HighlightReasons = message.HighlightReasons
				stored.SenderID = message.SenderID
				stored.SenderName = message.SenderName
				stored.SenderAvatarURL = message.SenderAvatarURL
				// A Trouter echo can omit attachment content even though the
				// optimistic outgoing message already contains the uploaded file.
				// Never erase that durable metadata with an incomplete echo.
				if message.Attachments != "" || stored.Attachments == "" || message.Poll != nil {
					stored.Attachments = message.Attachments
				}
				if message.Poll != nil {
					stored.Poll = message.Poll
					stored.PollTransportSenderID = message.PollTransportSenderID
					stored.PollVotePayload = message.PollVotePayload
					stored.PollVoteActionTitle = message.PollVoteActionTitle
				}
				stored.ThreadID = message.ThreadID
				stored.QuotedMessageID = message.QuotedMessageID
				stored.QuotedSenderID = message.QuotedSenderID
				stored.QuotedSenderName = message.QuotedSenderName
				stored.QuotedBody = message.QuotedBody
				stored.CallType = message.CallType
				stored.CallDurationSecs = message.CallDurationSecs
				stored.CallParticipants = message.CallParticipants
				stored.CallOutcome = message.CallOutcome
				stored.CallIsVideo = message.CallIsVideo
				stored.CallUrl = message.CallUrl
				stored.CallLinkAction = message.CallLinkAction
				stored.IsEdited = stored.IsEdited || message.IsEdited
				if message.IsEdited && !message.IsDeleted && message.EditedTimestamp != nil &&
					(stored.DeletedTimestamp == nil || message.EditedTimestamp.After(*stored.DeletedTimestamp)) {
					stored.IsDeleted = false
					stored.DeletedBy = ""
					stored.DeletedReason = ""
					stored.DeletedTimestamp = nil
				} else {
					stored.IsDeleted = stored.IsDeleted || message.IsDeleted
				}
				if message.EditedTimestamp != nil {
					stored.EditedTimestamp = message.EditedTimestamp
				}
				if message.IsDeleted && message.DeletedTimestamp != nil {
					stored.DeletedTimestamp = message.DeletedTimestamp
				}
				if err := tx.Save(&stored).Error; err != nil {
					return err
				}
				message.ID = stored.ID
				message.IsDeleted = stored.IsDeleted
				message.DeletedTimestamp = stored.DeletedTimestamp
			case gorm.ErrRecordNotFound:
				// protocol_msg_id has a global unique index. A soft-deleted row
				// or an exceptional Teams ID reused in another conversation
				// must not make the whole synchronization fail.
				var conflicting models.Message
				if err := tx.Unscoped().
					Where("protocol_msg_id = ?", message.ProtocolMsgID).
					First(&conflicting).Error; err == nil {
					continue
				} else if err != gorm.ErrRecordNotFound {
					return err
				}
				if message.Timestamp.IsZero() {
					message.Timestamp = time.Now()
				}
				if err := tx.Create(message).Error; err != nil {
					return err
				}
			default:
				return err
			}
			if len(message.Reactions) > 0 {
				if err := replaceTeamsReactions(tx, message.ID, message.Reactions); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func replaceTeamsReactions(tx *gorm.DB, messageID uint, reactions []models.Reaction) error {
	if err := tx.Where("message_id = ?", messageID).Delete(&models.Reaction{}).Error; err != nil {
		return err
	}
	if len(reactions) == 0 {
		return nil
	}
	for index := range reactions {
		reactions[index].ID = 0
		reactions[index].MessageID = messageID
	}
	return tx.Create(&reactions).Error
}

func (p *Provider) replaceStoredReactions(conversationID, protocolMessageID string, reactions []models.Reaction) ([]models.Reaction, error) {
	if db.DB == nil {
		return nil, nil
	}
	var previous []models.Reaction
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		var message models.Message
		if err := tx.Where(
			"protocol_conv_id = ? AND protocol_msg_id = ?",
			conversationID, protocolMessageID,
		).First(&message).Error; err != nil {
			return err
		}
		if err := tx.Where("message_id = ?", message.ID).Find(&previous).Error; err != nil {
			return err
		}
		return replaceTeamsReactions(tx, message.ID, reactions)
	})
	return previous, err
}

func (p *Provider) enrichReplyMetadata(messages []models.Message) {
	byID := make(map[string]*models.Message, len(messages))
	for index := range messages {
		byID[messages[index].ProtocolMsgID] = &messages[index]
	}
	for index := range messages {
		message := &messages[index]
		if message.QuotedMessageID == nil || *message.QuotedMessageID == "" {
			continue
		}
		parent := byID[*message.QuotedMessageID]
		var stored models.Message
		if parent == nil && db.DB != nil {
			if err := db.DB.Where(
				"protocol_msg_id = ? AND protocol_conv_id = ?",
				*message.QuotedMessageID, message.ProtocolConvID,
			).First(&stored).Error; err == nil {
				parent = &stored
			}
		}
		if parent == nil {
			if message.QuotedBody != nil {
				body := teamsReplyPreview(*message.QuotedBody)
				message.QuotedBody = &body
			}
			continue
		}
		body := teamsReplyPreview(parent.Body)
		message.QuotedBody = &body
		senderID := parent.SenderID
		message.QuotedSenderID = &senderID
		message.QuotedSenderName = parent.SenderName
	}
}

func (p *Provider) repairStoredHTMLFormatting(client *msteams.Client) (map[string][]models.Message, error) {
	repaired := make(map[string][]models.Message)
	if db.DB == nil {
		return repaired, nil
	}
	if strings.TrimSpace(p.instance) == "" {
		return nil, fmt.Errorf("%s: empty provider instance for formatting repair", providerID)
	}
	var stored []models.Message
	if err := db.ForProvider(db.DB, p.instance).Messages().Where(
		"(body LIKE '%<%' OR body LIKE ? OR body LIKE ? OR body LIKE ?)",
		`%\|%`, `%| --- %`, "%\n\n%",
	).Find(&stored).Error; err != nil {
		return nil, fmt.Errorf("%s: find stored formatted messages: %w", providerID, err)
	}
	// Old conversions counted both <br> and the following source CRLF. The
	// resulting Markdown has lost the distinction between source whitespace
	// and intentional blank lines, so recover it from Teams, never by halving
	// or collapsing all local newline runs. Nested tables likewise require the
	// original HTML to distinguish layout wrappers from actual data tables.
	converted := p.repairStoredRemoteFormatting(client, stored)
	for index := range stored {
		message := &stored[index]
		rawBody := message.Body
		if looksLikeTeamsHTML(rawBody) {
			parentID := msteams.ExtractReplyParent(rawBody)
			cleanBody := msteams.StripAMSAttachments(msteams.StripReplyBlockquote(rawBody))
			message.Body = teamsHTMLToMarkdown(cleanBody)
			message.ThreadID = nil
			if parentID != "" {
				message.QuotedMessageID = &parentID
			}
		} else {
			message.Body = normalizeTeamsEscapedTable(rawBody)
		}
		converted[index] = converted[index] || message.Body != rawBody
	}
	p.enrichReplyMetadata(stored)
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		for index := range stored {
			if !converted[index] {
				continue
			}
			message := &stored[index]
			if err := db.ForProvider(tx, p.instance).Messages().Where("id = ?", message.ID).Updates(map[string]any{
				"body":               message.Body,
				"thread_id":          message.ThreadID,
				"quoted_message_id":  message.QuotedMessageID,
				"quoted_sender_id":   message.QuotedSenderID,
				"quoted_sender_name": message.QuotedSenderName,
				"quoted_body":        message.QuotedBody,
			}).Error; err != nil {
				return fmt.Errorf("%s: repair stored formatted message: %w", providerID, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for index := range stored {
		if !converted[index] {
			continue
		}
		message := &stored[index]
		rawConversationID := core.StripConvID(message.ProtocolConvID)
		repaired[rawConversationID] = append(repaired[rawConversationID], *message)
	}
	return repaired, nil
}

func (p *Provider) repairStoredRemoteFormatting(client *msteams.Client, stored []models.Message) []bool {
	converted := make([]bool, len(stored))
	if client == nil {
		return converted
	}
	// Bound both concurrency and the total synchronization delay. Failed reads
	// leave the original body intact and can be retried on the next sync.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	jobs := make(chan int, 50)
	for index, message := range stored {
		if len(jobs) == cap(jobs) {
			break
		}
		if !message.IsDeleted && (looksLikeLegacyDoubledLineBreaks(message.Body) || legacyTeamsNestedTable.MatchString(message.Body)) {
			jobs <- index
		}
	}
	close(jobs)
	var workers sync.WaitGroup
	workerCount := min(4, len(jobs))
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				message := &stored[index]
				remote, err := client.FetchMessage(ctx, core.StripConvID(message.ProtocolConvID), message.ProtocolMsgID)
				if err != nil || remote == nil || !(strings.EqualFold(remote.ContentType, "html") || looksLikeTeamsHTML(remote.Content)) {
					continue
				}
				cleanHTML := msteams.StripAMSAttachments(msteams.StripReplyBlockquote(remote.Content))
				body := teamsHTMLToMarkdown(cleanHTML)
				// Nested table repair must reproduce the complete old conversion
				// exactly, so local edits or unrelated remote edits are preserved.
				legacyNested := legacyTeamsNestedTable.MatchString(message.Body) &&
					teamsHTMLToMarkdownTables(cleanHTML, false) == message.Body
				// Do not replace a locally edited or otherwise divergent message.
				// Apart from exact legacy nested-table conversions, repairs may
				// only change whitespace, not textual content.
				if body != message.Body && (legacyNested || strings.Join(strings.Fields(body), " ") == strings.Join(strings.Fields(message.Body), " ")) {
					message.Body = body
					converted[index] = true
				}
			}
		}()
	}
	workers.Wait()
	return converted
}

// repairStoredCards revisits messages saved before card rendering was
// supported. The local row only contains Teams' unsupported-card placeholder,
// so the original properties must be fetched again from the message endpoint.
// Failed or deleted remote messages are left untouched and retried on a later
// sync instead of aborting the entire account refresh.
func (p *Provider) repairStoredCards(client *msteams.Client) (map[string][]models.Message, error) {
	repaired := make(map[string][]models.Message)
	if db.DB == nil {
		return repaired, nil
	}
	if strings.TrimSpace(p.instance) == "" {
		return nil, fmt.Errorf("%s: empty provider instance for card repair", providerID)
	}
	var stored []models.Message
	if err := db.ForProvider(db.DB, p.instance).Messages().Where(
		"LOWER(body) LIKE ?", "%go.skype.com/cards.unsupported%",
	).Find(&stored).Error; err != nil {
		return nil, fmt.Errorf("%s: find stored card placeholders: %w", providerID, err)
	}
	for _, old := range stored {
		rawConversationID := core.StripConvID(old.ProtocolConvID)
		remote, err := client.FetchMessage(context.Background(), rawConversationID, old.ProtocolMsgID)
		if err != nil {
			continue
		}
		if isTeamsPendingRecording(*remote) {
			continue
		}
		message := p.toModelMessage(client, *remote, rawConversationID)
		if isTeamsUnsupportedCardPlaceholder(message.Body) || strings.TrimSpace(message.Body) == "" {
			continue
		}
		if err := p.storeMessages([]models.Message{message}); err != nil {
			return nil, fmt.Errorf("%s: store repaired card message: %w", providerID, err)
		}
		repaired[rawConversationID] = append(repaired[rawConversationID], message)
	}
	return repaired, nil
}

func (p *Provider) repairStoredSenderNames(client *msteams.Client, conversationID string, members []msteams.Member) error {
	if db.DB == nil {
		return nil
	}
	for _, member := range members {
		if member.MRI == "" {
			continue
		}
		name := client.CachedDisplayName(member.MRI)
		if strings.EqualFold(member.MRI, client.UserMRI()) {
			name = p.displayName()
		}
		if name == "" || name == member.MRI {
			continue
		}
		if err := db.DB.Model(&models.Message{}).
			Where(
				"protocol_conv_id = ? AND sender_id = ? AND (sender_name = '' OR sender_name = sender_id)",
				conversationID, member.MRI,
			).
			Update("sender_name", name).Error; err != nil {
			return fmt.Errorf("%s: repair sender name: %w", providerID, err)
		}
	}
	return nil
}

func (p *Provider) removeVirtualConversations() error {
	if db.DB == nil {
		return nil
	}
	virtualIDs := []string{"48:calllogs", "48:mentions", "48:notifications", "48:notes", "48:drafts"}
	var deletedAccountIDs []uint
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		var accounts []models.LinkedAccount
		if err := tx.Where(
			"provider_instance_id = ? AND user_id IN ?",
			p.instance, virtualIDs,
		).Find(&accounts).Error; err != nil {
			return err
		}
		for _, account := range accounts {
			var conversations []models.Conversation
			if err := tx.Unscoped().Where("linked_account_id = ?", account.ID).Find(&conversations).Error; err != nil {
				return err
			}
			for _, conversation := range conversations {
				var messageIDs []uint
				if err := tx.Unscoped().Model(&models.Message{}).
					Where("conversation_id = ?", conversation.ID).
					Pluck("id", &messageIDs).Error; err != nil {
					return err
				}
				if len(messageIDs) > 0 {
					if err := tx.Where("message_id IN ?", messageIDs).Delete(&models.Reaction{}).Error; err != nil {
						return err
					}
					if err := tx.Where("message_id IN ?", messageIDs).Delete(&models.MessageReceipt{}).Error; err != nil {
						return err
					}
				}
				if err := tx.Unscoped().Where("conversation_id = ?", conversation.ID).Delete(&models.Message{}).Error; err != nil {
					return err
				}
				if err := tx.Where("conversation_id = ?", conversation.ID).Delete(&models.GroupParticipant{}).Error; err != nil {
					return err
				}
				if err := tx.Unscoped().Delete(&conversation).Error; err != nil {
					return err
				}
			}
			if err := tx.Delete(&account).Error; err != nil {
				return err
			}
			deletedAccountIDs = append(deletedAccountIDs, account.ID)
			if account.MetaContactID != 0 {
				var count int64
				if err := tx.Model(&models.LinkedAccount{}).
					Where("meta_contact_id = ?", account.MetaContactID).
					Count(&count).Error; err != nil {
					return err
				}
				if count == 0 {
					if err := tx.Delete(&models.MetaContact{}, account.MetaContactID).Error; err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, accountID := range deletedAccountIDs {
		db.ContactStore.DeleteLinkedAccount(accountID)
		db.ContactStore.SetConversation(accountID, "")
	}
	return nil
}

// normalizeStoredMeetingRecordings restores legacy metadata as canonical notifications.
func (p *Provider) normalizeStoredMeetingRecordings() error {
	if p.instance == "" {
		return fmt.Errorf("empty Teams provider instance")
	}
	if db.DB == nil {
		return nil
	}
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		var messages []models.Message
		if err := db.ForProvider(tx, p.instance).Messages().Unscoped().
			Where("(body LIKE ? AND body LIKE ? AND body LIKE ? AND body LIKE ?) OR body = ?",
				`%scopeId%`, `%callId%`, `%iCalUid%`, `%meetingTenantId%`, teamsRecordingStartedBody).
			Find(&messages).Error; err != nil {
			return err
		}
		var ids []uint
		for _, message := range messages {
			if message.Body == teamsRecordingStartedBody || isTeamsMeetingMetadata(message.Body) {
				ids = append(ids, message.ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return db.ForProvider(tx, p.instance).Messages().Unscoped().Where("id IN ?", ids).
			Updates(map[string]any{
				"body": teamsTranscriptionStartedBody, "call_type": "transcription_start", "deleted_at": nil,
			}).Error
	})
}

// Legacy recording placeholders lost their wire type; verify remotely before hiding.
func (p *Provider) removeStoredPendingRecordings(client *msteams.Client) error {
	if p.instance == "" {
		return fmt.Errorf("empty Teams provider instance")
	}
	if db.DB == nil {
		return nil
	}
	var candidates []models.Message
	if err := db.ForProvider(db.DB, p.instance).Messages().Where("body LIKE ? AND COALESCE(call_type, '') = ''", "%Play").Find(&candidates).Error; err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var ids []uint
	for _, message := range candidates {
		if ctx.Err() != nil {
			break
		}
		remote, err := client.FetchMessage(ctx, core.StripConvID(message.ProtocolConvID), message.ProtocolMsgID)
		if err == nil && isTeamsPendingRecording(*remote) {
			ids = append(ids, message.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		return db.ForProvider(tx, p.instance).Messages().Where("id IN ?", ids).Delete(&models.Message{}).Error
	})
}
