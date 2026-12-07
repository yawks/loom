package deltachat

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"Loom/pkg/providers/messageformat"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
	"gorm.io/gorm"
)

func (p *Provider) ownMutableMessage(rpc *dc.Rpc, account uint32, chat, message string) (dc.Message, error) {
	chatID, err := p.parseID(chat, false)
	if err != nil {
		return dc.Message{}, err
	}
	messageID, err := p.parseID(message, true)
	if err != nil {
		return dc.Message{}, err
	}
	loaded, err := rpc.GetMessage(account, messageID)
	if err != nil {
		return dc.Message{}, fmt.Errorf("deltachat: load message for mutation: %w", err)
	}
	if loaded.Id != messageID || loaded.ChatId != chatID {
		return dc.Message{}, errors.New("deltachat: message belongs to another conversation")
	}
	if loaded.FromId != dc.ContactSelf || loaded.IsInfo {
		return dc.Message{}, errors.New("deltachat: only your own non-system messages can be modified or deleted for everyone")
	}
	if !loaded.ShowPadlock {
		return dc.Message{}, errors.New("deltachat: remote message mutations require an encrypted message")
	}
	return loaded, nil
}

func (p *Provider) EditMessage(chat, message, text string) (*models.Message, error) {
	// Serialize with reconciliation so an older core snapshot cannot overwrite
	// the result of a successful explicit edit.
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	rpc, account, cancel, err := p.session(time.Minute)
	if err != nil {
		return nil, err
	}
	defer cancel()
	loaded, err := p.ownMutableMessage(rpc, account, chat, message)
	if err != nil {
		return nil, err
	}
	wireText := messageformat.UnescapeMarkdownText(messageformat.RemoteImagesAsLinks(text))
	if strings.TrimSpace(wireText) == "" {
		return nil, errors.New("deltachat: edited message cannot be empty")
	}
	// Never retry a mutation automatically: an interrupted RPC may already have
	// queued the request in the engine.
	if err = rpc.SendEditRequest(account, loaded.Id, wireText); err != nil {
		return nil, fmt.Errorf("deltachat: edit message: %w", err)
	}
	p.scheduleMessage(loaded.ChatId, loaded.Id)
	loaded.Text, loaded.IsEdited = wireText, true
	updated := p.canonicalMessage(loaded)
	now := time.Now()
	updated.EditedTimestamp = &now
	if err = p.storeMutation(&updated, map[string]any{
		"body": wireText, "is_edited": true, "edited_timestamp": now,
	}); err != nil {
		return nil, fmt.Errorf("deltachat: edit queued but local update failed: %w", err)
	}
	p.emit(rpc.Context, core.MessageEvent{InstanceID: p.instanceID, Message: updated, IsUpdate: true})
	return &updated, nil
}

// DeleteMessage requests deletion for every participant, not just removal from
// Loom or the local IMAP mailbox. Remote clients must process the request.
func (p *Provider) DeleteMessage(chat, message string) error {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	rpc, account, cancel, err := p.session(time.Minute)
	if err != nil {
		return err
	}
	defer cancel()
	loaded, err := p.ownMutableMessage(rpc, account, chat, message)
	if err != nil {
		return err
	}
	if err = rpc.DeleteMessagesForAll(account, []uint32{loaded.Id}); err != nil {
		return fmt.Errorf("deltachat: delete message for everyone: %w", err)
	}
	p.schedule(loaded.ChatId)
	updated := p.canonicalMessage(loaded)
	now := time.Now()
	updated.IsDeleted, updated.Body, updated.Attachments = true, "", "[]"
	updated.QuotedBody, updated.DeletedTimestamp, updated.DeletedBy = nil, &now, p.CurrentUserID()
	if err = p.storeMutation(&updated, map[string]any{
		"is_deleted": true, "body": "", "attachments": "[]", "quoted_body": nil,
		"deleted_timestamp": now, "deleted_by": p.CurrentUserID(),
	}); err != nil {
		return fmt.Errorf("deltachat: deletion queued but local update failed: %w", err)
	}
	p.emit(rpc.Context, core.MessageEvent{InstanceID: p.instanceID, Message: updated, IsUpdate: true})
	return nil
}

func (p *Provider) storeMutation(message *models.Message, updates map[string]any) error {
	if p.instanceID == "" {
		return errors.New("deltachat: missing provider instance")
	}
	if db.DB == nil {
		return errors.New("deltachat: database not initialized")
	}
	var persisted models.Message
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		var attempt models.Message
		query := db.ForProvider(tx, p.instanceID).MessagesForConversation(message.ProtocolConvID).
			Where("protocol_msg_id = ?", message.ProtocolMsgID)
		if err := query.First(&attempt).Error; err != nil {
			return err
		}
		if err := db.ForProvider(tx, p.instanceID).MessagesForConversation(message.ProtocolConvID).
			Where("id = ?", attempt.ID).Updates(updates).Error; err != nil {
			return err
		}
		if err := db.ForProvider(tx, p.instanceID).MessagesForConversation(message.ProtocolConvID).
			Where("id = ?", attempt.ID).First(&attempt).Error; err != nil {
			return err
		}
		persisted = attempt
		return nil
	})
	if err == nil {
		*message = persisted
	}
	return err
}
