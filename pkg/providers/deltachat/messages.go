package deltachat

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"Loom/pkg/core"
	"Loom/pkg/models"
	"Loom/pkg/providers/messageformat"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
)

func (p *Provider) SendMessage(chat, text string, file *core.Attachment, thread *string) (*models.Message, error) {
	if thread != nil && *thread != "" {
		return nil, unsupported("threads")
	}
	return p.send(chat, text, file, nil)
}
func (p *Provider) SendFile(chat string, file *core.Attachment, thread *string) (*models.Message, error) {
	if file == nil {
		return nil, errors.New("deltachat: missing attachment")
	}
	return p.SendMessage(chat, "", file, thread)
}
func (p *Provider) SendReply(chat, text, quote string) (*models.Message, error) {
	id, err := p.parseID(quote, true)
	if err != nil {
		return nil, err
	}
	return p.send(chat, text, nil, &id)
}
func (p *Provider) SendThreadReply(string, string, string, string) (*models.Message, error) {
	return nil, unsupported("threads")
}

func (p *Provider) send(chat, text string, file *core.Attachment, quote *uint32) (*models.Message, error) {
	id, err := p.parseID(chat, false)
	if err != nil {
		return nil, err
	}
	rpc, account, cancel, err := p.session(time.Minute)
	if err != nil {
		return nil, err
	}
	defer cancel()
	// Validate the destination before any send. Never retry SendMsg: its outcome
	// may be uncertain if the engine exits after accepting the request.
	items, err := rpc.GetChatlistItemsByEntries(account, []uint32{id})
	if err != nil {
		return nil, err
	}
	item, ok := items[number(id)].(*dc.ChatListItemFetchResultChatListItem)
	if !ok {
		return nil, errors.New("deltachat: conversation not found")
	}
	if !item.IsEncrypted {
		return nil, errors.New("deltachat: unencrypted conversations are not supported")
	}
	if quote != nil {
		m, err := rpc.GetMessage(account, *quote)
		if err != nil {
			return nil, err
		}
		if m.ChatId != id {
			return nil, errors.New("deltachat: quoted message belongs to another chat")
		}
	}
	// The composer serializes literal URL underscores as Markdown escapes.
	// Chatmail's plain text field does not decode them on receipt.
	text = messageformat.UnescapeMarkdownText(messageformat.RemoteImagesAsLinks(text))
	data := dc.MessageData{Text: &text, QuotedMessageId: quote}
	if file != nil {
		dir := filepath.Join(p.directory, "outgoing")
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		f, err := os.CreateTemp(dir, "upload-*")
		if err != nil {
			return nil, err
		}
		path := f.Name()
		defer os.Remove(path)
		_, writeErr := f.Write(file.Data)
		closeErr := f.Close()
		if writeErr != nil {
			return nil, writeErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		name := filepath.Base(file.FileName)
		data.File, data.Filename = &path, &name
	}
	msgID, err := rpc.SendMsg(account, id, data)
	if err != nil {
		return nil, err
	}
	p.schedule(id)
	loaded, err := rpc.GetMessage(account, msgID)
	if err != nil {
		// Avoid surfacing a post-send lookup failure as a retryable send failure.
		return &models.Message{ProtocolConvID: p.convID(id), ProtocolMsgID: p.msgID(msgID), Body: text,
			SenderID: p.CurrentUserID(), IsFromMe: true, Timestamp: time.Now()}, nil
	}
	msg := p.canonicalMessage(loaded)
	return &msg, nil
}

func (p *Provider) MarkMessageAsRead(chat, message string) error {
	chatID, err := p.parseID(chat, false)
	if err != nil {
		return err
	}
	id, err := p.parseID(message, true)
	if err != nil {
		return err
	}
	rpc, account, cancel, err := p.session(30 * time.Second)
	if err != nil {
		return err
	}
	defer cancel()
	msg, err := rpc.GetMessage(account, id)
	if err != nil {
		return err
	}
	if msg.ChatId != chatID {
		return errors.New("deltachat: message belongs to another conversation")
	}
	return rpc.MarkseenMsgs(account, []uint32{id})
}
func (p *Provider) MarkConversationAsRead(chat string) error {
	id, err := p.parseID(chat, false)
	if err != nil {
		return err
	}
	rpc, account, cancel, err := p.session(30 * time.Second)
	if err != nil {
		return err
	}
	defer cancel()
	ids, err := rpc.GetMessageIds(account, id, false, false)
	if err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 100 {
		if err = rpc.MarkseenMsgs(account, ids[start:min(start+100, len(ids))]); err != nil {
			return err
		}
	}
	return nil
}
func (p *Provider) MarkMessageAsPlayed(chat, message string) error {
	return p.MarkMessageAsRead(chat, message)
}
func (p *Provider) GetContactName(value string) (string, error) {
	id, err := p.parseID(value, false)
	if err != nil {
		return "", err
	}
	rpc, account, cancel, err := p.session(30 * time.Second)
	if err != nil {
		return "", err
	}
	defer cancel()
	contact, err := rpc.GetContact(account, id)
	return contact.DisplayName, err
}
