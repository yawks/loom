package whatsapp

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"Loom/pkg/providers/messageformat"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gorm.io/gorm"
)

var legacyWhatsAppMentionPattern = regexp.MustCompile(`(?:^|[^[:alnum:]])@([0-9]{5,20})\b`)

func (w *WhatsAppProvider) downloadAndCacheAttachment(evt *events.Message, mediaType string) *models.Attachment {
	if w.client == nil {
		return nil
	}

	var media *waE2E.Message
	msg := evt.Message
	if msg == nil {
		return nil
	}

	// Determine media type and get the media message
	var fileName string
	var mimeType string
	var fileSize int64
	var thumbnailData []byte

	switch mediaType {
	case "image":
		if img := msg.GetImageMessage(); img != nil {
			media = &waE2E.Message{ImageMessage: img}
			mimeType = img.GetMimetype()
			fileSize = int64(img.GetFileLength())
			// Generate filename from mime type
			if strings.HasPrefix(mimeType, "image/") {
				ext := strings.TrimPrefix(mimeType, "image/")
				if ext == "jpeg" {
					ext = "jpg"
				}
				fileName = fmt.Sprintf("image.%s", ext)
			} else {
				fileName = "image.jpg"
			}
			if img.GetJPEGThumbnail() != nil {
				thumbnailData = img.GetJPEGThumbnail()
			}
		} else {
			return nil
		}
	case "video":
		if vid := msg.GetVideoMessage(); vid != nil {
			media = &waE2E.Message{VideoMessage: vid}
			mimeType = vid.GetMimetype()
			fileSize = int64(vid.GetFileLength())
			// Generate filename from mime type
			if strings.HasPrefix(mimeType, "video/") {
				ext := strings.TrimPrefix(mimeType, "video/")
				fileName = fmt.Sprintf("video.%s", ext)
			} else {
				fileName = "video.mp4"
			}
			if vid.GetJPEGThumbnail() != nil {
				thumbnailData = vid.GetJPEGThumbnail()
			}
		} else {
			return nil
		}
	case "audio":
		if aud := msg.GetAudioMessage(); aud != nil {
			media = &waE2E.Message{AudioMessage: aud}
			mimeType = aud.GetMimetype()
			fileSize = int64(aud.GetFileLength())
			// Generate filename from mime type
			if strings.HasPrefix(mimeType, "audio/") {
				ext := strings.TrimPrefix(mimeType, "audio/")
				fileName = fmt.Sprintf("audio.%s", ext)
			} else {
				fileName = "audio.mp3"
			}
		} else {
			return nil
		}
	case "document":
		if doc := msg.GetDocumentMessage(); doc != nil {
			media = &waE2E.Message{DocumentMessage: doc}
			fileName = doc.GetFileName()
			mimeType = doc.GetMimetype()
			fileSize = int64(doc.GetFileLength())
		} else {
			return nil
		}
	case "sticker":
		if stk := msg.GetStickerMessage(); stk != nil {
			media = &waE2E.Message{StickerMessage: stk}
			fileName = "sticker.webp"
			mimeType = "image/webp"
			fileSize = int64(stk.GetFileLength())
		} else {
			return nil
		}
	default:
		return nil
	}

	if media == nil {
		return nil
	}

	// Get cache directory
	configDir, err := os.UserConfigDir()
	if err != nil {
		fmt.Printf("WhatsApp: Failed to get config directory for attachment cache: %v\n", err)
		return nil
	}
	cacheDir := filepath.Join(configDir, "Loom", "whatsapp", "attachments")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		fmt.Printf("WhatsApp: Failed to create attachment cache directory: %v\n", err)
		return nil
	}

	// Generate a unique filename based on message ID and media type
	hash := sha256.Sum256([]byte(evt.Info.ID + mediaType))
	ext := filepath.Ext(fileName)
	if ext == "" {
		// Determine extension from mime type
		switch {
		case strings.HasPrefix(mimeType, "image/"):
			ext = ".jpg"
		case strings.HasPrefix(mimeType, "video/"):
			ext = ".mp4"
		case strings.HasPrefix(mimeType, "audio/ogg"):
			ext = ".ogg"
		case strings.HasPrefix(mimeType, "audio/"):
			ext = ".mp3"
		case mimeType == "application/pdf":
			ext = ".pdf"
		case strings.HasPrefix(mimeType, "application/vnd.ms-excel") || strings.HasPrefix(mimeType, "application/vnd.openxmlformats-officedocument.spreadsheetml"):
			ext = ".xls"
		default:
			ext = ".bin"
		}
	}
	filename := hex.EncodeToString(hash[:]) + ext
	cachePath := filepath.Join(cacheDir, filename)

	// Check if file is already cached
	if _, err := os.Stat(cachePath); err == nil {
		// File exists, return the path
		att := &models.Attachment{
			Type:     mediaType,
			URL:      cachePath,
			FileName: fileName,
			FileSize: fileSize,
			MimeType: mimeType,
		}
		// Save thumbnail if available
		if len(thumbnailData) > 0 {
			thumbHash := sha256.Sum256([]byte(evt.Info.ID + mediaType + "thumb"))
			thumbFilename := hex.EncodeToString(thumbHash[:]) + ".jpg"
			thumbPath := filepath.Join(cacheDir, thumbFilename)
			if err := os.WriteFile(thumbPath, thumbnailData, 0644); err == nil {
				att.Thumbnail = thumbPath
			}
		}
		return att
	}

	// Download the media
	var downloadable whatsmeow.DownloadableMessage
	switch mediaType {
	case "image":
		downloadable = media.GetImageMessage()
	case "video":
		downloadable = media.GetVideoMessage()
	case "audio":
		downloadable = media.GetAudioMessage()
	case "document":
		downloadable = media.GetDocumentMessage()
	case "sticker":
		downloadable = media.GetStickerMessage()
	default:
		return nil
	}

	fmt.Printf("WhatsApp: Starting download of %s attachment for message %s\n", mediaType, evt.Info.ID)
	data, err := w.client.Download(w.ctx, downloadable)
	if err != nil {
		fmt.Printf("WhatsApp: Failed to download %s attachment for message %s: %v\n", mediaType, evt.Info.ID, err)
		// Log more details about the error
		fmt.Printf("WhatsApp: Download error details: %T, %s\n", err, err.Error())
		// Old HistorySync media may no longer be downloadable even though WhatsApp
		// still includes its thumbnail. Preserve that image instead of persisting an
		// invisible empty message.
		if mediaType == "image" && len(thumbnailData) > 0 {
			if writeErr := os.WriteFile(cachePath, thumbnailData, 0600); writeErr == nil {
				return &models.Attachment{Type: mediaType, URL: cachePath, FileName: fileName, FileSize: int64(len(thumbnailData)), MimeType: "image/jpeg"}
			}
		}
		return nil
	}
	fmt.Printf("WhatsApp: Successfully downloaded %s attachment for message %s, size: %d bytes\n", mediaType, evt.Info.ID, len(data))

	// Create the file
	file, err := os.Create(cachePath)
	if err != nil {
		fmt.Printf("WhatsApp: Failed to create attachment file: %v\n", err)
		return nil
	}
	defer file.Close()

	// Write the data
	_, err = file.Write(data)
	if err != nil {
		fmt.Printf("WhatsApp: Failed to save attachment file: %v\n", err)
		os.Remove(cachePath) // Clean up on error
		return nil
	}

	att := &models.Attachment{
		Type:     mediaType,
		URL:      cachePath,
		FileName: fileName,
		FileSize: fileSize,
		MimeType: mimeType,
	}

	// Save thumbnail if available
	if len(thumbnailData) > 0 {
		thumbHash := sha256.Sum256([]byte(evt.Info.ID + mediaType + "thumb"))
		thumbFilename := hex.EncodeToString(thumbHash[:]) + ".jpg"
		thumbPath := filepath.Join(cacheDir, thumbFilename)
		if err := os.WriteFile(thumbPath, thumbnailData, 0644); err == nil {
			att.Thumbnail = thumbPath
		}
	}

	return att
}

func (w *WhatsAppProvider) extractAttachments(evt *events.Message) []models.Attachment {
	var attachments []models.Attachment
	msg := evt.Message
	if msg == nil {
		fmt.Printf("WhatsApp: extractAttachments: Message is nil\n")
		return attachments
	}

	// Check for different media types
	if imgMsg := msg.GetImageMessage(); imgMsg != nil {
		fmt.Printf("WhatsApp: extractAttachments: Found image message\n")
		if att := w.downloadAndCacheAttachment(evt, "image"); att != nil {
			fmt.Printf("WhatsApp: extractAttachments: Successfully downloaded image attachment: %s\n", att.URL)
			attachments = append(attachments, *att)
		} else {
			fmt.Printf("WhatsApp: extractAttachments: Failed to download image attachment\n")
		}
	}
	if vidMsg := msg.GetVideoMessage(); vidMsg != nil {
		fmt.Printf("WhatsApp: extractAttachments: Found video message\n")
		if att := w.downloadAndCacheAttachment(evt, "video"); att != nil {
			fmt.Printf("WhatsApp: extractAttachments: Successfully downloaded video attachment: %s\n", att.URL)
			attachments = append(attachments, *att)
		} else {
			fmt.Printf("WhatsApp: extractAttachments: Failed to download video attachment\n")
		}
	}
	if audMsg := msg.GetAudioMessage(); audMsg != nil {
		fmt.Printf("WhatsApp: extractAttachments: Found audio message\n")
		// Default to "audio" for download
		if att := w.downloadAndCacheAttachment(evt, "audio"); att != nil {
			// Check if it's a voice message (PTT)
			if audMsg.GetPTT() {
				att.Type = "voice"
			}
			// Set duration
			if seconds := audMsg.GetSeconds(); seconds > 0 {
				att.Duration = seconds
			}
			fmt.Printf("WhatsApp: extractAttachments: Successfully downloaded audio attachment: %s (Type: %s, Duration: %d)\n", att.URL, att.Type, att.Duration)
			attachments = append(attachments, *att)
		} else {
			fmt.Printf("WhatsApp: extractAttachments: Failed to download audio attachment\n")
		}
	}
	if docMsg := msg.GetDocumentMessage(); docMsg != nil {
		fmt.Printf("WhatsApp: extractAttachments: Found document message: %s\n", docMsg.GetFileName())
		if att := w.downloadAndCacheAttachment(evt, "document"); att != nil {
			fmt.Printf("WhatsApp: extractAttachments: Successfully downloaded document attachment: %s\n", att.URL)
			attachments = append(attachments, *att)
		} else {
			fmt.Printf("WhatsApp: extractAttachments: Failed to download document attachment\n")
		}
	}
	if stkMsg := msg.GetStickerMessage(); stkMsg != nil {
		fmt.Printf("WhatsApp: extractAttachments: Found sticker message\n")
		if att := w.downloadAndCacheAttachment(evt, "sticker"); att != nil {
			fmt.Printf("WhatsApp: extractAttachments: Successfully downloaded sticker attachment: %s\n", att.URL)
			attachments = append(attachments, *att)
		} else {
			fmt.Printf("WhatsApp: extractAttachments: Failed to download sticker attachment\n")
		}
	}
	if location := msg.GetLocationMessage(); location != nil {
		latitude, longitude := location.GetDegreesLatitude(), location.GetDegreesLongitude()
		updatedAt := evt.Info.Timestamp
		attachment := models.Attachment{
			Type:         "location",
			URL:          openStreetMapURL(latitude, longitude),
			Latitude:     &latitude,
			Longitude:    &longitude,
			LocationName: location.GetName(),
			Address:      location.GetAddress(),
			IsLive:       location.GetIsLive(),
			Accuracy:     location.GetAccuracyInMeters(),
			UpdatedAt:    &updatedAt,
		}
		if expiration := location.GetContextInfo().GetExpiration(); expiration > 0 {
			expiresAt := evt.Info.Timestamp.Add(time.Duration(expiration) * time.Second)
			attachment.ExpiresAt = &expiresAt
		}
		attachments = append(attachments, attachment)
	}
	if location := msg.GetLiveLocationMessage(); location != nil {
		latitude, longitude := location.GetDegreesLatitude(), location.GetDegreesLongitude()
		updatedAt := evt.Info.Timestamp
		attachment := models.Attachment{
			Type:      "location",
			URL:       openStreetMapURL(latitude, longitude),
			Latitude:  &latitude,
			Longitude: &longitude,
			IsLive:    true,
			Accuracy:  location.GetAccuracyInMeters(),
			UpdatedAt: &updatedAt,
		}
		if expiration := location.GetContextInfo().GetExpiration(); expiration > 0 {
			expiresAt := evt.Info.Timestamp.Add(time.Duration(expiration) * time.Second)
			attachment.ExpiresAt = &expiresAt
		}
		attachments = append(attachments, attachment)
	}
	for index, contact := range contactMessages(msg) {
		name, phones := parseContactCard(contact)
		attachments = append(attachments, models.Attachment{
			Type:          "contact",
			URL:           fmt.Sprintf("contact:%s:%d", evt.Info.ID, index),
			ContactName:   name,
			ContactPhones: phones,
		})
	}

	return attachments
}

func openStreetMapURL(latitude, longitude float64) string {
	return fmt.Sprintf("https://www.openstreetmap.org/?mlat=%.7f&mlon=%.7f#map=16/%.7f/%.7f", latitude, longitude, latitude, longitude)
}

func formatContactCard(contact *waE2E.ContactMessage) string {
	if contact == nil {
		return ""
	}

	name, phones := parseContactCard(contact)
	result := "👤 " + name
	for _, phone := range phones {
		result += "\n📞 " + phone
	}
	return result
}

func parseContactCard(contact *waE2E.ContactMessage) (string, []string) {
	if contact == nil {
		return "Contact", nil
	}
	name := strings.TrimSpace(contact.GetDisplayName())
	phones := make([]string, 0, 1)
	for _, line := range strings.Split(strings.ReplaceAll(contact.GetVcard(), "\r\n", "\n"), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.SplitN(key, ";", 2)[0]) {
		case "FN":
			if name == "" {
				name = strings.TrimSpace(value)
			}
		case "TEL":
			if phone := strings.TrimSpace(value); phone != "" {
				phones = append(phones, phone)
			}
		}
	}

	if name == "" {
		name = "Contact"
	}
	return name, phones
}

func contactMessages(msg *waE2E.Message) []*waE2E.ContactMessage {
	if contact := msg.GetContactMessage(); contact != nil {
		return []*waE2E.ContactMessage{contact}
	}
	if contacts := msg.GetContactsArrayMessage(); contacts != nil {
		return contacts.GetContacts()
	}
	return nil
}

func formatContactCards(msg *waE2E.Message) string {
	if contact := msg.GetContactMessage(); contact != nil {
		return formatContactCard(contact)
	}
	if contacts := msg.GetContactsArrayMessage(); contacts != nil {
		cards := make([]string, 0, len(contacts.GetContacts()))
		for _, contact := range contacts.GetContacts() {
			if card := formatContactCard(contact); card != "" {
				cards = append(cards, card)
			}
		}
		return strings.Join(cards, "\n\n")
	}
	return ""
}

func (w *WhatsAppProvider) tryHandleProtocolMessage(evt *events.Message, emitEvent bool) bool {
	if evt == nil || evt.Message == nil {
		return false
	}
	protocolMsg := evt.Message.GetProtocolMessage()
	if protocolMsg == nil {
		return false
	}

	switch protocolMsg.GetType() {
	case waProto.ProtocolMessage_REVOKE:
		w.handleRevokedProtocolMessage(evt, protocolMsg, emitEvent)
		return true
	case waProto.ProtocolMessage_MESSAGE_EDIT:
		w.handleEditedProtocolMessage(evt, protocolMsg, emitEvent)
		return true
	case waProto.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE:
		response := protocolMsg.GetPeerDataOperationRequestResponseMessage()
		if response.GetPeerDataOperationRequestType() == waE2E.PeerDataOperationRequestType_FULL_HISTORY_SYNC_ON_DEMAND {
			for _, result := range response.GetPeerDataOperationResult() {
				if full := result.GetFullHistorySyncOnDemandRequestResponse(); full != nil {
					w.log("WhatsApp: Full history response for request %s: %s\n",
						full.GetRequestMetadata().GetRequestID(), full.GetResponseCode().String())
				}
			}
		}
		return false
	default:
		return false
	}
}

func (w *WhatsAppProvider) handleRevokedProtocolMessage(evt *events.Message, protocolMsg *waProto.ProtocolMessage, emitEvent bool) {
	if evt == nil || protocolMsg == nil {
		return
	}

	key := protocolMsg.GetKey()
	if key == nil {
		fmt.Println("WhatsApp: Received revoke protocol message without key, skipping")
		return
	}

	convID := key.GetRemoteJID()
	if convID == "" && evt.Info.Chat.String() != "" {
		convID = evt.Info.Chat.String()
	}

	msgID := key.GetID()
	if msgID == "" {
		fmt.Println("WhatsApp: Received revoke protocol message without message ID, skipping")
		return
	}

	deletedBy := ""
	if !evt.Info.Sender.IsEmpty() {
		deletedBy = evt.Info.Sender.String()
	}

	deletedAt := evt.Info.Timestamp
	updated := w.markMessageAsDeleted(convID, msgID, deletedBy, "revoked", deletedAt)
	if updated == nil {
		fmt.Printf("WhatsApp: Revoke event received for %s but message not found locally yet\n", msgID)
		return
	}

	if emitEvent {
		select {
		case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *updated}:
			fmt.Printf("WhatsApp: MessageEvent emitted for revoked message %s\n", msgID)
		default:
			fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent for revoked message %s (channel full)\n", msgID)
		}
	}
}

func extractEditedMessageText(editedMsg *waProto.Message) string {
	if editedMsg == nil {
		return ""
	}
	if editedMsg.GetConversation() != "" {
		return editedMsg.GetConversation()
	}
	if editedMsg.GetExtendedTextMessage() != nil {
		return editedMsg.GetExtendedTextMessage().GetText()
	}
	if editedMsg.GetImageMessage() != nil {
		return editedMsg.GetImageMessage().GetCaption()
	}
	if editedMsg.GetVideoMessage() != nil {
		return editedMsg.GetVideoMessage().GetCaption()
	}
	if editedMsg.GetDocumentMessage() != nil {
		return editedMsg.GetDocumentMessage().GetCaption()
	}
	if location := editedMsg.GetLocationMessage(); location != nil {
		return location.GetComment()
	}
	if location := editedMsg.GetLiveLocationMessage(); location != nil {
		return location.GetCaption()
	}
	return ""
}

func (w *WhatsAppProvider) handleEditedProtocolMessage(evt *events.Message, protocolMsg *waProto.ProtocolMessage, emitEvent bool) {
	if evt == nil || protocolMsg == nil {
		return
	}

	key := protocolMsg.GetKey()
	if key == nil {
		fmt.Println("WhatsApp: Received edit protocol message without key, skipping")
		return
	}

	rawConvID := key.GetRemoteJID()
	if rawConvID == "" && evt.Info.Chat.String() != "" {
		rawConvID = evt.Info.Chat.String()
	}

	msgID := key.GetID()
	if msgID == "" {
		fmt.Println("WhatsApp: Received edit protocol message without message ID, skipping")
		return
	}

	editedMsg := protocolMsg.GetEditedMessage()
	if editedMsg == nil {
		fmt.Println("WhatsApp: Received edit protocol message without edited message, skipping")
		return
	}

	newText := extractEditedMessageText(editedMsg)
	editedAt := evt.Info.Timestamp
	if editedAt.IsZero() {
		editedAt = time.Now()
	}

	nsConvID := core.BuildConvID(w.getInstanceId(), core.StripConvID(rawConvID))

	// Update the message in cache and database
	var updated *models.Message
	w.mu.Lock()
	if msgs, ok := w.conversationMessages[nsConvID]; ok {
		for idx := range msgs {
			if msgs[idx].ProtocolMsgID == msgID {
				msgs[idx].Body = newText
				msgs[idx].IsEdited = true
				msgs[idx].EditedTimestamp = &editedAt
				copyMsg := msgs[idx]
				updated = &copyMsg
				w.conversationMessages[nsConvID][idx] = msgs[idx]
				fmt.Printf("WhatsApp: Found and updated message %s in cache\n", msgID)
				break
			}
		}
	}
	if updated == nil {
		for cID, msgs := range w.conversationMessages {
			for idx := range msgs {
				if msgs[idx].ProtocolMsgID == msgID {
					msgs[idx].Body = newText
					msgs[idx].IsEdited = true
					msgs[idx].EditedTimestamp = &editedAt
					copyMsg := msgs[idx]
					updated = &copyMsg
					w.conversationMessages[cID][idx] = msgs[idx]
					fmt.Printf("WhatsApp: Found and updated message %s in cache under %s\n", msgID, cID)
					break
				}
			}
			if updated != nil {
				break
			}
		}
	}
	w.mu.Unlock()

	// Update in database
	if db.DB != nil {
		var dbMsg models.Message
		if err := db.DB.Where("protocol_msg_id = ?", msgID).First(&dbMsg).Error; err == nil {
			fmt.Printf("WhatsApp: Found message %s in database, updating. Old body: '%s', New body: '%s'\n", msgID, dbMsg.Body, newText)

			updates := map[string]interface{}{
				"body":             newText,
				"is_edited":        true,
				"edited_timestamp": editedAt,
			}
			if err := db.DB.Model(&models.Message{}).
				Where("protocol_msg_id = ?", msgID).
				Updates(updates).Error; err != nil {
				fmt.Printf("WhatsApp: Failed to update edited message in database: %v\n", err)
			} else {
				fmt.Printf("WhatsApp: Successfully updated edited message %s in database\n", msgID)
				dbMsg.Body = newText
				dbMsg.IsEdited = true
				dbMsg.EditedTimestamp = &editedAt
				if updated == nil {
					updated = &dbMsg
				}
			}

			// Add/update cache for nsConvID
			if nsConvID != "" {
				w.mu.Lock()
				if msgs, ok := w.conversationMessages[nsConvID]; ok {
					found := false
					for idx := range msgs {
						if msgs[idx].ProtocolMsgID == msgID {
							msgs[idx] = dbMsg
							w.conversationMessages[nsConvID][idx] = msgs[idx]
							found = true
							break
						}
					}
					if !found {
						w.setCachedConversationMessagesLocked(nsConvID, append(msgs, dbMsg))
					}
				}
				w.mu.Unlock()
			}
		} else {
			fmt.Printf("WhatsApp: Message %s not found in database: %v\n", msgID, err)
		}
	}

	if updated == nil {
		// Target message is not yet in cache or DB. Save as pending edit for when it is parsed.
		w.pendingEditsMu.Lock()
		w.pendingEdits[msgID] = pendingEditInfo{Body: newText, EditedTimestamp: editedAt}
		w.pendingEditsMu.Unlock()
		fmt.Printf("WhatsApp: Edit event recorded as pending for %s\n", msgID)
	}

	if updated != nil && emitEvent {
		fmt.Printf("WhatsApp: Emitting MessageEvent for edited message %s with body: '%s', isEdited: %v\n", msgID, updated.Body, updated.IsEdited)
		select {
		case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *updated}:
			fmt.Printf("WhatsApp: MessageEvent emitted for edited message %s\n", msgID)
		default:
			fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent for edited message %s\n", msgID)
		}
	}
}

func (w *WhatsAppProvider) markMessageAsDeleted(convID, msgID, deletedBy, reason string, deletedAt time.Time) *models.Message {
	if msgID == "" {
		return nil
	}

	var updated *models.Message
	var convIDCopy = convID

	w.mu.Lock()
	if convIDCopy != "" {
		updated = w.updateCachedMessageDeletion(convIDCopy, msgID, deletedBy, reason, deletedAt)
	}
	if updated == nil {
		updated = w.updateCachedMessageDeletionAcrossConversations(msgID, deletedBy, reason, deletedAt, &convIDCopy)
	}
	w.mu.Unlock()

	if db.DB != nil {
		updates := map[string]interface{}{
			"is_deleted":     true,
			"deleted_by":     deletedBy,
			"deleted_reason": reason,
		}
		if !deletedAt.IsZero() {
			updates["deleted_timestamp"] = deletedAt
		} else {
			updates["deleted_timestamp"] = nil
		}

		if err := db.DB.Model(&models.Message{}).
			Where("protocol_msg_id = ?", msgID).
			Updates(updates).Error; err != nil {
			fmt.Printf("WhatsApp: Failed to persist deletion state for message %s: %v\n", msgID, err)
		} else if updated == nil {
			var dbMsg models.Message
			if err := db.DB.Where("protocol_msg_id = ?", msgID).First(&dbMsg).Error; err == nil {
				convIDCopy = dbMsg.ProtocolConvID
				updatedCopy := dbMsg
				updated = &updatedCopy

				if convIDCopy != "" {
					w.mu.Lock()
					if msgs, ok := w.conversationMessages[convIDCopy]; ok {
						for idx := range msgs {
							if msgs[idx].ProtocolMsgID == msgID {
								msgs[idx] = dbMsg
								w.conversationMessages[convIDCopy][idx] = msgs[idx]
								break
							}
						}
					}
					w.mu.Unlock()
				}
			}
		}
	}

	return updated
}

func (w *WhatsAppProvider) updateCachedMessageDeletion(convID, msgID, deletedBy, reason string, deletedAt time.Time) *models.Message {
	if w.conversationMessages == nil {
		return nil
	}
	msgs, ok := w.conversationMessages[convID]
	if !ok {
		return nil
	}

	for idx := range msgs {
		if msgs[idx].ProtocolMsgID != msgID {
			continue
		}

		msg := msgs[idx]
		msg.IsDeleted = true
		msg.DeletedBy = deletedBy
		msg.DeletedReason = reason
		if !deletedAt.IsZero() {
			ts := deletedAt
			msg.DeletedTimestamp = &ts
		} else {
			msg.DeletedTimestamp = nil
		}
		w.conversationMessages[convID][idx] = msg
		copyMsg := msg
		return &copyMsg
	}

	return nil
}

func (w *WhatsAppProvider) updateCachedMessageDeletionAcrossConversations(msgID, deletedBy, reason string, deletedAt time.Time, convIDOut *string) *models.Message {
	if w.conversationMessages == nil {
		return nil
	}
	for convID, msgs := range w.conversationMessages {
		for idx := range msgs {
			if msgs[idx].ProtocolMsgID != msgID {
				continue
			}

			msg := msgs[idx]
			msg.IsDeleted = true
			msg.DeletedBy = deletedBy
			msg.DeletedReason = reason
			if !deletedAt.IsZero() {
				ts := deletedAt
				msg.DeletedTimestamp = &ts
			} else {
				msg.DeletedTimestamp = nil
			}
			w.conversationMessages[convID][idx] = msg
			copyMsg := msg
			if convIDOut != nil {
				*convIDOut = convID
			}
			return &copyMsg
		}
	}

	return nil
}

func (w *WhatsAppProvider) convertMessage(evt *events.Message) *models.Message {
	isForwarded := evt.Message.GetBotForwardedMessage().GetMessage() != nil
	msg := unwrapForwardedMessage(evt.Message)
	if msg == nil {
		return nil
	}
	evt.Message = msg

	// Protocol envelopes are handled separately in live and history ingestion;
	// peer sync requests/responses must never become empty chat messages.
	if msg.GetProtocolMessage() != nil {
		return nil
	}

	// Reactions are conversation activity, not standalone messages. WhatsApp can
	// deliver the same reaction as either a decrypted ReactionMessage or an
	// EncReactionMessage control envelope. Persisting the latter creates a blank
	// incoming message, which makes an already-read conversation unread and moves
	// it to the top of the recent list.
	if msg.GetReactionMessage() != nil || msg.GetEncReactionMessage() != nil {
		return nil
	}

	// Get conversation ID, normalizing LID JIDs to their canonical phone number JID.
	// Without this, live messages from a LID-based chat (e.g. "267859930403006@lid")
	// would be stored under a different protocol_conv_id than the history messages
	// that were already migrated to the phone number form ("33617590388@s.whatsapp.net").
	chatJID := w.normalizeChatJID(evt.Info.Chat)
	convID := chatJID.String()

	// Check if this is a call message
	var callType string
	var callOutcome string
	var callDurationSecs *int32
	var callParticipants string
	var callIsVideo bool
	if callMsg := msg.GetCall(); callMsg != nil {
		_ = callMsg
		isGroup := chatJID.Server == types.GroupServer
		// isFromMe is determined later but we need it here — use evt.Info.IsFromMe directly
		if evt.Info.IsFromMe {
			if isGroup {
				callType = "outgoing_group_voice"
			} else {
				callType = "outgoing_voice"
			}
		} else {
			if isGroup {
				callType = "missed_group_voice"
			} else {
				callType = "missed_voice"
			}
		}
		fmt.Printf("WhatsApp: Detected call message type: %s for message %s (group: %v, isFromMe: %v)\n", callType, evt.Info.ID, isGroup, evt.Info.IsFromMe)
	}
	if callLog := msg.GetCallLogMesssage(); callLog != nil {
		verboseLogf("WhatsApp: CallLogMessage received message=%s durationPresent=%v duration=%d outcome=%s\n", evt.Info.ID, callLog.DurationSecs != nil, callLog.GetDurationSecs(), callLog.GetCallOutcome())
		isGroup := chatJID.Server == types.GroupServer || callLog.GetCallType() == waE2E.CallLogMessage_VOICE_CHAT
		callIsVideo = callLog.GetIsVideo()
		callOutcome = callLogOutcome(callLog.GetCallOutcome().String(), nil)
		if callLog.GetDurationSecs() > 0 {
			duration := int32(callLog.GetDurationSecs())
			callDurationSecs = &duration
		}
		if evt.Info.IsFromMe {
			if isGroup {
				callType = "outgoing_group_voice"
			} else {
				callType = "outgoing_voice"
			}
		} else if callLog.GetCallType() == waE2E.CallLogMessage_SCHEDULED_CALL {
			callType = "scheduled_start"
		} else if callOutcome == "CONNECTED" {
			if isGroup {
				callType = "incoming_group_call"
			} else if callIsVideo {
				callType = "incoming_video"
			} else {
				callType = "incoming_call"
			}
		} else if isGroup {
			if callIsVideo {
				callType = "missed_group_video"
			} else {
				callType = "missed_group_voice"
			}
		} else if callIsVideo {
			callType = "missed_video"
		} else {
			callType = "missed_voice"
		}

		participants := make([]string, 0, len(callLog.GetParticipants()))
		for _, participant := range callLog.GetParticipants() {
			if participant != nil && participant.GetJID() != "" {
				participants = append(participants, participant.GetJID())
			}
		}
		if len(participants) > 0 {
			if encoded, err := json.Marshal(participants); err == nil {
				callParticipants = string(encoded)
			}
		}
		fmt.Printf("WhatsApp: Detected call log message %s: type=%s outcome=%s duration=%v\n",
			evt.Info.ID, callType, callOutcome, callDurationSecs)
	}

	// Track groups from messages
	if chatJID.Server == types.GroupServer {
		// Never fetch group metadata synchronously from the message handler. A slow
		// GetGroupInfo request would block storage and delivery of this message (and
		// every event queued behind it). Keep a placeholder immediately and refresh
		// metadata in the background only when this group wasn't known yet.
		w.mu.Lock()
		_, known := w.knownGroups[convID]
		if !known {
			w.knownGroups[convID] = convID
		}
		w.mu.Unlock()
		if !known && w.client != nil {
			w.scheduleGroupParticipantsCache(chatJID)
		}
	}

	// Get message ID
	msgID := evt.Info.ID
	// Live-location updates reference the original shared-location message.
	// Reuse that ID so every update refreshes a single card instead of adding a
	// new bubble for each coordinate sample.
	if liveLocation := msg.GetLiveLocationMessage(); liveLocation != nil {
		if originalID := liveLocation.GetContextInfo().GetStanzaID(); originalID != "" {
			msgID = originalID
		}
	}

	// Get sender ID and resolve to canonical phone number (handles LID -> phone number conversion)
	senderID := evt.Info.Sender.String()
	if chatJID.Server == types.GroupServer {
		// In groups, resolve LID to phone number for consistency
		resolvedID, err := w.resolveContactIDForGroup(senderID, chatJID)
		if err == nil {
			senderID = resolvedID
			fmt.Printf("WhatsApp: Resolved sender ID %s to %s in group %s\n", evt.Info.Sender.String(), senderID, chatJID.String())
		} else {
			fmt.Printf("WhatsApp: Could not resolve sender ID %s in group %s: %v\n", senderID, chatJID.String(), err)
		}
	} else {
		// For 1-on-1 chats, also try to resolve (in case we receive a LID)
		resolvedID, err := w.resolveContactID(senderID)
		if err == nil {
			senderID = resolvedID
		}
	}
	senderID = w.NormalizeParticipantID(senderID)

	// Check if message is from me
	isFromMe := evt.Info.IsFromMe

	// In a one-to-one incoming message, the sender is the authoritative remote
	// identity. Usually it is identical to Chat, but this is not always true for
	// bridged/Matrix messages and while WhatsApp is resolving LID mappings.  Do
	// not let a stale Chat/LID mapping put a message from a new person in an
	// existing conversation (and subsequently rename that existing contact).
	if !isFromMe && chatJID.Server == types.DefaultUserServer {
		if senderJID, err := types.ParseJID(senderID); err == nil &&
			senderJID.Server == types.DefaultUserServer && senderID != convID {
			fmt.Printf("WhatsApp: Direct message identity mismatch: chat=%s, sender=%s; using sender as conversation ID\n", convID, senderID)
			chatJID = senderJID
			convID = senderID
		}
	}

	var senderName string

	// Always try to get the actual name, even for messages from me
	// to avoid creating duplicate contacts with "You" as the name
	if chatJID.Server == types.GroupServer {
		// Try push name first (most reliable for groups)
		if evt.Info.PushName != "" {
			senderName = evt.Info.PushName
		} else {
			// Use group-aware lookup to handle LID participants
			senderName = w.lookupSenderNameInGroup(evt.Info.Sender, chatJID)
		}
	} else {
		// For individual chats, use normal lookup
		senderName = w.lookupSenderName(evt.Info.Sender)
	}

	// If senderName is empty or is a formatted phone number, prefer PushName if available
	// PushName is more reliable for real-time messages as it comes directly from WhatsApp
	if (senderName == "" || isPhoneNumber(senderName)) && evt.Info.PushName != "" && !isPhoneNumber(evt.Info.PushName) {
		senderName = evt.Info.PushName
		fmt.Printf("WhatsApp: Using PushName '%s' instead of formatted phone number for sender %s\n", senderName, senderID)
	}

	// If still empty, use push name as fallback (even if it's a phone number)
	if senderName == "" && evt.Info.PushName != "" {
		senderName = evt.Info.PushName
	}

	// If still empty, use sender ID as last resort
	if senderName == "" {
		senderName = senderID
	}

	// Get message text
	body := ""
	poll := canonicalWhatsAppPoll(msg)
	if msg.GetConversation() != "" {
		body = msg.GetConversation()
	} else if msg.GetExtendedTextMessage() != nil {
		body = msg.GetExtendedTextMessage().GetText()
	} else if msg.GetImageMessage() != nil {
		// WhatsApp stores the text sent with an image as its caption rather than
		// as a Conversation/ExtendedTextMessage. Keep it as the message body so
		// the frontend renders the text bubble alongside the image attachment.
		body = msg.GetImageMessage().GetCaption()
	} else if len(contactMessages(msg)) == 0 {
		body = formatContactCards(msg)
	}
	if body == "" && poll != nil {
		body = poll.Question
	}
	if location := msg.GetLocationMessage(); location != nil && body == "" {
		body = location.GetComment()
	} else if location := msg.GetLiveLocationMessage(); location != nil && body == "" {
		body = location.GetCaption()
	}

	// Extract quoted message information from ContextInfo
	// ContextInfo can be present in ExtendedTextMessage, ImageMessage, VideoMessage, etc.
	var quotedMessageID *string
	var quotedSenderID *string
	var quotedSenderName string
	var quotedBody *string

	var contextInfo *waE2E.ContextInfo
	var highlightReasons []string

	// Get ContextInfo from various message types
	if msg.GetExtendedTextMessage() != nil && msg.GetExtendedTextMessage().GetContextInfo() != nil {
		contextInfo = msg.GetExtendedTextMessage().GetContextInfo()
	} else if msg.GetImageMessage() != nil && msg.GetImageMessage().GetContextInfo() != nil {
		contextInfo = msg.GetImageMessage().GetContextInfo()
	} else if msg.GetVideoMessage() != nil && msg.GetVideoMessage().GetContextInfo() != nil {
		contextInfo = msg.GetVideoMessage().GetContextInfo()
	} else if msg.GetAudioMessage() != nil && msg.GetAudioMessage().GetContextInfo() != nil {
		contextInfo = msg.GetAudioMessage().GetContextInfo()
	} else if msg.GetDocumentMessage() != nil && msg.GetDocumentMessage().GetContextInfo() != nil {
		contextInfo = msg.GetDocumentMessage().GetContextInfo()
	} else if msg.GetStickerMessage() != nil && msg.GetStickerMessage().GetContextInfo() != nil {
		contextInfo = msg.GetStickerMessage().GetContextInfo()
	} else if msg.GetContactMessage() != nil && msg.GetContactMessage().GetContextInfo() != nil {
		contextInfo = msg.GetContactMessage().GetContextInfo()
	} else if msg.GetContactsArrayMessage() != nil && msg.GetContactsArrayMessage().GetContextInfo() != nil {
		contextInfo = msg.GetContactsArrayMessage().GetContextInfo()
	} else if msg.GetLocationMessage() != nil && msg.GetLocationMessage().GetContextInfo() != nil {
		contextInfo = msg.GetLocationMessage().GetContextInfo()
	} else if msg.GetLiveLocationMessage() != nil && msg.GetLiveLocationMessage().GetContextInfo() != nil {
		contextInfo = msg.GetLiveLocationMessage().GetContextInfo()
	}

	if contextInfo != nil {
		isForwarded = isForwarded || contextInfo.GetIsForwarded() || contextInfo.GetForwardingScore() > 0
		if !evt.Info.IsFromMe && w.isDirectlyMentioned(contextInfo.GetMentionedJID()) {
			highlightReasons = []string{models.HighlightReasonDirectMention}
		}
		body = w.formatMentions(body, contextInfo.GetMentionedJID())

		// Get quoted message ID (StanzaID)
		if contextInfo.GetStanzaID() != "" {
			stanzaID := contextInfo.GetStanzaID()
			quotedMessageID = &stanzaID
		}

		// Get quoted sender ID (Participant)
		if contextInfo.GetParticipant() != "" {
			participant := w.NormalizeParticipantID(contextInfo.GetParticipant())
			quotedSenderID = &participant
		}

		// Get quoted message text
		if contextInfo.GetQuotedMessage() != nil {
			quotedMsg := contextInfo.GetQuotedMessage()
			var quotedText string

			// Try to get text from various message types
			if quotedMsg.GetConversation() != "" {
				quotedText = quotedMsg.GetConversation()
			} else if quotedMsg.GetExtendedTextMessage() != nil {
				quotedText = quotedMsg.GetExtendedTextMessage().GetText()
			} else if quotedMsg.GetImageMessage() != nil {
				// Image message - use caption or indicate it's an image
				if quotedMsg.GetImageMessage().GetCaption() != "" {
					quotedText = quotedMsg.GetImageMessage().GetCaption()
				} else {
					quotedText = "📷 Photo"
				}
			} else if quotedMsg.GetVideoMessage() != nil {
				// Video message - use caption or indicate it's a video
				if quotedMsg.GetVideoMessage().GetCaption() != "" {
					quotedText = quotedMsg.GetVideoMessage().GetCaption()
				} else {
					quotedText = "🎥 Video"
				}
			} else if quotedMsg.GetAudioMessage() != nil {
				if quotedMsg.GetAudioMessage().GetPTT() {
					quotedText = "🎤 Voice Message"
				} else {
					quotedText = "🎵 Audio"
				}
			} else if quotedMsg.GetViewOnceMessage() != nil {
				// Handle ViewOnce messages (could be voice or image/video)
				if quotedMsg.GetViewOnceMessage().GetMessage().GetAudioMessage() != nil {
					if quotedMsg.GetViewOnceMessage().GetMessage().GetAudioMessage().GetPTT() {
						quotedText = "🎤 Voice Message"
					} else {
						quotedText = "🎵 Audio"
					}
				} else if quotedMsg.GetViewOnceMessage().GetMessage().GetVideoMessage() != nil {
					quotedText = "🎥 Video (View Once)"
				} else if quotedMsg.GetViewOnceMessage().GetMessage().GetImageMessage() != nil {
					quotedText = "📷 Photo (View Once)"
				}
			} else if quotedMsg.GetViewOnceMessageV2() != nil {
				// Handle ViewOnceV2 messages
				if quotedMsg.GetViewOnceMessageV2().GetMessage().GetAudioMessage() != nil {
					if quotedMsg.GetViewOnceMessageV2().GetMessage().GetAudioMessage().GetPTT() {
						quotedText = "🎤 Voice Message"
					} else {
						quotedText = "🎵 Audio"
					}
				}
			} else if quotedMsg.GetDocumentMessage() != nil {
				// Document message - show filename
				if quotedMsg.GetDocumentMessage().GetFileName() != "" {
					quotedText = "📎 " + quotedMsg.GetDocumentMessage().GetFileName()
				} else {
					quotedText = "📎 Document"
				}
			} else if quotedMsg.GetStickerMessage() != nil {
				quotedText = "Sticker"
			}

			if quotedText != "" {
				if quotedContext := quotedMsg.GetExtendedTextMessage().GetContextInfo(); quotedContext != nil {
					quotedText = w.formatMentions(quotedText, quotedContext.GetMentionedJID())
				}
				quotedBody = &quotedText
			}
		}
	}

	// Resolve the quoted author before emitting a live message. History loading
	// performs a second enrichment pass, but without this the first render falls
	// back to the generic "Contact" label until the conversation is reloaded.
	if quotedSenderID != nil && *quotedSenderID != "" {
		if quotedSenderJID, err := types.ParseJID(*quotedSenderID); err == nil {
			if quotedSenderJID.Server == types.DefaultUserServer {
				quotedSenderJID = quotedSenderJID.ToNonAD()
			}
			resolvedID := quotedSenderJID.String()
			if chatJID.Server == types.GroupServer {
				if resolved, resolveErr := w.resolveContactIDForGroup(resolvedID, chatJID); resolveErr == nil && resolved != "" {
					resolvedID = resolved
				}
			} else if resolved, resolveErr := w.resolveContactID(resolvedID); resolveErr == nil && resolved != "" {
				resolvedID = resolved
			}
			*quotedSenderID = resolvedID
			if resolvedJID, parseErr := types.ParseJID(resolvedID); parseErr == nil {
				if chatJID.Server == types.GroupServer {
					quotedSenderName = w.lookupSenderNameInGroup(resolvedJID, chatJID)
				} else {
					quotedSenderName = w.lookupSenderName(resolvedJID)
				}
			}
		}
	}
	if quotedSenderName == "" && quotedMessageID != nil && db.DB != nil {
		var quoted models.Message
		if err := db.DB.Select("sender_id", "sender_name").
			Where("protocol_msg_id = ? AND protocol_conv_id = ?", *quotedMessageID, core.BuildConvID(w.getInstanceId(), convID)).
			First(&quoted).Error; err == nil {
			quotedSenderName = quoted.SenderName
			if (quotedSenderID == nil || *quotedSenderID == "") && quoted.SenderID != "" {
				quotedID := quoted.SenderID
				quotedSenderID = &quotedID
			}
		}
	}

	// Get timestamp
	timestamp := evt.Info.Timestamp

	// Extract attachments (download and cache them)
	attachments := w.extractAttachments(evt)
	var attachmentsJSON string
	if len(attachments) > 0 {
		attJSON, err := json.Marshal(attachments)
		if err == nil {
			attachmentsJSON = string(attJSON)
			fmt.Printf("WhatsApp: Extracted %d attachments for message %s: %s\n", len(attachments), msgID, attachmentsJSON)
		} else {
			fmt.Printf("WhatsApp: Failed to marshal attachments: %v\n", err)
		}
	} else {
		// Check if message has media but no attachments were extracted
		if msg.GetImageMessage() != nil || msg.GetVideoMessage() != nil || msg.GetAudioMessage() != nil || msg.GetDocumentMessage() != nil || msg.GetStickerMessage() != nil {
			fmt.Printf("WhatsApp: Message %s has media but no attachments were extracted\n", msgID)
		}
	}

	// Get sender avatar URL (only for messages not from me)
	var senderAvatarURL string
	if !isFromMe {
		// First, try to get avatar from cached conversations
		w.mu.RLock()
		if cached, exists := w.conversations[senderID]; exists && cached.AvatarURL != "" {
			senderAvatarURL = cached.AvatarURL
			w.mu.RUnlock()
		} else {
			w.mu.RUnlock()
			// Check if avatar is already being loaded to avoid duplicate requests
			w.avatarLoadingMu.Lock()
			isLoading := w.avatarLoading[senderID]
			if !isLoading {
				w.avatarLoading[senderID] = true
			}
			w.avatarLoadingMu.Unlock()

			// Skip synchronous avatar loading to avoid API spam and blocking
			// Avatars will be loaded on-demand via RefreshContact or during initial sync
			w.avatarLoadingMu.Lock()
			delete(w.avatarLoading, senderID)
			w.avatarLoadingMu.Unlock()
		}
	}

	// Persist real profile names discovered on messages, including group
	// participants. Otherwise a phone-number placeholder in LinkedAccount can
	// permanently hide a PushName that is already visible on message senders.
	if !isFromMe && senderName != "" && senderName != senderID && !isPhoneNumber(senderName) {
		w.updateLinkedAccountName(senderID, senderName)
	}

	var isEdited bool
	var editedTimestamp *time.Time
	w.pendingEditsMu.Lock()
	if edit, ok := w.pendingEdits[msgID]; ok {
		body = edit.Body
		isEdited = true
		ts := edit.EditedTimestamp
		editedTimestamp = &ts
		delete(w.pendingEdits, msgID)
	}
	w.pendingEditsMu.Unlock()

	result := &models.Message{
		// Frontend message caches and persisted conversations are keyed by the
		// namespaced ID. Emitting the raw JID here updates the sidebar preview,
		// but misses the cache of an already-open conversation.
		ProtocolConvID:   core.BuildConvID(w.getInstanceId(), convID),
		ProtocolMsgID:    msgID,
		SenderID:         senderID,
		SenderName:       senderName,
		SenderAvatarURL:  senderAvatarURL,
		Body:             body,
		Timestamp:        timestamp,
		IsFromMe:         isFromMe,
		IsEdited:         isEdited,
		EditedTimestamp:  editedTimestamp,
		IsForwarded:      isForwarded,
		HighlightReasons: highlightReasons,
		Attachments:      attachmentsJSON,
		QuotedMessageID:  quotedMessageID,
		QuotedSenderID:   quotedSenderID,
		QuotedBody:       quotedBody,
		CallType:         callType,
		CallDurationSecs: callDurationSecs,
		CallParticipants: callParticipants,
		CallOutcome:      callOutcome,
		CallIsVideo:      callIsVideo,
		Poll:             poll,
	}
	if poll != nil {
		result.PollTransportSenderID = evt.Info.Sender.String()
		result.PollEncKey = whatsappPollEncKey(evt.Message)
		if len(result.PollEncKey) > 0 {
			w.registerPollSecret(evt.Info.Chat, evt.Info.Sender, evt.Info.ID, result.PollEncKey)
		}
	}
	return result
}

func whatsappPollEncKey(msg *waE2E.Message) []byte {
	if msg == nil {
		return nil
	}
	creation := whatsappPollCreation(msg)
	if creation != nil && len(creation.GetEncKey()) > 0 {
		return creation.GetEncKey()
	}
	if ctxInfo := msg.GetMessageContextInfo(); ctxInfo != nil && len(ctxInfo.GetMessageSecret()) > 0 {
		return ctxInfo.GetMessageSecret()
	}
	if nested := msg.GetPollCreationMessageV4().GetMessage(); nested != nil && nested != msg {
		if ctxInfo := nested.GetMessageContextInfo(); ctxInfo != nil && len(ctxInfo.GetMessageSecret()) > 0 {
			return ctxInfo.GetMessageSecret()
		}
	}
	return nil
}

func (w *WhatsAppProvider) registerPollSecret(chat types.JID, sender types.JID, msgID string, encKey []byte) {
	if len(encKey) == 0 || msgID == "" || w.deviceStore == nil || w.deviceStore.MsgSecrets == nil {
		return
	}
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	id := types.MessageID(msgID)
	_ = w.deviceStore.MsgSecrets.PutMessageSecret(ctx, chat, sender, id, encKey)
	if !sender.IsEmpty() {
		_ = w.deviceStore.MsgSecrets.PutMessageSecret(ctx, chat, sender.ToNonAD(), id, encKey)
	}
	if chat.Server == types.GroupServer {
		_ = w.deviceStore.MsgSecrets.PutMessageSecret(ctx, chat, types.EmptyJID, id, encKey)
	}
}

func whatsappPollCreation(msg *waE2E.Message) *waE2E.PollCreationMessage {
	if msg == nil {
		return nil
	}
	for _, poll := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(), msg.GetPollCreationMessageV5(),
		msg.GetPollCreationMessageV6(),
	} {
		if poll != nil {
			return poll
		}
	}
	// V4 is the only poll version wrapped in FutureProofMessage. whatsmeow's
	// generic event unwrapping intentionally leaves this field in place, so
	// inspect its nested message explicitly.
	if nested := msg.GetPollCreationMessageV4().GetMessage(); nested != nil && nested != msg {
		return whatsappPollCreation(nested)
	}
	return nil
}

func canonicalWhatsAppPoll(msg *waE2E.Message) *models.Poll {
	creation := whatsappPollCreation(msg)
	if creation == nil {
		return canonicalWhatsAppPollSnapshot(msg)
	}
	options := make([]models.PollOption, 0, len(creation.GetOptions()))
	for _, option := range creation.GetOptions() {
		if option == nil {
			continue
		}
		text := option.GetOptionName()
		hash := sha256.Sum256([]byte(text))
		options = append(options, models.PollOption{ID: hex.EncodeToString(hash[:]), Text: text})
	}
	maxSelections := int(creation.GetSelectableOptionsCount())
	if maxSelections <= 0 {
		maxSelections = len(options)
	}
	endTime := creation.GetEndTime()
	closed := false
	if endTime > 0 {
		if endTime < 1_000_000_000_000 {
			closed = endTime <= time.Now().Unix()
		} else {
			closed = endTime <= time.Now().UnixMilli()
		}
	}
	return &models.Poll{
		Question: creation.GetName(), Options: options, MaxSelections: maxSelections,
		Closed:                closed,
		VoterDetailsAvailable: !creation.GetHideParticipantName(),
	}
}

func canonicalWhatsAppPollSnapshot(msg *waE2E.Message) *models.Poll {
	if msg == nil {
		return nil
	}
	snapshot := msg.GetPollResultSnapshotMessage()
	if snapshot == nil {
		snapshot = msg.GetPollResultSnapshotMessageV3()
	}
	if snapshot == nil {
		return nil
	}
	options := make([]models.PollOption, 0, len(snapshot.GetPollVotes()))
	totalVoters := 0
	for _, vote := range snapshot.GetPollVotes() {
		if vote == nil {
			continue
		}
		text := vote.GetOptionName()
		hash := sha256.Sum256([]byte(text))
		count := int(vote.GetOptionVoteCount())
		if count > totalVoters {
			totalVoters = count
		}
		options = append(options, models.PollOption{ID: hex.EncodeToString(hash[:]), Text: text, Votes: count})
	}
	// Snapshots expose aggregates but not the encrypted creation key required to
	// submit a vote, so represent them honestly as a read-only result.
	return &models.Poll{Question: snapshot.GetName(), Options: options, MaxSelections: 1, Closed: true, TotalVoters: totalVoters}
}

func (w *WhatsAppProvider) isDirectlyMentioned(mentionedJIDs []string) bool {
	if w.client == nil || w.client.Store == nil || w.client.Store.ID == nil {
		return false
	}
	self := w.client.Store.ID.ToNonAD()
	for _, raw := range mentionedJIDs {
		mentioned, err := types.ParseJID(raw)
		if err == nil && mentioned.ToNonAD().User == self.User {
			return true
		}
	}
	return false
}

// unwrapForwardedMessage handles the bot-forwarded wrapper introduced by
// WhatsApp. whatsmeow unwraps the older future-proof wrappers (ephemeral,
// view-once, document-with-caption, etc.), but currently leaves this one in
// place. Without unwrapping it, the message is persisted with no body or
// attachment: the frontend hides it while its unread entry remains visible.
func unwrapForwardedMessage(msg *waE2E.Message) *waE2E.Message {
	for msg != nil {
		forwarded := msg.GetBotForwardedMessage()
		if forwarded == nil || forwarded.GetMessage() == nil {
			return msg
		}
		msg = forwarded.GetMessage()
	}
	return nil
}

// formatMentions turns WhatsApp's wire representation (@<JID user>) into a
// Markdown link with the contact's display name. The loom:// URL is handled by
// MessageText in the frontend and opens the corresponding local conversation.
func (w *WhatsAppProvider) formatMentions(body string, mentionedJIDs []string) string {
	for _, mentionedJID := range mentionedJIDs {
		jid, err := types.ParseJID(mentionedJID)
		if err != nil || jid.IsEmpty() || jid.User == "" {
			continue
		}

		targetJID := mentionedJID
		if resolvedJID, err := w.resolveContactID(mentionedJID); err == nil && resolvedJID != "" {
			targetJID = resolvedJID
		}

		displayName := w.lookupDisplayName(jid, "")
		if displayName == "" {
			displayName = jid.User
		}

		// Escape the characters that could otherwise alter the surrounding
		// Markdown document when a contact has them in their profile name.
		displayName = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]").Replace(displayName)
		link := "[@" + displayName + "](loom://conversation?accountId=" + url.QueryEscape(targetJID) +
			"&instanceId=" + url.QueryEscape(w.getInstanceId()) + ")"
		body = strings.ReplaceAll(body, "@"+jid.User, link)
	}
	return body
}

// formatLegacyPersistedMentions repairs quoted bodies saved before Loom
// normalized mentions embedded in WhatsApp's quoted-message payload.
func (w *WhatsAppProvider) formatLegacyPersistedMentions(body string) string {
	for _, match := range legacyWhatsAppMentionPattern.FindAllStringSubmatch(body, -1) {
		body = w.formatMentions(body, []string{match[1] + "@lid"})
	}
	return body
}

func (w *WhatsAppProvider) storeMessagesForConversation(convID string, messages []models.Message) (int, error) {
	if convID == "" || len(messages) == 0 {
		return 0, nil
	}

	// Always store under the namespaced key so that two WhatsApp instances talking
	// to the same contact produce distinct ProtocolConvID values in the database.
	convID = core.BuildConvID(w.getInstanceId(), core.StripConvID(convID))

	// SQLite is the source of truth. Do not publish/cache a message that failed
	// to persist: doing so advances the live stream while leaving a permanent
	// hole after restart.
	if db.DB != nil {
		if err := w.persistMessageBatch(convID, messages); err != nil {
			return 0, err
		}
	}

	w.mu.Lock()
	existing := append([]models.Message{}, w.conversationMessages[convID]...)
	combined := append(existing, messages...)

	sort.SliceStable(combined, func(i, j int) bool {
		return combined[i].Timestamp.Before(combined[j].Timestamp)
	})

	seenIndexes := make(map[string]int, len(combined))
	dedup := make([]models.Message, 0, len(combined))
	for _, msg := range combined {
		key := msg.ProtocolMsgID
		if key != "" {
			if index, exists := seenIndexes[key]; exists {
				// A live-location sample (or another newer representation of the
				// same protocol message) must replace the cached older value, but
				// preserve edited body if the new representation does not have edit metadata.
				if dedup[index].IsEdited && !msg.IsEdited {
					msg.Body = dedup[index].Body
					msg.IsEdited = true
					msg.EditedTimestamp = dedup[index].EditedTimestamp
				}
				dedup[index] = msg
				continue
			}
			seenIndexes[key] = len(dedup)
		}
		dedup = append(dedup, msg)
	}

	w.setCachedConversationMessagesLocked(convID, dedup)
	total := len(w.conversationMessages[convID])
	w.mu.Unlock()

	return total, nil
}

func (w *WhatsAppProvider) persistMessageBatch(convID string, messages []models.Message) error {
	messageIDs := make([]string, 0, len(messages))
	for i := range messages {
		if messages[i].ProtocolMsgID != "" {
			messageIDs = append(messageIDs, messages[i].ProtocolMsgID)
		}
	}
	if len(messageIDs) == 0 {
		return nil
	}

	return db.Transaction(db.DB, func(tx *gorm.DB) error {
		var conversationID uint
		var conversation models.Conversation
		conversationErr := db.ForProvider(tx, w.getInstanceId()).Conversations().
			Select("id").Where("protocol_conv_id = ?", convID).First(&conversation).Error
		if conversationErr == nil {
			conversationID = conversation.ID
		} else if !errors.Is(conversationErr, gorm.ErrRecordNotFound) && !strings.Contains(conversationErr.Error(), "no such table: conversations") {
			return fmt.Errorf("resolve conversation %s: %w", convID, conversationErr)
		}
		var stored []models.Message
		if err := tx.Where("protocol_msg_id IN ?", messageIDs).Find(&stored).Error; err != nil {
			return err
		}
		storedByID := make(map[string]models.Message, len(stored))
		storedDatabaseIDs := make([]uint, 0, len(stored))
		for i := range stored {
			storedByID[stored[i].ProtocolMsgID] = stored[i]
			storedDatabaseIDs = append(storedDatabaseIDs, stored[i].ID)
		}
		type reactionKey struct {
			MessageID uint
			UserID    string
			Emoji     string
		}
		existingReactions := make(map[reactionKey]struct{})
		type receiptKey struct {
			MessageID   uint
			UserID      string
			ReceiptType string
		}
		existingReceipts := make(map[receiptKey]struct{})
		if len(storedDatabaseIDs) > 0 {
			var reactions []models.Reaction
			if err := tx.Where("message_id IN ?", storedDatabaseIDs).Find(&reactions).Error; err != nil {
				return err
			}
			for i := range reactions {
				existingReactions[reactionKey{MessageID: reactions[i].MessageID, UserID: reactions[i].UserID, Emoji: reactions[i].Emoji}] = struct{}{}
			}
			var receipts []models.MessageReceipt
			if err := tx.Where("message_id IN ?", storedDatabaseIDs).Find(&receipts).Error; err != nil {
				return err
			}
			for i := range receipts {
				existingReceipts[receiptKey{MessageID: receipts[i].MessageID, UserID: receipts[i].UserID, ReceiptType: receipts[i].ReceiptType}] = struct{}{}
			}
		}

		for i := range messages {
			if messages[i].ProtocolMsgID == "" {
				continue
			}
			msg := messages[i]
			msg.ProtocolConvID = convID
			if conversationID != 0 {
				msg.ConversationID = conversationID
			}
			existing, found := storedByID[msg.ProtocolMsgID]
			if !found {
				msg.ID = 0
				if err := tx.Omit("Reactions", "Receipts").Create(&msg).Error; err != nil {
					return err
				}
				storedByID[msg.ProtocolMsgID] = msg
			} else {
				if existing.IsEdited && !msg.IsEdited {
					msg.Body = existing.Body
					msg.IsEdited = true
					msg.EditedTimestamp = existing.EditedTimestamp
				}
				if len(existing.PollEncKey) > 0 && len(msg.PollEncKey) == 0 {
					msg.PollEncKey = existing.PollEncKey
				}
				msg.ID = existing.ID
				if err := tx.Omit("Reactions", "Receipts").Save(&msg).Error; err != nil {
					return err
				}
			}
			for _, reaction := range msg.Reactions {
				key := reactionKey{MessageID: msg.ID, UserID: reaction.UserID, Emoji: reaction.Emoji}
				if _, found := existingReactions[key]; !found {
					reaction.ID = 0
					reaction.MessageID = msg.ID
					if err := tx.Create(&reaction).Error; err != nil {
						return err
					}
					existingReactions[key] = struct{}{}
				}
			}
			for _, receipt := range msg.Receipts {
				key := receiptKey{MessageID: msg.ID, UserID: receipt.UserID, ReceiptType: receipt.ReceiptType}
				if _, found := existingReceipts[key]; !found {
					receipt.ID = 0
					receipt.MessageID = msg.ID
					if err := tx.Create(&receipt).Error; err != nil {
						return err
					}
					existingReceipts[key] = struct{}{}
				}
			}
		}
		return nil
	})
}

// setCachedConversationMessagesLocked stores a bounded slice and evicts the
// least-recent conversation when the global cache is full. SQLite remains the
// source of truth, so eviction only trades a future DB read for lower RAM use.
// The caller must hold w.mu for writing.
func (w *WhatsAppProvider) setCachedConversationMessagesLocked(convID string, messages []models.Message) {
	if convID == "" {
		return
	}
	if w.conversationMessages == nil {
		w.conversationMessages = make(map[string][]models.Message)
	}
	if len(messages) > maxMessagesPerConversation {
		messages = messages[len(messages)-maxMessagesPerConversation:]
	}
	// Copy into a right-sized backing array so an evicted prefix cannot remain
	// referenced by a larger history-sync allocation.
	boundedMessages := append([]models.Message(nil), messages...)

	if _, exists := w.conversationMessages[convID]; !exists && len(w.conversationMessages) >= maxCachedConversations {
		var oldestConvID string
		var oldestTimestamp time.Time
		for cachedConvID, cachedMessages := range w.conversationMessages {
			latestTimestamp := time.Time{}
			if len(cachedMessages) > 0 {
				latestTimestamp = cachedMessages[len(cachedMessages)-1].Timestamp
			}
			if oldestConvID == "" || latestTimestamp.Before(oldestTimestamp) {
				oldestConvID = cachedConvID
				oldestTimestamp = latestTimestamp
			}
		}
		delete(w.conversationMessages, oldestConvID)
	}

	w.conversationMessages[convID] = boundedMessages
}

func (w *WhatsAppProvider) appendMessageToConversation(msg *models.Message) error {
	if msg == nil {
		return nil
	}
	if msg.CallType != "" {
		fmt.Printf("WhatsApp: [CALL MSG] appendMessageToConversation called for call message: ProtocolMsgID=%s, ProtocolConvID=%s, CallType=%s\n",
			msg.ProtocolMsgID, msg.ProtocolConvID, msg.CallType)
	}
	_, err := w.storeMessagesForConversation(msg.ProtocolConvID, []models.Message{*msg})
	return err
}

func reconcileDuplicateMessage(existing, incoming *models.Message) {
	if existing == nil || incoming == nil {
		return
	}
	// Late summaries enrich calls; older replays must not erase known duration.
	if incoming.CallType != "" && (existing.CallDurationSecs == nil ||
		(incoming.CallDurationSecs != nil && *incoming.CallDurationSecs > 0)) {
		existing.CallType = incoming.CallType
		existing.CallIsVideo = incoming.CallIsVideo
		if incoming.CallOutcome != "" {
			existing.CallOutcome = incoming.CallOutcome
		}
		if incoming.CallDurationSecs != nil && *incoming.CallDurationSecs > 0 {
			existing.CallDurationSecs = incoming.CallDurationSecs
		}
		if incoming.CallParticipants != "" {
			existing.CallParticipants = incoming.CallParticipants
		}
	}
	if incoming.IsEdited {
		existing.Body = incoming.Body
		existing.IsEdited = true
		existing.EditedTimestamp = incoming.EditedTimestamp
	} else if !existing.IsEdited && incoming.Body != "" {
		existing.Body = incoming.Body
	}
	if incoming.Attachments != "" {
		existing.Attachments = incoming.Attachments
	}
	if existing.Poll == nil && incoming.Poll != nil {
		existing.Poll = incoming.Poll
		existing.PollTransportSenderID = incoming.PollTransportSenderID
	}
	if len(existing.PollEncKey) == 0 && len(incoming.PollEncKey) > 0 {
		existing.PollEncKey = incoming.PollEncKey
	}
}

// VotePoll replaces the current user's complete selection, matching WhatsApp's
// poll semantics (including an empty selection to withdraw a vote).
func (w *WhatsAppProvider) VotePoll(conversationID, messageID string, optionIDs []string) error {
	if err := w.ensureConnectedForPollVote(); err != nil {
		return err
	}
	if w.client.Store == nil || w.client.Store.ID == nil {
		return fmt.Errorf("WhatsApp account identity is unavailable")
	}
	var pollMessage models.Message
	if db.DB == nil || db.DB.Where("protocol_msg_id = ? AND protocol_conv_id = ?", messageID, core.BuildConvID(w.getInstanceId(), core.StripConvID(conversationID))).First(&pollMessage).Error != nil {
		return fmt.Errorf("poll message %s was not found", messageID)
	}
	if pollMessage.Poll == nil || pollMessage.Poll.Closed {
		return fmt.Errorf("poll is unavailable or closed")
	}
	wanted := make(map[string]struct{}, len(optionIDs))
	for _, id := range optionIDs {
		wanted[id] = struct{}{}
	}
	if len(wanted) > pollMessage.Poll.MaxSelections {
		return fmt.Errorf("poll allows at most %d selections", pollMessage.Poll.MaxSelections)
	}
	optionNames := make([]string, 0, len(wanted))
	for _, option := range pollMessage.Poll.Options {
		if _, ok := wanted[option.ID]; ok {
			optionNames = append(optionNames, option.Text)
			delete(wanted, option.ID)
		}
	}
	if len(wanted) > 0 {
		return fmt.Errorf("unknown poll option")
	}
	chat, err := types.ParseJID(core.StripConvID(conversationID))
	if err != nil {
		return fmt.Errorf("invalid poll conversation: %w", err)
	}
	pollSenderID := pollMessage.PollTransportSenderID
	if pollSenderID == "" {
		pollSenderID = pollMessage.SenderID
	}
	sender, err := types.ParseJID(pollSenderID)
	if err != nil {
		return fmt.Errorf("invalid poll sender: %w", err)
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: pollMessage.IsFromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            types.MessageID(messageID), Timestamp: pollMessage.Timestamp,
	}
	vote, err := w.client.BuildPollVote(w.ctx, info, optionNames)
	if err != nil {
		return fmt.Errorf("build poll vote: %w", err)
	}
	if _, err = w.client.SendMessage(w.ctx, chat, vote); err != nil {
		return fmt.Errorf("send poll vote: %w", err)
	}
	// WhatsApp does not echo messages sent by this client back as Message events.
	// Apply the acknowledged vote locally instead of waiting for our own echo.
	selected := make(map[string]struct{}, len(optionIDs))
	for _, id := range optionIDs {
		selected[id] = struct{}{}
	}
	voterID := w.NormalizeParticipantID(w.client.Store.ID.ToNonAD().String())
	if err := w.applyPollVote(pollMessage.ProtocolConvID, messageID, selected, voterID, w.client.Store.PushName, true, true); err != nil {
		w.log("WhatsApp: Poll vote %s sent, but local update failed: %v\n", messageID, err)
		return fmt.Errorf("vote sent but local poll update failed: %w", err)
	}
	w.log("WhatsApp: Poll vote %s acknowledged and applied locally (%d selected options)\n", messageID, len(selected))
	return nil
}

func (w *WhatsAppProvider) ensureConnectedForPollVote() error {
	w.mu.RLock()
	client := w.client
	ctx := w.ctx
	w.mu.RUnlock()
	if client == nil || ctx == nil {
		return fmt.Errorf("WhatsApp client is not initialized")
	}
	if client.IsConnected() && client.IsLoggedIn() {
		return nil
	}
	w.log("WhatsApp: Poll vote requested while websocket is disconnected; reconnecting\n")
	if err := w.Connect(); err != nil {
		return fmt.Errorf("reconnect WhatsApp before poll vote: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if client.IsConnected() && client.IsLoggedIn() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("WhatsApp websocket did not reconnect in time")
}

func (w *WhatsAppProvider) handlePollVote(evt *events.Message, emit bool) bool {
	update := evt.Message.GetPollUpdateMessage()
	if update == nil {
		return false
	}
	key := update.GetPollCreationMessageKey()
	if key == nil || key.GetID() == "" {
		return true
	}
	decrypted, err := w.client.DecryptPollVote(w.ctx, evt)
	if err != nil {
		convID := core.BuildConvID(w.getInstanceId(), w.normalizeChatJID(evt.Info.Chat).String())
		var stored models.Message
		if db.DB != nil && db.DB.Where("protocol_msg_id = ? AND protocol_conv_id = ?", key.GetID(), convID).First(&stored).Error == nil && len(stored.PollEncKey) > 0 {
			senderJID, _ := types.ParseJID(key.GetParticipant())
			if senderJID.IsEmpty() {
				senderJID, _ = types.ParseJID(stored.SenderID)
			}
			w.registerPollSecret(evt.Info.Chat, senderJID, key.GetID(), stored.PollEncKey)
			if !evt.Info.Sender.IsEmpty() {
				w.registerPollSecret(evt.Info.Chat, evt.Info.Sender, key.GetID(), stored.PollEncKey)
			}
			decrypted, err = w.client.DecryptPollVote(w.ctx, evt)
		}
	}
	if err != nil {
		w.log("WhatsApp: Failed to decrypt live poll vote for %s: %v\n", key.GetID(), err)
		return true
	}
	if db.DB != nil && evt.Info.ID != "" {
		db.DB.Model(&models.Message{}).
			Where("protocol_msg_id = ? AND protocol_conv_id = ?", evt.Info.ID, core.BuildConvID(w.getInstanceId(), w.normalizeChatJID(evt.Info.Chat).String())).
			Updates(map[string]interface{}{"is_deleted": true, "deleted_reason": "poll_vote_applied"})
	}
	convID := core.BuildConvID(w.getInstanceId(), w.normalizeChatJID(evt.Info.Chat).String())
	selected := make(map[string]struct{}, len(decrypted.GetSelectedOptions()))
	for _, hash := range decrypted.GetSelectedOptions() {
		selected[hex.EncodeToString(hash)] = struct{}{}
	}
	voterID := w.NormalizeParticipantID(evt.Info.Sender.String())
	voterName := evt.Info.PushName
	if evt.Info.IsFromMe && w.client.Store != nil && w.client.Store.ID != nil {
		voterID = w.NormalizeParticipantID(w.client.Store.ID.ToNonAD().String())
	}
	if err := w.applyPollVote(convID, key.GetID(), selected, voterID, voterName, evt.Info.IsFromMe, emit); err != nil {
		w.log("WhatsApp: Failed to apply poll vote for %s: %v\n", key.GetID(), err)
	}
	return true
}

// applyPollVote handles both received votes and locally acknowledged votes.
// Reload inside the retryable transaction so concurrent voters are not lost.
func (w *WhatsAppProvider) applyPollVote(convID, messageID string, selected map[string]struct{}, voterID, voterName string, isFromMe, emit bool) error {
	if db.DB == nil || w.getInstanceId() == "" || voterID == "" {
		return fmt.Errorf("poll vote requires a database, provider instance and voter")
	}
	if core.BuildConvID(w.getInstanceId(), core.StripConvID(convID)) != convID {
		return fmt.Errorf("poll conversation belongs to another provider instance")
	}
	var message models.Message
	if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		message = models.Message{}
		if err := db.ForProvider(tx, w.getInstanceId()).MessagesForConversation(convID).Where("protocol_msg_id = ?", messageID).First(&message).Error; err != nil {
			return err
		}
		if message.Poll == nil {
			return fmt.Errorf("message has no poll")
		}
		applyWhatsAppPollSelection(&message, selected, voterID, voterName, isFromMe)
		return tx.Model(&message).Select("Poll", "PollVoteState").Updates(&message).Error
	}); err != nil {
		return err
	}
	w.mu.Lock()
	if cached := w.conversationMessages[convID]; cached != nil {
		for index := range cached {
			if cached[index].ProtocolMsgID == message.ProtocolMsgID {
				cached[index].Poll = message.Poll
				cached[index].PollVoteState = message.PollVoteState
			}
		}
	}
	w.mu.Unlock()
	if emit {
		select {
		case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: message, IsUpdate: true}:
		default:
		}
	}
	return nil
}

func applyWhatsAppPollSelection(message *models.Message, selected map[string]struct{}, voterID, voterName string, isFromMe bool) {
	if message.PollVoteState == nil {
		message.PollVoteState = make(map[string][]string)
		for _, option := range message.Poll.Options {
			for _, voter := range option.Voters {
				message.PollVoteState[option.ID] = append(message.PollVoteState[option.ID], voter.UserID)
			}
		}
	}
	for index := range message.Poll.Options {
		option := &message.Poll.Options[index]
		keptIDs := message.PollVoteState[option.ID][:0]
		for _, existingID := range message.PollVoteState[option.ID] {
			if existingID != voterID {
				keptIDs = append(keptIDs, existingID)
			}
		}
		message.PollVoteState[option.ID] = keptIDs
		if _, ok := selected[option.ID]; ok {
			message.PollVoteState[option.ID] = append(message.PollVoteState[option.ID], voterID)
		}
		option.Votes = len(message.PollVoteState[option.ID])
		if message.Poll.VoterDetailsAvailable {
			keptVoters := option.Voters[:0]
			for _, voter := range option.Voters {
				if voter.UserID != voterID {
					keptVoters = append(keptVoters, voter)
				}
			}
			option.Voters = keptVoters
			if _, ok := selected[option.ID]; ok {
				option.Voters = append(option.Voters, models.PollVoter{UserID: voterID, DisplayName: voterName})
			}
		} else {
			option.Voters = nil
		}
		if isFromMe {
			option.Selected = selectedContains(selected, option.ID)
		}
	}
	uniqueVoters := make(map[string]struct{})
	for _, voterIDs := range message.PollVoteState {
		for _, id := range voterIDs {
			uniqueVoters[id] = struct{}{}
		}
	}
	message.Poll.TotalVoters = len(uniqueVoters)
}

func (w *WhatsAppProvider) applyHistoricalPollUpdates(message *models.Message, updates []*waWeb.PollUpdate) {
	if message == nil || message.Poll == nil || len(updates) == 0 {
		return
	}
	if message.PollVoteState == nil {
		message.PollVoteState = make(map[string][]string)
	}
	selfID := ""
	if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
		selfID = w.NormalizeParticipantID(w.client.Store.ID.ToNonAD().String())
	}
	voterNames := make(map[string]string)
	for _, update := range updates {
		if update == nil || update.GetVote() == nil || update.GetPollUpdateMessageKey() == nil {
			continue
		}
		key := update.GetPollUpdateMessageKey()
		voterID := ""
		if key.GetFromMe() {
			voterID = selfID
		} else {
			voterID = w.NormalizeParticipantID(key.GetParticipant())
		}
		if voterID == "" {
			continue
		}
		selected := make(map[string]struct{}, len(update.GetVote().GetSelectedOptions()))
		for _, hash := range update.GetVote().GetSelectedOptions() {
			selected[hex.EncodeToString(hash)] = struct{}{}
		}
		for optionIndex := range message.Poll.Options {
			option := &message.Poll.Options[optionIndex]
			kept := message.PollVoteState[option.ID][:0]
			for _, existingVoter := range message.PollVoteState[option.ID] {
				if existingVoter != voterID {
					kept = append(kept, existingVoter)
				}
			}
			message.PollVoteState[option.ID] = kept
			if _, chosen := selected[option.ID]; chosen {
				message.PollVoteState[option.ID] = append(message.PollVoteState[option.ID], voterID)
			}
		}
	}

	allVoters := make(map[string]struct{})
	for optionIndex := range message.Poll.Options {
		option := &message.Poll.Options[optionIndex]
		option.Voters = option.Voters[:0]
		option.Selected = false
		for _, voterID := range message.PollVoteState[option.ID] {
			allVoters[voterID] = struct{}{}
			if voterID == selfID {
				option.Selected = true
			}
			name := voterNames[voterID]
			if name == "" {
				if jid, err := types.ParseJID(voterID); err == nil {
					name = w.lookupDisplayName(jid, "")
				}
				voterNames[voterID] = name
			}
			option.Voters = append(option.Voters, models.PollVoter{UserID: voterID, DisplayName: name})
		}
		option.Votes = len(message.PollVoteState[option.ID])
	}
	message.Poll.TotalVoters = len(allVoters)
	message.Poll.VoterDetailsAvailable = len(allVoters) > 0
}

func (w *WhatsAppProvider) applyPollSnapshot(message *models.Message, webMsgInfo *waWeb.WebMessageInfo) int {
	if message == nil || message.Poll == nil || webMsgInfo == nil {
		return 0
	}
	updates := webMsgInfo.GetPollUpdates()
	w.applyHistoricalPollUpdates(message, updates)
	return len(updates)
}

func selectedContains(selected map[string]struct{}, id string) bool {
	_, ok := selected[id]
	return ok
}

func (w *WhatsAppProvider) hasConversationHistory(convID string) bool {
	// First check in-memory cache
	w.mu.RLock()
	if len(w.conversationMessages[convID]) > 0 {
		w.mu.RUnlock()
		return true
	}
	w.mu.RUnlock()

	// If not in cache, check database
	if db.DB != nil {
		var count int64
		err := db.DB.Model(&models.Message{}).
			Where("protocol_conv_id = ?", convID).
			Count(&count).Error
		if err == nil && count > 0 {
			return true
		}

		// Also check if convID is a LID and try to resolve it
		// Messages might be stored with resolved JID while contact has LID
		if jid, parseErr := types.ParseJID(convID); parseErr == nil && jid.Server == "lid" {
			if resolvedID, resolveErr := w.resolveContactID(convID); resolveErr == nil && resolvedID != convID {
				var resolvedCount int64
				if err := db.DB.Model(&models.Message{}).
					Where("protocol_conv_id = ?", resolvedID).
					Count(&resolvedCount).Error; err == nil && resolvedCount > 0 {
					return true
				}
			}
		}
	}

	return false
}

func (w *WhatsAppProvider) cacheMessagesFromHistory(history *waHistorySync.HistorySync) bool {
	fmt.Printf("WhatsApp: [CACHE_MESSAGES] cacheMessagesFromHistory called\n")
	if history == nil || w.client == nil {
		fmt.Printf("WhatsApp: [CACHE_MESSAGES] Skipping - history=%v, client=%v\n", history != nil, w.client != nil)
		return true
	}
	persistedAll := true

	conversations := history.GetConversations()
	fmt.Printf("WhatsApp: [CACHE_MESSAGES] Processing %d conversations for messages\n", len(conversations))
	for _, conv := range conversations {
		if conv == nil {
			continue
		}
		convID := conv.GetID()
		if convID == "" {
			continue
		}
		chatJID, err := types.ParseJID(convID)
		if err != nil {
			continue
		}
		// Normalize LID JIDs to phone number JIDs so messages are stored under the
		// canonical ID and not duplicated across "267859930403006@lid" / "33617590388@s.whatsapp.net".
		if chatJID.Server == "lid" {
			if normalized := w.normalizeChatJID(chatJID); normalized.Server != "lid" {
				fmt.Printf("WhatsApp: [CACHE_MESSAGES] Normalized conv LID %s → %s\n", convID, normalized.String())
				chatJID = normalized
				convID = normalized.String()
			}
		}
		historyMsgs := conv.GetMessages()
		fmt.Printf("WhatsApp: [CACHE_MESSAGES] Conversation %s has %d messages in history\n", convID, len(historyMsgs))
		if len(historyMsgs) == 0 {
			continue
		}

		converted := make([]models.Message, 0, len(historyMsgs))
		historyReactions := make([]core.ReactionEvent, 0)
		historyPollVotes := make([]*events.Message, 0)
		for _, hMsg := range historyMsgs {
			if hMsg == nil || hMsg.GetMessage() == nil {
				continue
			}

			// Get WebMessageInfo to access reactions
			webMsgInfo := hMsg.GetMessage()

			evt, err := w.client.ParseWebMessage(chatJID, webMsgInfo)
			if err != nil {
				fmt.Printf("WhatsApp: Failed to parse history message for %s: %v\n", convID, err)
				continue
			}
			if evt.Message.GetPollUpdateMessage() != nil {
				historyPollVotes = append(historyPollVotes, evt)
				continue
			}
			// Reactions received while Loom was offline are represented as standalone
			// messages in incremental history syncs. convertMessage intentionally skips
			// them, so capture them here and emit them after their target messages have
			// been persisted below.
			if reactionMsg := evt.Message.GetReactionMessage(); reactionMsg != nil {
				if key := reactionMsg.GetKey(); key != nil && key.GetID() != "" {
					reactedAt := evt.Info.Timestamp
					if timestampMS := reactionMsg.GetSenderTimestampMS(); timestampMS > 0 {
						reactedAt = time.UnixMilli(timestampMS)
					}
					senderID := w.canonicalReactionUserID(evt.Info.Sender.String())
					if evt.Info.IsFromMe && w.client.Store != nil && w.client.Store.ID != nil {
						senderID = w.canonicalReactionUserID(w.client.Store.ID.String())
					}
					historyReactions = append(historyReactions, core.ReactionEvent{
						InstanceID:     w.getInstanceId(),
						ConversationID: core.BuildConvID(w.getInstanceId(), convID),
						MessageID:      key.GetID(),
						UserID:         senderID,
						Emoji:          reactionMsg.GetText(),
						Added:          reactionMsg.GetText() != "",
						Historical:     true,
						Timestamp:      reactedAt.Unix(),
					})
				}
				continue
			}
			if w.tryHandleProtocolMessage(evt, false) {
				if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == waProto.ProtocolMessage_MESSAGE_EDIT {
					if key := protocolMsg.GetKey(); key != nil && key.GetID() != "" {
						targetID := key.GetID()
						newText := extractEditedMessageText(protocolMsg.GetEditedMessage())
						editedAt := evt.Info.Timestamp
						if editedAt.IsZero() {
							editedAt = time.Now()
						}
						for idx := range converted {
							if converted[idx].ProtocolMsgID == targetID {
								converted[idx].Body = newText
								converted[idx].IsEdited = true
								converted[idx].EditedTimestamp = &editedAt
								break
							}
						}
					}
				}
				continue
			}
			if msg := w.convertMessage(evt); msg != nil {
				// WhatsApp stores the latest decrypted poll result snapshot on the poll
				// creation WebMessageInfo. This is separate from standalone encrypted
				// PollUpdateMessage rows and is the only historical result source some
				// companion devices return during an on-demand HistorySync.
				if msg.Poll != nil {
					if pollUpdateCount := w.applyPollSnapshot(msg, webMsgInfo); pollUpdateCount > 0 {
						w.log("WhatsApp: Applied %d historical poll updates to %s (voters=%d)\n",
							pollUpdateCount, msg.ProtocolMsgID, msg.Poll.TotalVoters)
					}
				}
				if msg.Body == "" && msg.Attachments == "" && msg.Poll == nil && evt.Message != nil {
					w.log("WhatsApp: Unsupported empty history message %s in %s; protobuf fields=%s\n",
						msg.ProtocolMsgID, convID, whatsappMessageFieldNames(evt.Message))
				}
				// Extract reactions from WebMessageInfo
				reactions := webMsgInfo.GetReactions()
				if len(reactions) > 0 {
					w.log("WhatsApp: Found %d reactions in history for message %s\n", len(reactions), msg.ProtocolMsgID)
					var reactionEvents []core.ReactionEvent
					msg.Reactions, reactionEvents = w.historyReactionSnapshot(reactions, msg.ProtocolMsgID, msg.ProtocolConvID)
					// Some history payloads carry only the target message's reaction
					// snapshot, without a standalone reaction envelope.
					historyReactions = append(historyReactions, reactionEvents...)
				}

				// Extract message status from WebMessageInfo
				// Only process status for messages sent by current user
				if msg.IsFromMe {
					status := webMsgInfo.GetStatus()
					receipts := w.convertMessageStatus(status, msg.ProtocolMsgID, convID, msg.Timestamp)
					for _, r := range msg.Reactions {
						if r.UserID != msg.SenderID {
							hasRead := false
							for _, rcpt := range receipts {
								if rcpt.UserID == r.UserID && rcpt.ReceiptType == "read" {
									hasRead = true
									break
								}
							}
							if !hasRead {
								receiptTimestamp := r.CreatedAt
								if receiptTimestamp.IsZero() {
									receiptTimestamp = msg.Timestamp
								}
								receipts = append(receipts, models.MessageReceipt{
									UserID:      r.UserID,
									ReceiptType: "read",
									Timestamp:   receiptTimestamp,
								})
							}
						}
					}
					if len(receipts) > 0 {
						fmt.Printf("WhatsApp: Extracted %d receipts from history for message %s (status: %v)\n", len(receipts), msg.ProtocolMsgID, status)
						msg.Receipts = receipts
					}
				}

				converted = append(converted, *msg)
			}
		}

		if len(converted) > 0 {
			newMessageIDs := whatsappUnstoredMessageIDs(w.getInstanceId(), converted)
			// Infer receipts for group messages based on participant activity
			// This must be done BEFORE storing to ensure receipts are persisted
			if len(convID) > 5 && convID[len(convID)-5:] == "@g.us" {
				w.inferGroupReceipts(converted, convID)
			}

			total, persistErr := w.storeMessagesForConversation(convID, converted)
			if persistErr != nil {
				w.log("WhatsApp: Failed to persist history batch for %s: %v\n", convID, persistErr)
				persistedAll = false
				continue
			}
			fmt.Printf("WhatsApp: Cached %d messages from history for %s (total stored: %d)\n", len(converted), convID, total)
			if len(historyPollVotes) > 0 {
				for _, msg := range converted {
					if msg.Poll != nil && len(msg.PollEncKey) > 0 {
						senderJID, _ := types.ParseJID(msg.SenderID)
						w.registerPollSecret(chatJID, senderJID, msg.ProtocolMsgID, msg.PollEncKey)
					}
				}
				if db.DB != nil {
					var storedPolls []models.Message
					if err := db.DB.Where("protocol_conv_id = ? AND poll IS NOT NULL AND poll != ''", core.BuildConvID(w.getInstanceId(), convID)).Find(&storedPolls).Error; err == nil {
						for _, sp := range storedPolls {
							if len(sp.PollEncKey) > 0 {
								senderJID, _ := types.ParseJID(sp.SenderID)
								w.registerPollSecret(chatJID, senderJID, sp.ProtocolMsgID, sp.PollEncKey)
							}
						}
					}
				}
			}
			for _, vote := range historyPollVotes {
				w.handlePollVote(vote, false)
			}
			if len(historyPollVotes) > 0 && db.DB != nil {
				for index := range converted {
					var refreshed models.Message
					if err := db.DB.Where("protocol_msg_id = ? AND protocol_conv_id = ?", converted[index].ProtocolMsgID, converted[index].ProtocolConvID).First(&refreshed).Error; err == nil {
						converted[index].Poll = refreshed.Poll
					}
				}
			}

			// HistorySync messages must not masquerade as real-time MessageEvents:
			// registerIncomingMessage treats those as unread. WhatsApp provides an
			// authoritative unread count per conversation, so split the batch at
			// that cursor. The read prefix is historical; only the unread suffix is
			// registered as recovered activity.
			isOnDemand := history.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND
			w.mu.RLock()
			hasPreviousSync := w.hadSyncAtStartup
			w.mu.RUnlock()
			readMessages, unreadMessages := splitHistoryMessagesByUnreadCount(converted, conv.GetUnreadCount(), isOnDemand, hasPreviousSync)
			// Own activity is a stronger read boundary than WhatsApp's occasionally
			// stale counter. Invisible legacy control rows must also never create a
			// badge that the user has no message to open and acknowledge.
			forcedReadMessages := w.historyMessagesReadThroughOwnActivity(converted)
			forcedReadIDs := make(map[string]struct{}, len(forcedReadMessages))
			for _, message := range forcedReadMessages {
				forcedReadIDs[message.ProtocolMsgID] = struct{}{}
			}
			for _, message := range converted {
				if isLegacyEmptyMessage(message) {
					if _, exists := forcedReadIDs[message.ProtocolMsgID]; !exists {
						forcedReadMessages = append(forcedReadMessages, message)
						forcedReadIDs[message.ProtocolMsgID] = struct{}{}
					}
				}
			}
			if hasPreviousSync {
				readMessages, unreadMessages = reclassifyNewIncomingWhatsAppMessages(
					readMessages, unreadMessages, newMessageIDs, forcedReadIDs, isOnDemand,
				)
			} else {
				readMessages, unreadMessages = reclassifyNewIncomingWhatsAppMessages(
					readMessages, unreadMessages, nil, forcedReadIDs, false,
				)
			}
			if len(forcedReadMessages) > 0 {
				select {
				case w.eventChan <- core.MessageBatchEvent{
					InstanceID:     w.getInstanceId(),
					ConversationID: core.BuildConvID(w.getInstanceId(), convID),
					Messages:       forcedReadMessages,
					IsHistorical:   true,
					ForceRead:      true,
				}:
				case <-w.ctx.Done():
					return false
				}
			}
			// A targeted legacy backfill repairs rows that were already part of the
			// user's history. It must never manufacture unread activity, including
			// when the repaired response contains IDs Loom had previously skipped.
			w.historyBackfillMu.Lock()
			isLegacyBackfill := w.historyBackfills[core.BuildConvID(w.getInstanceId(), convID)]
			w.historyBackfillMu.Unlock()
			if isLegacyBackfill {
				readMessages = converted
				unreadMessages = nil
			}
			if len(readMessages) > 0 {
				select {
				case w.eventChan <- core.MessageBatchEvent{InstanceID: w.getInstanceId(), ConversationID: core.BuildConvID(w.getInstanceId(), convID), Messages: readMessages, IsHistorical: true}:
				case <-w.ctx.Done():
					return false
				case <-time.After(1 * time.Second):
					w.log("WhatsApp: WARNING - Failed to emit read MessageBatchEvent (channel full)\n")
				}
			}
			if len(unreadMessages) > 0 {
				select {
				case w.eventChan <- core.MessageBatchEvent{InstanceID: w.getInstanceId(), ConversationID: core.BuildConvID(w.getInstanceId(), convID), Messages: unreadMessages, ForceUnread: true}:
				case <-w.ctx.Done():
					return false
				case <-time.After(1 * time.Second):
					w.log("WhatsApp: WARNING - Failed to emit unread MessageBatchEvent (channel full)\n")
				}
			}
		}
		if len(converted) == 0 {
			for _, vote := range historyPollVotes {
				w.handlePollVote(vote, false)
			}
		}

		// Process standalone reactions only after storing this history batch. This
		// lets the app resolve reactions whose target message is part of the same
		// sync, while also supporting targets already present in the database.
		if err := w.storeHistoryReactionBatch(core.BuildConvID(w.getInstanceId(), convID), historyReactions); err != nil {
			w.log("WhatsApp: Failed to persist history reactions for %s: %v\n", convID, err)
			persistedAll = false
		}
	}
	return persistedAll
}

func whatsappMessageFieldNames(message *waE2E.Message) string {
	if message == nil {
		return "<nil>"
	}
	names := make([]string, 0)
	message.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		names = append(names, field.JSONName())
		return true
	})
	if len(names) == 0 {
		return "<none>"
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func whatsappUnstoredMessageIDs(instanceID string, messages []models.Message) map[string]struct{} {
	result := make(map[string]struct{})
	if len(messages) == 0 || db.DB == nil {
		return result
	}
	ids := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.ProtocolMsgID != "" {
			ids = append(ids, message.ProtocolMsgID)
		}
	}
	if len(ids) == 0 {
		return result
	}
	var storedIDs []string
	if err := db.ForProvider(db.DB, instanceID).Messages().Where("protocol_msg_id IN ?", ids).Pluck("protocol_msg_id", &storedIDs).Error; err != nil {
		return result
	}
	stored := make(map[string]struct{}, len(storedIDs))
	for _, id := range storedIDs {
		stored[id] = struct{}{}
	}
	for _, id := range ids {
		if _, exists := stored[id]; !exists {
			result[id] = struct{}{}
		}
	}
	return result
}

func reclassifyNewIncomingWhatsAppMessages(
	readMessages, unreadMessages []models.Message,
	newMessageIDs, forcedReadIDs map[string]struct{},
	isOnDemand bool,
) ([]models.Message, []models.Message) {
	keptRead := make([]models.Message, 0, len(readMessages))
	for _, message := range readMessages {
		_, isNew := newMessageIDs[message.ProtocolMsgID]
		_, isForcedRead := forcedReadIDs[message.ProtocolMsgID]
		if isNew && !message.IsFromMe && !isForcedRead {
			unreadMessages = append(unreadMessages, message)
			continue
		}
		keptRead = append(keptRead, message)
	}
	keptUnread := make([]models.Message, 0, len(unreadMessages))
	for _, message := range unreadMessages {
		if _, isForcedRead := forcedReadIDs[message.ProtocolMsgID]; isForcedRead {
			keptRead = append(keptRead, message)
			continue
		}
		keptUnread = append(keptUnread, message)
	}
	unreadMessages = keptUnread
	if isOnDemand {
		// ON_DEMAND history has no trustworthy unread cursor. It is requested by
		// Loom's global audit and commonly returns messages that were imported and
		// read long ago. Preserve those existing messages as read; only genuinely
		// new incoming messages may become unread.
		keptUnread := make([]models.Message, 0, len(unreadMessages))
		for _, message := range unreadMessages {
			_, isNew := newMessageIDs[message.ProtocolMsgID]
			_, isForcedRead := forcedReadIDs[message.ProtocolMsgID]
			if isNew && !message.IsFromMe && !isForcedRead {
				keptUnread = append(keptUnread, message)
				continue
			}
			keptRead = append(keptRead, message)
		}
		unreadMessages = keptUnread
	}
	sort.SliceStable(unreadMessages, func(i, j int) bool {
		return unreadMessages[i].Timestamp.Before(unreadMessages[j].Timestamp)
	})
	return keptRead, unreadMessages
}

func historyMessagesReadThroughOwnMessage(messages []models.Message) []models.Message {
	lastOwnMessage := -1
	for index := range messages {
		if messages[index].IsFromMe {
			lastOwnMessage = index
		}
	}
	if lastOwnMessage < 0 {
		return nil
	}
	return messages[:lastOwnMessage+1]
}

// historyMessagesReadThroughOwnActivity returns the timeline prefix that the
// current user necessarily saw on one of their linked clients. Sending a
// message or reacting to one both establish a local read boundary.
func (w *WhatsAppProvider) historyMessagesReadThroughOwnActivity(messages []models.Message) []models.Message {
	selfID := ""
	w.mu.RLock()
	if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
		selfID = w.canonicalReactionUserID(w.client.Store.ID.String())
	}
	w.mu.RUnlock()
	return historyMessagesReadThroughOwnActivity(messages, selfID)
}

func historyMessagesReadThroughOwnActivity(messages []models.Message, selfID string) []models.Message {
	var latestOwnActivity time.Time
	for index := range messages {
		if messages[index].IsFromMe {
			if messages[index].Timestamp.After(latestOwnActivity) {
				latestOwnActivity = messages[index].Timestamp
			}
		}
		if selfID == "" {
			continue
		}
		for _, reaction := range messages[index].Reactions {
			if reaction.UserID == selfID {
				reactedAt := reaction.CreatedAt
				if reactedAt.IsZero() {
					reactedAt = messages[index].Timestamp
				}
				if reactedAt.After(latestOwnActivity) {
					latestOwnActivity = reactedAt
				}
			}
		}
	}
	if latestOwnActivity.IsZero() {
		return nil
	}
	readThrough := make([]models.Message, 0, len(messages))
	for index := range messages {
		if messages[index].Timestamp.After(latestOwnActivity) {
			break
		}
		readThrough = append(readThrough, messages[index])
	}
	return readThrough
}

func splitHistoryMessagesByUnreadCount(messages []models.Message, unreadCount uint32, isOnDemand, hasPreviousSync bool) ([]models.Message, []models.Message) {
	// ON_DEMAND payloads don't carry a reliable unread count. They are emitted
	// after Loom has already imported the conversation during normal operation,
	// so unknown IDs then represent recovered activity. During a fresh account
	// import they are history: use the best server snapshot available instead of
	// manufacturing unread activity for every imported conversation.
	if isOnDemand && hasPreviousSync {
		return nil, messages
	}
	if len(messages) == 0 || unreadCount == 0 {
		return messages, nil
	}
	count := int(unreadCount)
	if count > len(messages) {
		count = len(messages)
	}
	split := len(messages) - count
	return messages[:split], messages[split:]
}

func (w *WhatsAppProvider) GetConversationHistory(conversationID string, limit int, beforeTimestamp *time.Time, sinceTimestamp *time.Time) ([]models.Message, error) {
	if conversationID == "" {
		return []models.Message{}, fmt.Errorf("conversation ID is required")
	}

	// Split namespaced ID into its two parts: raw JID for WhatsApp API calls,
	// namespaced key for DB queries and in-memory cache.
	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	fmt.Printf("WhatsApp: [HISTORY] GetConversationHistory called for conversation %s\n", nsConvID)

	// Parse conversation ID to determine if it's a group
	chatJID, err := types.ParseJID(rawConvID)
	if err != nil {
		return []models.Message{}, fmt.Errorf("invalid conversation ID: %w", err)
	}
	isGroup := chatJID.Server == types.GroupServer

	// Default limit to 100 if not specified (like Slack)
	if limit <= 0 {
		limit = 100
	}

	// If not in cache or beforeTimestamp is specified, load from database
	if beforeTimestamp != nil || db.DB != nil {
		var dbMessages []models.Message
		query := db.DB.Where("protocol_conv_id = ?", nsConvID)

		// If beforeTimestamp is specified, only get messages before that timestamp
		if beforeTimestamp != nil {
			query = query.Where("timestamp < ?", *beforeTimestamp)
		}

		// Order by timestamp descending to get newest first, then reverse
		// Preload receipts and reactions to include delivery and read receipts, and reactions
		query = query.Preload("Receipts").Preload("Reactions").Order("timestamp DESC").Limit(limit)

		fmt.Printf("WhatsApp: [HISTORY] Querying messages for conversation %s (limit=%d, beforeTimestamp=%v)\n", nsConvID, limit, beforeTimestamp != nil)

		// First, check if there are any call messages in the database for this conversation
		var callMsgCount int64
		if err := db.DB.Model(&models.Message{}).Where("protocol_conv_id = ? AND call_type != ''", nsConvID).Count(&callMsgCount).Error; err == nil {
			fmt.Printf("WhatsApp: [HISTORY] Found %d call messages in database for conversation %s\n", callMsgCount, nsConvID)
		}

		// Also check if there are call messages with LID or other variations
		// Try to resolve the conversation ID to see if there might be LID versions
		resolvedRawConvID, err := w.resolveContactID(rawConvID)
		if err == nil && resolvedRawConvID != rawConvID {
			resolvedNsConvID := core.BuildConvID(w.getInstanceId(), resolvedRawConvID)
			var lidCallMsgCount int64
			if err := db.DB.Model(&models.Message{}).Where("protocol_conv_id = ? AND call_type != ''", resolvedNsConvID).Count(&lidCallMsgCount).Error; err == nil {
				fmt.Printf("WhatsApp: [HISTORY] Found %d call messages in database for resolved conversation ID %s\n", lidCallMsgCount, resolvedNsConvID)
			}
		}

		// Also search for any call messages that might have this phone number in sender_id
		var senderCallMsgCount int64
		if err := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("sender_id = ? AND call_type != ''", rawConvID).Count(&senderCallMsgCount).Error; err == nil {
			if senderCallMsgCount > 0 {
				fmt.Printf("WhatsApp: [HISTORY] Found %d call messages with sender_id = %s\n", senderCallMsgCount, rawConvID)
			}
		}

		if err := query.Find(&dbMessages).Error; err != nil {
			fmt.Printf("WhatsApp: [HISTORY] ERROR querying messages: %v\n", err)
			return []models.Message{}, err
		}
		fmt.Printf("WhatsApp: [HISTORY] Query returned %d messages for conversation %s\n", len(dbMessages), nsConvID)

		// If no messages in DB and this is the initial load (beforeTimestamp is nil), try to resolve conversation ID
		// Messages might be stored with a different conversation ID (LID vs phone number)
		if len(dbMessages) == 0 && beforeTimestamp == nil {
			fmt.Printf("WhatsApp: [HISTORY] No messages found with conversation ID %s, trying to resolve...\n", nsConvID)
			// Try to resolve the conversation ID (LID -> phone number or vice versa)
			resolvedRaw, err := w.resolveContactID(rawConvID)
			if err == nil && resolvedRaw != rawConvID {
				resolvedNs := core.BuildConvID(w.getInstanceId(), resolvedRaw)
				fmt.Printf("WhatsApp: [HISTORY] Resolved conversation ID %s to %s, querying again...\n", nsConvID, resolvedNs)
				// Query again with resolved ID
				var resolvedMessages []models.Message
				resolvedQuery := db.DB.Where("protocol_conv_id = ?", resolvedNs).
					Preload("Receipts").Preload("Reactions").
					Order("timestamp DESC").Limit(limit)
				if err := resolvedQuery.Find(&resolvedMessages).Error; err == nil && len(resolvedMessages) > 0 {
					fmt.Printf("WhatsApp: [HISTORY] Found %d messages with resolved conversation ID %s\n", len(resolvedMessages), resolvedNs)
					// Update protocol_conv_id to match the requested conversation ID
					for i := range resolvedMessages {
						resolvedMessages[i].ProtocolConvID = nsConvID
					}
					// Reverse to get oldest first
					for i, j := 0, len(resolvedMessages)-1; i < j; i, j = i+1, j-1 {
						resolvedMessages[i], resolvedMessages[j] = resolvedMessages[j], resolvedMessages[i]
					}
					// Enrich messages
					w.enrichMessagesWithSenderInfo(resolvedMessages, chatJID, isGroup)
					// Update cache
					w.mu.Lock()
					w.setCachedConversationMessagesLocked(nsConvID, resolvedMessages)
					w.mu.Unlock()
					return resolvedMessages, nil
				}
			}
			fmt.Printf("WhatsApp: [HISTORY] No messages found in DB for conversation %s (resolved or not)\n", nsConvID)
		}

		if len(dbMessages) > 0 {
			// Count call messages
			callMsgCountInResult := 0
			for _, msg := range dbMessages {
				if msg.CallType != "" {
					callMsgCountInResult++
					fmt.Printf("WhatsApp: [HISTORY] Call message found: ProtocolMsgID=%s, CallType=%s, Timestamp=%s\n",
						msg.ProtocolMsgID, msg.CallType, msg.Timestamp.Format("2006-01-02 15:04:05"))
				}
			}
			fmt.Printf("WhatsApp: [HISTORY] Found %d total messages (%d call messages) for conversation %s\n", len(dbMessages), callMsgCountInResult, nsConvID)

			// If we found call messages in DB but not in result, there might be a filtering issue
			if callMsgCount > 0 && callMsgCountInResult == 0 {
				fmt.Printf("WhatsApp: [HISTORY] WARNING - Found %d call messages in DB but 0 in query result. Checking why...\n", callMsgCount)
				var allCallMsgs []models.Message
				if err := db.DB.Where("protocol_conv_id = ? AND call_type != ''", nsConvID).
					Order("timestamp DESC").Limit(10).Find(&allCallMsgs).Error; err == nil {
					for _, msg := range allCallMsgs {
						fmt.Printf("WhatsApp: [HISTORY] Call message in DB: ProtocolMsgID=%s, CallType=%s, Timestamp=%s, ProtocolConvID=%s\n",
							msg.ProtocolMsgID, msg.CallType, msg.Timestamp.Format("2006-01-02 15:04:05"), msg.ProtocolConvID)
					}
				}
			}
			// Reverse to get oldest first
			for i, j := 0, len(dbMessages)-1; i < j; i, j = i+1, j-1 {
				dbMessages[i], dbMessages[j] = dbMessages[j], dbMessages[i]
			}

			// Enrich messages with sender names and avatars
			w.enrichMessagesWithSenderInfo(dbMessages, chatJID, isGroup)
			if beforeTimestamp == nil {
				w.maybeRequestLegacyMessageBackfill(nsConvID, chatJID, dbMessages)
			}

			// If beforeTimestamp is nil (initial load), update cache
			if beforeTimestamp == nil {
				w.mu.Lock()
				// Merge with existing cache, avoiding duplicates
				existing := w.conversationMessages[nsConvID]
				existingMap := make(map[string]bool)
				for _, msg := range existing {
					existingMap[msg.ProtocolMsgID] = true
				}
				for _, msg := range dbMessages {
					if !existingMap[msg.ProtocolMsgID] {
						existing = append(existing, msg)
					}
				}
				// Sort by timestamp
				sort.SliceStable(existing, func(i, j int) bool {
					return existing[i].Timestamp.Before(existing[j].Timestamp)
				})
				w.setCachedConversationMessagesLocked(nsConvID, existing)
				w.mu.Unlock()
			}

			return dbMessages, nil
		}
	}

	// Fallback to cache if available
	w.mu.RLock()
	messages, ok := w.conversationMessages[nsConvID]
	w.mu.RUnlock()

	if ok && len(messages) > 0 {
		// Filter by beforeTimestamp if specified
		var filtered []models.Message
		if beforeTimestamp != nil {
			for _, msg := range messages {
				if msg.Timestamp.Before(*beforeTimestamp) {
					filtered = append(filtered, msg)
				}
			}
		} else {
			filtered = messages
		}

		// Take last 'limit' messages
		start := 0
		if limit > 0 && len(filtered) > limit {
			start = len(filtered) - limit
		}

		result := make([]models.Message, len(filtered)-start)
		copy(result, filtered[start:])

		// Ensure messages are enriched
		w.enrichMessagesWithSenderInfo(result, chatJID, isGroup)
		return result, nil
	}

	return []models.Message{}, nil
}

// maybeRequestLegacyMessageBackfill detects messages persisted before Loom had
// a canonical representation for their payload. A targeted on-demand history
// request lets the current converter enrich those existing rows. The detector
// is deliberately provider-format agnostic: it only recognizes locally empty
// messages, and each conversation is requested at most once per process.
func (w *WhatsAppProvider) maybeRequestLegacyMessageBackfill(convID string, chatJID types.JID, messages []models.Message) {
	if len(messages) == 0 || w.client == nil || !w.client.IsConnected() || !w.client.IsLoggedIn() {
		return
	}
	emptyCount, needsBackfill := legacyMessageBackfillState(messages)
	if !needsBackfill {
		return
	}
	w.historyBackfillMu.Lock()
	if w.historyBackfills[convID] {
		w.historyBackfillMu.Unlock()
		return
	}
	w.historyBackfills[convID] = true
	w.historyBackfillMu.Unlock()

	anchor, hasAnchor := legacyHistoryAnchor(messages)
	if !hasAnchor {
		w.historyBackfillMu.Lock()
		delete(w.historyBackfills, convID)
		w.historyBackfillMu.Unlock()
		w.log("WhatsApp: Cannot request targeted legacy-message history for %s: no usable anchor\n", convID)
		return
	}
	anchorSenderJID, _ := types.ParseJID(anchor.SenderID)
	if anchorSenderJID.Server == types.DefaultUserServer && w.client.Store != nil && w.client.Store.LIDs != nil {
		if lid, mapErr := w.client.Store.LIDs.GetLIDForPN(w.ctx, anchorSenderJID); mapErr == nil && !lid.IsEmpty() {
			anchorSenderJID = lid
		}
	}
	request := w.client.BuildHistorySyncRequest(&types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chatJID,
			Sender:   anchorSenderJID,
			IsFromMe: anchor.IsFromMe,
			IsGroup:  chatJID.Server == types.GroupServer,
		},
		ID:        types.MessageID(anchor.ProtocolMsgID),
		Timestamp: anchor.Timestamp,
	}, 50)
	missingMessages := legacyMessageBackfillBurst(messages, 10)
	for _, existing := range messages {
		if existing.Poll != nil {
			// First request the creation snapshot, then every empty row after it.
			// Older Loom versions persisted encrypted PollUpdateMessage payloads as
			// empty messages, and some primary devices don't attach those updates to
			// the creation snapshot returned by an unavailable-message request.
			missingMessages = []models.Message{existing}
			for _, candidate := range messages {
				if candidate.Timestamp.After(existing.Timestamp) && isLegacyEmptyMessage(candidate) {
					missingMessages = append(missingMessages, candidate)
				}
			}
			if len(missingMessages) <= 1 {
				missingMessages = nil
				continue
			}
			break
		}
	}
	go func() {
		w.log("WhatsApp: Requesting targeted legacy-message history for %s (%d empty rows, anchor=%s)\n", convID, emptyCount, anchor.ProtocolMsgID)
		if _, err := w.client.SendPeerMessage(w.ctx, request); err != nil {
			w.log("WhatsApp: Targeted legacy-message history request failed for %s: %v\n", convID, err)
			w.historyBackfillMu.Lock()
			delete(w.historyBackfills, convID)
			w.historyBackfillMu.Unlock()
			return
		}

		// Some primary devices accept an on-demand history request but return no
		// HistorySync for the conversation. Ask for the known unavailable rows as
		// individual placeholders too. This is the whatsmeow recovery path for a
		// message whose key is known but whose payload was not retained by Loom.
		for _, missing := range missingMessages {
			time.Sleep(1200 * time.Millisecond)
			senderJID, parseErr := types.ParseJID(missing.SenderID)
			if parseErr != nil {
				continue
			}
			// Group messages are increasingly addressed by LID on the wire. Loom's
			// canonical sender is a PN, so restore its LID before constructing the
			// unavailable-message key or the primary phone silently ignores it.
			requestSenderJID := senderJID
			if senderJID.Server == types.DefaultUserServer && w.client.Store != nil && w.client.Store.LIDs != nil {
				if lid, mapErr := w.client.Store.LIDs.GetLIDForPN(w.ctx, senderJID); mapErr == nil && !lid.IsEmpty() {
					requestSenderJID = lid
				}
			}
			w.log("WhatsApp: Requesting unavailable legacy message %s in %s (sender=%s)\n", missing.ProtocolMsgID, convID, requestSenderJID.String())
			w.trackLegacyMessageRequest(missing.ProtocolMsgID, convID)
			unavailableRequest := w.client.BuildUnavailableMessageRequest(chatJID, requestSenderJID, missing.ProtocolMsgID)
			if _, sendErr := w.client.SendPeerMessage(w.ctx, unavailableRequest); sendErr != nil {
				w.log("WhatsApp: Unavailable legacy message request failed for %s in %s: %v\n", missing.ProtocolMsgID, convID, sendErr)
				w.clearLegacyMessageRequest(missing.ProtocolMsgID)
			}
		}
	}()
}

func (w *WhatsAppProvider) trackLegacyMessageRequest(messageID, convID string) {
	w.legacyRequestMu.Lock()
	w.legacyRequests[messageID] = convID
	w.legacyRequestMu.Unlock()
	time.AfterFunc(20*time.Second, func() {
		w.legacyRequestMu.Lock()
		trackedConvID, pending := w.legacyRequests[messageID]
		if pending {
			delete(w.legacyRequests, messageID)
		}
		w.legacyRequestMu.Unlock()
		if pending {
			w.log("WhatsApp: No response received for unavailable legacy message %s in %s after 20s\n", messageID, trackedConvID)
		}
	})
}

func (w *WhatsAppProvider) clearLegacyMessageRequest(messageID string) {
	w.legacyRequestMu.Lock()
	delete(w.legacyRequests, messageID)
	w.legacyRequestMu.Unlock()
}

// requestMissingQuotedMessage repairs a broken quote using the exact message key
// embedded by WhatsApp in the reply. This is cheaper and more reliable than
// widening every conversation history request in the hope of crossing the gap.
func (w *WhatsAppProvider) requestMissingQuotedMessage(convID, messageID, senderID string) bool {
	if db.DB == nil || w.client == nil || !w.client.IsConnected() || !w.client.IsLoggedIn() || messageID == "" || senderID == "" {
		return false
	}
	var count int64
	if err := db.DB.Model(&models.Message{}).
		Where("protocol_msg_id = ? AND protocol_conv_id = ?", messageID, convID).
		Count(&count).Error; err != nil || count > 0 {
		return false
	}

	w.legacyRequestMu.Lock()
	if _, pending := w.legacyRequests[messageID]; pending {
		w.legacyRequestMu.Unlock()
		return false
	}
	w.legacyRequests[messageID] = convID
	w.legacyRequestMu.Unlock()
	time.AfterFunc(20*time.Second, func() { w.clearLegacyMessageRequest(messageID) })

	chatJID, err := types.ParseJID(core.StripConvID(convID))
	if err != nil {
		w.clearLegacyMessageRequest(messageID)
		return false
	}
	senderJID, err := types.ParseJID(senderID)
	if err != nil {
		w.clearLegacyMessageRequest(messageID)
		return false
	}
	requestSenderJID := senderJID
	if senderJID.Server == types.DefaultUserServer && w.client.Store != nil && w.client.Store.LIDs != nil {
		if lid, mapErr := w.client.Store.LIDs.GetLIDForPN(w.ctx, senderJID); mapErr == nil && !lid.IsEmpty() {
			requestSenderJID = lid
		}
	}
	w.log("WhatsApp: Requesting missing quoted message %s in %s (sender=%s)\n", messageID, convID, requestSenderJID.String())
	request := w.client.BuildUnavailableMessageRequest(chatJID, requestSenderJID, messageID)
	if _, err := w.client.SendPeerMessage(w.ctx, request); err != nil {
		w.log("WhatsApp: Missing quoted message request failed for %s in %s: %v\n", messageID, convID, err)
		w.clearLegacyMessageRequest(messageID)
		return false
	}
	return true
}

func (w *WhatsAppProvider) logLegacyMessageResponse(evt *events.Message) {
	if evt == nil {
		return
	}
	w.legacyRequestMu.Lock()
	convID, requested := w.legacyRequests[evt.Info.ID]
	if requested {
		delete(w.legacyRequests, evt.Info.ID)
	}
	w.legacyRequestMu.Unlock()
	if !requested {
		return
	}
	fields := whatsappMessageFieldNames(evt.Message)
	pollUpdateCount := 0
	if evt.SourceWebMsg != nil {
		pollUpdateCount = len(evt.SourceWebMsg.GetPollUpdates())
	}
	w.log("WhatsApp: Received unavailable legacy message response %s in %s (chat=%s sender=%s fields=%s poll_updates=%d)\n",
		evt.Info.ID, convID, evt.Info.Chat.String(), evt.Info.Sender.String(), fields, pollUpdateCount)
	poll := canonicalWhatsAppPoll(evt.Message)
	w.log("WhatsApp: Legacy message response %s canonical poll=%t\n", evt.Info.ID, poll != nil)
}

// requestRecentLegacyMessageBackfills makes legacy recovery independent from
// whether the frontend happens to ask the provider for a conversation's first
// page. It deliberately uses only canonical persisted fields to identify
// candidates; provider wire-format recognition remains in the converter.
func (w *WhatsAppProvider) requestRecentLegacyMessageBackfills() {
	if db.DB == nil || w.client == nil || !w.client.IsConnected() || !w.client.IsLoggedIn() {
		return
	}

	type legacyConversation struct {
		ProtocolConvID string
		EmptyCount     int
	}
	var candidates []legacyConversation
	instancePrefix := w.getInstanceId() + "::%"
	err := db.ForProvider(db.DB, w.getInstanceId()).Messages().
		Select("protocol_conv_id, COUNT(*) AS empty_count").
		Where("protocol_conv_id LIKE ? AND body = '' AND attachments = '' AND call_type = '' AND poll IS NULL AND is_deleted = ?", instancePrefix, false).
		Group("protocol_conv_id").
		Having("COUNT(*) >= ?", 3).
		Order("empty_count DESC").
		Scan(&candidates).Error
	if err != nil {
		w.log("WhatsApp: Failed to find recent legacy-message backfill candidates: %v\n", err)
		return
	}

	requested := 0
	for _, candidate := range candidates {
		if requested >= 25 {
			break
		}
		rawConvID := core.StripConvID(candidate.ProtocolConvID)
		chatJID, parseErr := types.ParseJID(rawConvID)
		if parseErr != nil {
			continue
		}
		var messages []models.Message
		if queryErr := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("protocol_conv_id = ?", candidate.ProtocolConvID).
			Order("timestamp DESC").Limit(100).Find(&messages).Error; queryErr != nil {
			continue
		}
		for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
			messages[left], messages[right] = messages[right], messages[left]
		}
		hasPollWithEmptyFollowers := false
		for i, m := range messages {
			if m.Poll != nil {
				emptyAfterPoll := 0
				for _, cand := range messages[i+1:] {
					if isLegacyEmptyMessage(cand) {
						emptyAfterPoll++
					}
				}
				if emptyAfterPoll >= 2 {
					hasPollWithEmptyFollowers = true
					break
				}
			}
		}
		burst := legacyMessageBackfillBurst(messages, 10)
		if !hasPollWithEmptyFollowers && len(burst) < 3 {
			continue
		}
		w.maybeRequestLegacyMessageBackfill(candidate.ProtocolConvID, chatJID, messages)
		requested++
		// The primary phone commonly drops concurrent on-demand history
		// requests. Keep the recovery queue serialized and leave enough time for
		// the HistorySync response before asking for another conversation.
		time.Sleep(8 * time.Second)
	}
}

func legacyMessageBackfillState(messages []models.Message) (int, bool) {
	emptyCount := 0
	hasPollWithEmptyFollowers := false
	for i, message := range messages {
		if isLegacyEmptyMessage(message) {
			emptyCount++
		}
		if message.Poll != nil {
			emptyAfterPoll := 0
			for _, candidate := range messages[i+1:] {
				if isLegacyEmptyMessage(candidate) {
					emptyAfterPoll++
				}
			}
			if emptyAfterPoll >= 2 {
				hasPollWithEmptyFollowers = true
			}
		}
	}
	return emptyCount, hasPollWithEmptyFollowers || len(legacyMessageBackfillBurst(messages, 3)) >= 3
}

func legacyMessageBackfillBurst(messages []models.Message, limit int) []models.Message {
	emptyMessages := make([]models.Message, 0)
	for _, message := range messages {
		if isLegacyEmptyMessage(message) {
			emptyMessages = append(emptyMessages, message)
		}
	}
	if len(emptyMessages) < 3 {
		return nil
	}
	sort.Slice(emptyMessages, func(i, j int) bool { return emptyMessages[i].Timestamp.Before(emptyMessages[j].Timestamp) })
	windowStart := 0
	for windowEnd := range emptyMessages {
		for emptyMessages[windowEnd].Timestamp.Sub(emptyMessages[windowStart].Timestamp) > 5*time.Minute {
			windowStart++
		}
		if windowEnd-windowStart+1 >= 3 {
			burstEnd := windowEnd + 1
			for burstEnd < len(emptyMessages) && emptyMessages[burstEnd].Timestamp.Sub(emptyMessages[burstEnd-1].Timestamp) <= 5*time.Minute {
				burstEnd++
			}
			if limit > 0 && burstEnd-windowStart > limit {
				burstEnd = windowStart + limit
			}
			return emptyMessages[windowStart:burstEnd]
		}
	}
	return nil
}

func isLegacyEmptyMessage(message models.Message) bool {
	return message.Body == "" && message.Attachments == "" && message.CallType == "" && message.Poll == nil && !message.IsDeleted
}

// legacyHistoryAnchor skips empty legacy rows. Those rows commonly represent
// encrypted poll votes that older Loom versions persisted without their wire
// payload, and WhatsApp doesn't answer an on-demand HistorySync when one is
// used as the last-known-message anchor.
func legacyHistoryAnchor(messages []models.Message) (models.Message, bool) {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message.ProtocolMsgID != "" && (message.Body != "" || message.Attachments != "" || message.CallType != "" || message.Poll != nil) {
			return message, true
		}
	}
	return models.Message{}, false
}

// updateLinkedAccountName updates the Username field of a LinkedAccount in the database
// This ensures that names discovered from messages appear in the sidebar
func (w *WhatsAppProvider) updateLinkedAccountName(userID, name string) {
	if db.DB == nil || userID == "" || name == "" || name == userID {
		return
	}

	// Get instance ID for this provider
	w.mu.RLock()
	instanceID := ""
	if w.config != nil {
		if id, ok := w.config["_instance_id"].(string); ok {
			instanceID = id
		}
	}
	w.mu.RUnlock()

	if instanceID == "" {
		return
	}

	// Update LinkedAccount in database
	var account models.LinkedAccount
	err := db.ForProvider(db.DB, instanceID).LinkedAccounts().Where("user_id = ?", userID).First(&account).Error
	if err == nil {
		// Account exists, update if name is better (not empty, not just the ID)
		oldName := account.Username
		if account.Username == "" || account.Username == userID || (account.Username != name && name != userID) {
			account.Username = name
			account.UpdatedAt = time.Now()
			// Only update the discovered name. Legacy unlinked accounts may have
			// meta_contact_id=0; a full Save would rewrite that invalid foreign key
			// and could also overwrite concurrent presence/contact changes.
			if err := db.ForProvider(db.DB, instanceID).LinkedAccounts().
				Where("id = ?", account.ID).
				Updates(map[string]interface{}{"username": name, "updated_at": account.UpdatedAt}).Error; err == nil {
				fmt.Printf("WhatsApp: Updated LinkedAccount name for %s: '%s' -> '%s'\n", userID, oldName, name)
			} else {
				fmt.Printf("WhatsApp: Failed to update LinkedAccount name for %s: %v\n", userID, err)
			}
		}
	} else if errors.Is(err, gorm.ErrRecordNotFound) {
		// Account doesn't exist yet, but we have a name - create it
		// This can happen if a message arrives before the contact is in GetContacts
		if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
			// A competing message may have created this account since the read.
			var existing models.LinkedAccount
			lookup := db.ForProvider(tx, instanceID).LinkedAccounts().Where("user_id = ?", userID).First(&existing).Error
			if lookup == nil {
				return tx.Model(&existing).Updates(map[string]interface{}{"username": name, "updated_at": time.Now()}).Error
			}
			if !errors.Is(lookup, gorm.ErrRecordNotFound) {
				return lookup
			}
			meta := models.MetaContact{DisplayName: name}
			if err := tx.Create(&meta).Error; err != nil {
				return err
			}
			newAccount := models.LinkedAccount{
				MetaContactID: meta.ID, Protocol: "whatsapp", ProviderInstanceID: instanceID,
				UserID: userID, Username: name, Status: "offline",
			}
			return tx.Create(&newAccount).Error
		}); err == nil {
			fmt.Printf("WhatsApp: Created LinkedAccount for %s with name '%s'\n", userID, name)
		} else {
			fmt.Printf("WhatsApp: Failed to create LinkedAccount for %s: %v\n", userID, err)
		}
	}

	// Also update cache
	w.mu.Lock()
	instanceID = ""
	if w.config != nil {
		if id, ok := w.config["_instance_id"].(string); ok {
			instanceID = id
		}
	}

	if cached, exists := w.conversations[userID]; exists {
		if cached.Username == "" || cached.Username == userID {
			cached.Username = name
			cached.UpdatedAt = time.Now()
			w.conversations[userID] = cached
		}
	} else {
		// Create entry in cache
		w.conversations[userID] = models.LinkedAccount{
			Protocol:           "whatsapp",
			ProviderInstanceID: instanceID,
			UserID:             userID,
			Username:           name,
			IsGroup:            false,
			Status:             "offline",
			CreatedAt:          time.Now(),
			UpdatedAt:          time.Now(),
		}
	}
	w.mu.Unlock()
}

func (w *WhatsAppProvider) enrichMessagesWithSenderInfo(messages []models.Message, chatJID types.JID, isGroup bool) {
	if len(messages) == 0 {
		return
	}

	// Convert LID sender IDs to phone numbers for consistency with GetGroupParticipants
	if isGroup {
		for i := range messages {
			msg := &messages[i]
			// Resolve sender ID to canonical phone number
			originalID := msg.SenderID
			resolvedID, err := w.resolveContactIDForGroup(msg.SenderID, chatJID)
			if err == nil && resolvedID != msg.SenderID {
				msg.SenderID = resolvedID
				fmt.Printf("WhatsApp: Resolved sender ID %s to %s in enriched message for group %s\n", originalID, resolvedID, chatJID.String())
			}
		}
	} else {
		// For 1-on-1 chats, also resolve LIDs
		for i := range messages {
			msg := &messages[i]
			resolvedID, err := w.resolveContactID(msg.SenderID)
			if err == nil && resolvedID != msg.SenderID {
				msg.SenderID = resolvedID
			}
		}
	}

	for i := range messages {
		msg := &messages[i]
		if msg.QuotedBody != nil && *msg.QuotedBody != "" {
			repaired := w.formatLegacyPersistedMentions(*msg.QuotedBody)
			msg.QuotedBody = &repaired
		}

		// Skip if already enriched with a proper name (not a LID)
		// LIDs are numeric-only, so if SenderName contains only digits, it's likely a LID that needs enrichment
		hasProperName := msg.SenderName != "" && !isNumericOnly(msg.SenderName)
		if hasProperName && msg.SenderAvatarURL != "" {
			continue
		}

		// Parse sender JID
		senderJID, err := types.ParseJID(msg.SenderID)
		if err != nil {
			continue
		}

		// Get sender name
		if msg.SenderName == "" {
			if msg.IsFromMe {
				// Always try to get the actual name, even for messages from me
				if isGroup {
					msg.SenderName = w.lookupSenderNameInGroup(senderJID, chatJID)
				} else {
					msg.SenderName = w.lookupSenderName(senderJID)
				}
				// Fallback to sender ID if still empty
				if msg.SenderName == "" {
					msg.SenderName = msg.SenderID
				}
			} else {
				if isGroup {
					msg.SenderName = w.lookupSenderNameInGroup(senderJID, chatJID)
				} else {
					msg.SenderName = w.lookupSenderName(senderJID)
				}
				// Fallback to sender ID if still empty
				if msg.SenderName == "" {
					msg.SenderName = msg.SenderID
				}
			}
		} else if msg.SenderName == "You" {
			// Clean up old "You" values from DB and replace with actual name
			if isGroup {
				msg.SenderName = w.lookupSenderNameInGroup(senderJID, chatJID)
			} else {
				msg.SenderName = w.lookupSenderName(senderJID)
			}
			if msg.SenderName == "" {
				msg.SenderName = msg.SenderID
			}
			fmt.Printf("WhatsApp: Cleaned up 'You' in message %s, new name: %s\n", msg.ProtocolMsgID, msg.SenderName)
		}

		// Update LinkedAccount in database with discovered name (for 1-on-1 chats)
		// This ensures the name appears in the sidebar
		if !isGroup && !msg.IsFromMe && msg.SenderName != "" && msg.SenderName != msg.SenderID {
			w.updateLinkedAccountName(msg.SenderID, msg.SenderName)
		}

		// Get sender avatar URL
		if msg.SenderAvatarURL == "" {
			if msg.IsFromMe {
				msg.SenderAvatarURL = w.getProfilePictureURL(senderJID)
			} else {
				// First, try to get avatar from cached conversations
				w.mu.RLock()
				if cached, exists := w.conversations[msg.SenderID]; exists && cached.AvatarURL != "" {
					msg.SenderAvatarURL = cached.AvatarURL
					w.mu.RUnlock()
				} else {
					w.mu.RUnlock()

					// Check if avatar is already being loaded to avoid duplicate requests
					w.avatarLoadingMu.Lock()
					isLoading := w.avatarLoading[msg.SenderID]
					if !isLoading {
						w.avatarLoading[msg.SenderID] = true
					}
					w.avatarLoadingMu.Unlock()

					// Skip synchronous avatar loading to avoid API spam and blocking
					// Avatars will be loaded on-demand via RefreshContact or during initial sync
					w.avatarLoadingMu.Lock()
					delete(w.avatarLoading, msg.SenderID)
					w.avatarLoadingMu.Unlock()
				}
			}
		}

		// Enrich quoted message info and sender name
		if msg.QuotedMessageID != nil && *msg.QuotedMessageID != "" {
			if db.DB != nil {
				var origMsg models.Message
				if db.DB.Where("protocol_msg_id = ?", *msg.QuotedMessageID).First(&origMsg).Error == nil {
					if msg.QuotedBody == nil || *msg.QuotedBody == "" {
						bodyText := origMsg.Body
						if bodyText == "" && origMsg.Attachments != "" {
							bodyText = "📎 Attachment"
						}
						msg.QuotedBody = &bodyText
					}
					if msg.QuotedSenderName == "" {
						if origMsg.SenderName != "" {
							msg.QuotedSenderName = origMsg.SenderName
						}
					}
					if msg.QuotedSenderID == nil || *msg.QuotedSenderID == "" {
						msg.QuotedSenderID = &origMsg.SenderID
					}
				}
			}
		}

		if msg.QuotedSenderID != nil && *msg.QuotedSenderID != "" {
			quotedSenderJID, err := types.ParseJID(*msg.QuotedSenderID)
			if err == nil {
				var quotedSenderName string
				if isGroup {
					quotedSenderName = w.lookupSenderNameInGroup(quotedSenderJID, chatJID)
				} else {
					quotedSenderName = w.lookupSenderName(quotedSenderJID)
				}
				if quotedSenderName != "" {
					msg.QuotedSenderName = quotedSenderName
				} else if msg.QuotedSenderName == "" {
					msg.QuotedSenderName = *msg.QuotedSenderID
				}
			}
		}
	}
}

func (w *WhatsAppProvider) loadMessagesFromDatabase() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loadMessagesFromDatabaseLocked()
}

func (w *WhatsAppProvider) loadMessagesFromDatabaseLocked() {
	if db.DB == nil {
		return
	}

	// NOTE: We don't load messages here anymore - only conversations
	// Messages are loaded on-demand when a conversation is selected or a new message arrives
	// This matches the Slack provider behavior and improves startup performance
	fmt.Printf("WhatsApp: Skipping message loading on startup - messages will be loaded on-demand\n")

	// Still load conversations from database to populate the cache
	w.loadConversationsFromDatabaseLocked()
}

func (w *WhatsAppProvider) SendMessage(conversationID string, text string, file *core.Attachment, threadID *string) (*models.Message, error) {
	canonicalText := text
	providerText := messageformat.WhatsApp(text)
	if w.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}

	markUnused(file, threadID)

	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	// Parse conversation ID (JID)
	jid, err := types.ParseJID(rawConvID)
	if err != nil {
		return nil, fmt.Errorf("invalid conversation ID: %w", err)
	}

	// Create message
	msg := &waE2E.Message{
		Conversation: &providerText,
	}

	// Send message
	resp, err := w.client.SendMessage(w.ctx, jid, msg)
	if err != nil {
		return nil, fmt.Errorf("failed to send message: %w", err)
	}

	// Convert to our Message model
	senderID := w.client.Store.ID.ToNonAD().String()
	senderName := w.lookupSenderName(*w.client.Store.ID)
	if senderName == "" {
		senderName = senderID
	}
	senderAvatarURL := w.getProfilePictureURL(*w.client.Store.ID)

	sentMessage := &models.Message{
		ProtocolConvID:  nsConvID,
		ProtocolMsgID:   resp.ID,
		SenderID:        senderID,
		SenderName:      senderName,
		SenderAvatarURL: senderAvatarURL,
		Body:            canonicalText,
		Timestamp:       time.Now(),
		IsFromMe:        true,
	}

	// Store message in conversation cache and database
	w.appendMessageToConversation(sentMessage)

	// Emit MessageEvent to notify frontend
	select {
	case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *sentMessage}:
		fmt.Printf("WhatsApp: MessageEvent emitted successfully for sent message %s\n", sentMessage.ProtocolMsgID)
	default:
		fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent (channel full) for sent message %s\n", sentMessage.ProtocolMsgID)
	}

	return sentMessage, nil
}

func (w *WhatsAppProvider) SendMessageWithMentions(conversationID, text string, mentions []core.Mention, threadID, quotedMessageID *string) (*models.Message, error) {
	if quotedMessageID != nil {
		return w.SendReply(conversationID, text, *quotedMessageID)
	}
	if w.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}
	providerText := core.FormatMentions(text, mentions, func(mention core.Mention) string {
		jid, err := types.ParseJID(mention.UserID)
		if err != nil {
			return "@" + mention.DisplayName
		}
		return "@" + jid.User
	})
	rawConvID := core.StripConvID(conversationID)
	conversationJID, err := types.ParseJID(rawConvID)
	if err != nil {
		return nil, fmt.Errorf("invalid conversation ID: %w", err)
	}
	mentionedJIDs := make([]string, 0, len(mentions))
	for _, mention := range mentions {
		if mention.UserID != "" {
			mentionedJIDs = append(mentionedJIDs, mention.UserID)
		}
	}
	msg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        &providerText,
		ContextInfo: &waE2E.ContextInfo{MentionedJID: mentionedJIDs},
	}}
	resp, err := w.client.SendMessage(w.ctx, conversationJID, msg)
	if err != nil {
		return nil, fmt.Errorf("failed to send message: %w", err)
	}
	senderID := w.client.Store.ID.ToNonAD().String()
	senderName := w.lookupSenderName(*w.client.Store.ID)
	if senderName == "" {
		senderName = senderID
	}
	sent := &models.Message{
		ProtocolConvID: core.BuildConvID(w.getInstanceId(), rawConvID), ProtocolMsgID: resp.ID,
		SenderID: senderID, SenderName: senderName, SenderAvatarURL: w.getProfilePictureURL(*w.client.Store.ID),
		Body: text, Timestamp: time.Now(), IsFromMe: true,
	}
	w.appendMessageToConversation(sent)
	select {
	case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *sent}:
	default:
	}
	return sent, nil
}

func (w *WhatsAppProvider) SendReply(conversationID string, text string, quotedMessageID string) (*models.Message, error) {
	canonicalText := text
	providerText := messageformat.WhatsApp(text)
	fmt.Printf("WhatsApp: SendReply called: conversationID=%s, quotedMessageID=%s\n", conversationID, quotedMessageID)
	if w.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}

	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	// Parse conversation ID (JID)
	jid, err := types.ParseJID(rawConvID)
	if err != nil {
		return nil, fmt.Errorf("invalid conversation ID: %w", err)
	}

	// Find the quoted message
	var quotedMessage *models.Message
	w.mu.RLock()
	if msgs, ok := w.conversationMessages[nsConvID]; ok {
		for _, msg := range msgs {
			if msg.ProtocolMsgID == quotedMessageID {
				quotedMessage = &msg
				break
			}
		}
	}
	w.mu.RUnlock()

	// If not found in cache, try database
	if quotedMessage == nil && db.DB != nil {
		var dbMsg models.Message
		if err := db.DB.Where("protocol_msg_id = ?", quotedMessageID).First(&dbMsg).Error; err == nil {
			quotedMessage = &dbMsg
			fmt.Printf("WhatsApp: SendReply: Found quoted message in database\n")
		} else {
			fmt.Printf("WhatsApp: SendReply: Quoted message not found in database: %v\n", err)
		}
	}

	if quotedMessage == nil {
		return nil, fmt.Errorf("quoted message not found: %s", quotedMessageID)
	}

	// Parse sender JID from quoted message
	senderJID, err := types.ParseJID(quotedMessage.SenderID)
	if err != nil {
		fmt.Printf("WhatsApp: SendReply: Failed to parse sender JID: %v\n", err)
		return nil, fmt.Errorf("invalid sender ID in quoted message: %w", err)
	}

	// Determine quoted body text
	quotedBodyText := quotedMessage.Body
	if quotedBodyText == "" && quotedMessage.Attachments != "" {
		// Check for voice message in attachments
		var atts []models.Attachment
		if err := json.Unmarshal([]byte(quotedMessage.Attachments), &atts); err == nil {
			if len(atts) > 0 && atts[0].Type == "voice" {
				quotedBodyText = "🎤 Voice Message"
			} else if len(atts) > 0 && atts[0].Type == "audio" {
				quotedBodyText = "🎵 Audio"
			} else if len(atts) > 0 && atts[0].Type == "image" {
				quotedBodyText = "📷 Photo"
			} else if len(atts) > 0 && atts[0].Type == "video" {
				quotedBodyText = "🎥 Video"
			} else if len(atts) > 0 && atts[0].Type == "document" {
				if atts[0].FileName != "" {
					quotedBodyText = "📎 " + atts[0].FileName
				} else {
					quotedBodyText = "📎 Document"
				}
			}
		}
	}

	// Create ExtendedTextMessage with ContextInfo for the quoted message
	msg := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: &providerText,
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:    &quotedMessageID,
				Participant: proto.String(senderJID.String()),
				QuotedMessage: &waE2E.Message{
					Conversation: &quotedBodyText,
				},
			},
		},
	}

	// Send message
	resp, err := w.client.SendMessage(w.ctx, jid, msg)
	if err != nil {
		return nil, fmt.Errorf("failed to send reply: %w", err)
	}

	// Get quoted sender name for display
	var quotedSenderName string
	isGroup := jid.Server == types.GroupServer
	if isGroup {
		quotedSenderName = w.lookupSenderNameInGroup(senderJID, jid)
	} else {
		quotedSenderName = w.lookupSenderName(senderJID)
	}
	if quotedSenderName == "" {
		quotedSenderName = quotedMessage.SenderID
	}

	// Convert to our Message model
	senderID := w.client.Store.ID.ToNonAD().String()
	senderName := w.lookupSenderName(*w.client.Store.ID)
	if senderName == "" {
		senderName = senderID
	}
	senderAvatarURL := w.getProfilePictureURL(*w.client.Store.ID)

	sentMessage := &models.Message{
		ProtocolConvID:   nsConvID,
		ProtocolMsgID:    resp.ID,
		SenderID:         senderID,
		SenderName:       senderName,
		SenderAvatarURL:  senderAvatarURL,
		Body:             canonicalText,
		Timestamp:        time.Now(),
		IsFromMe:         true,
		QuotedMessageID:  &quotedMessageID,
		QuotedSenderID:   &quotedMessage.SenderID,
		QuotedBody:       &quotedBodyText,
		QuotedSenderName: quotedSenderName,
	}

	// Store message in conversation cache and database
	w.appendMessageToConversation(sentMessage)

	// Emit MessageEvent to notify frontend
	select {
	case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *sentMessage}:
		fmt.Printf("WhatsApp: MessageEvent emitted successfully for sent reply %s\n", sentMessage.ProtocolMsgID)
	default:
		fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent (channel full) for sent reply %s\n", sentMessage.ProtocolMsgID)
	}

	return sentMessage, nil
}

func (w *WhatsAppProvider) SendThreadReply(conversationID string, text string, threadID string, quotedMessageID string) (*models.Message, error) {
	sentMessage, err := w.SendReply(conversationID, text, quotedMessageID)
	if err != nil {
		return nil, err
	}
	if sentMessage != nil {
		sentMessage.ThreadID = &threadID
		if db.DB != nil && sentMessage.ProtocolMsgID != "" {
			db.DB.Model(&models.Message{}).
				Where("protocol_msg_id = ?", sentMessage.ProtocolMsgID).
				Update("thread_id", threadID)
		}
	}
	return sentMessage, nil
}

func (w *WhatsAppProvider) EditMessage(conversationID string, messageID string, newText string) (*models.Message, error) {
	canonicalText := newText
	providerText := messageformat.WhatsApp(newText)
	fmt.Printf("WhatsApp: EditMessage called: conversationID=%s, messageID=%s\n", conversationID, messageID)
	if w.client == nil {
		fmt.Printf("WhatsApp: EditMessage error: client not initialized\n")
		return nil, fmt.Errorf("client not initialized")
	}

	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	// Parse conversation ID (JID)
	jid, err := types.ParseJID(rawConvID)
	if err != nil {
		fmt.Printf("WhatsApp: EditMessage error: invalid conversation ID: %v\n", err)
		return nil, fmt.Errorf("invalid conversation ID: %w", err)
	}

	// Find the original message
	var originalMsg *models.Message
	w.mu.RLock()
	if msgs, ok := w.conversationMessages[nsConvID]; ok {
		for _, msg := range msgs {
			if msg.ProtocolMsgID == messageID {
				originalMsg = &msg
				break
			}
		}
	}
	w.mu.RUnlock()

	// If not found in cache, try database
	if originalMsg == nil && db.DB != nil {
		var dbMsg models.Message
		if err := db.DB.Where("protocol_msg_id = ?", messageID).First(&dbMsg).Error; err == nil {
			originalMsg = &dbMsg
			fmt.Printf("WhatsApp: EditMessage: Found message in database\n")
		} else {
			fmt.Printf("WhatsApp: EditMessage: Message not found in database: %v\n", err)
		}
	}

	if originalMsg == nil {
		fmt.Printf("WhatsApp: EditMessage error: message not found: %s\n", messageID)
		return nil, fmt.Errorf("message not found: %s", messageID)
	}

	// Preserve the original quote context. WhatsApp replaces the message content
	// with EditedMessage, so a plain Conversation payload would remove the reply.
	editedContent := &waE2E.Message{Conversation: &providerText}
	if originalMsg.QuotedMessageID != nil && *originalMsg.QuotedMessageID != "" {
		quotedBody := ""
		if originalMsg.QuotedBody != nil {
			quotedBody = *originalMsg.QuotedBody
		}
		contextInfo := &waE2E.ContextInfo{
			StanzaID:      originalMsg.QuotedMessageID,
			Participant:   originalMsg.QuotedSenderID,
			QuotedMessage: &waE2E.Message{Conversation: &quotedBody},
		}
		editedContent = &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text:        &providerText,
				ContextInfo: contextInfo,
			},
		}
	}

	// Create a ProtocolMessage of type MESSAGE_EDIT
	protocolMsg := &waProto.ProtocolMessage{
		Type: waProto.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key: &waProto.MessageKey{
			RemoteJID: proto.String(rawConvID),
			ID:        proto.String(messageID),
		},
		EditedMessage: editedContent,
	}

	// Create the message with the protocol message
	msg := &waE2E.Message{
		ProtocolMessage: protocolMsg,
	}

	fmt.Printf("WhatsApp: EditMessage: Sending edit protocol message to WhatsApp server\n")
	// Send the edit message
	_, err = w.client.SendMessage(w.ctx, jid, msg)
	if err != nil {
		fmt.Printf("WhatsApp: EditMessage error: failed to send edit message: %v\n", err)
		return nil, fmt.Errorf("failed to send edit message: %w", err)
	}
	fmt.Printf("WhatsApp: EditMessage: Edit message sent to WhatsApp server\n")

	// Update the message in our cache and database
	updatedMessage := *originalMsg
	updatedMessage.Body = canonicalText
	editedAt := time.Now()
	updatedMessage.IsEdited = true
	updatedMessage.EditedTimestamp = &editedAt

	w.mu.Lock()
	if msgs, ok := w.conversationMessages[nsConvID]; ok {
		for idx := range msgs {
			if msgs[idx].ProtocolMsgID == messageID {
				msgs[idx] = updatedMessage
				w.conversationMessages[nsConvID][idx] = msgs[idx]
				break
			}
		}
	}
	w.mu.Unlock()

	// Update in database
	if db.DB != nil {
		updates := map[string]interface{}{
			"body":             canonicalText,
			"is_edited":        true,
			"edited_timestamp": editedAt,
		}
		if err := db.DB.Model(&models.Message{}).
			Where("protocol_msg_id = ?", messageID).
			Updates(updates).Error; err != nil {
			fmt.Printf("WhatsApp: Failed to update message body in database: %v\n", err)
		}
	}

	// Emit MessageEvent to notify frontend
	select {
	case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: updatedMessage}:
		fmt.Printf("WhatsApp: MessageEvent emitted for edited message %s\n", messageID)
	default:
		fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent for edited message %s\n", messageID)
	}

	return &updatedMessage, nil
}

func (w *WhatsAppProvider) DeleteMessage(conversationID string, messageID string) error {
	fmt.Printf("WhatsApp: DeleteMessage called: conversationID=%s, messageID=%s\n", conversationID, messageID)
	if w.client == nil {
		fmt.Printf("WhatsApp: DeleteMessage error: client not initialized\n")
		return fmt.Errorf("client not initialized")
	}

	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	// Parse conversation ID (JID)
	jid, err := types.ParseJID(rawConvID)
	if err != nil {
		fmt.Printf("WhatsApp: DeleteMessage error: invalid conversation ID: %v\n", err)
		return fmt.Errorf("invalid conversation ID: %w", err)
	}

	// Find the message to verify it exists and get its details
	var message *models.Message
	w.mu.RLock()
	if msgs, ok := w.conversationMessages[nsConvID]; ok {
		for _, msg := range msgs {
			if msg.ProtocolMsgID == messageID {
				message = &msg
				break
			}
		}
	}
	w.mu.RUnlock()

	// If not found in cache, try database
	if message == nil && db.DB != nil {
		var dbMsg models.Message
		if err := db.DB.Where("protocol_msg_id = ?", messageID).First(&dbMsg).Error; err == nil {
			message = &dbMsg
			fmt.Printf("WhatsApp: DeleteMessage: Found message in database\n")
		} else {
			fmt.Printf("WhatsApp: DeleteMessage: Message not found in database: %v\n", err)
		}
	}

	if message == nil {
		fmt.Printf("WhatsApp: DeleteMessage error: message not found: %s\n", messageID)
		return fmt.Errorf("message not found: %s", messageID)
	}

	fmt.Printf("WhatsApp: DeleteMessage: Found message, revoking on WhatsApp server\n")
	// Revoke the message using WhatsApp's revoke functionality
	_, err = w.client.RevokeMessage(w.ctx, jid, types.MessageID(messageID))
	if err != nil {
		fmt.Printf("WhatsApp: DeleteMessage error: failed to revoke message: %v\n", err)
		return fmt.Errorf("failed to revoke message: %w", err)
	}
	fmt.Printf("WhatsApp: DeleteMessage: Message revoked on WhatsApp server\n")

	// Mark message as deleted in our cache and database
	deletedBy := ""
	if w.client.Store != nil && w.client.Store.ID != nil {
		deletedBy = w.client.Store.ID.String()
	}
	deletedAt := time.Now()

	updated := w.markMessageAsDeleted(nsConvID, messageID, deletedBy, "deleted", deletedAt)
	if updated == nil {
		fmt.Printf("WhatsApp: Warning - Message %s was revoked but not found in cache\n", messageID)
	}

	// Emit MessageEvent to notify frontend
	if updated != nil {
		select {
		case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *updated}:
			fmt.Printf("WhatsApp: MessageEvent emitted for deleted message %s\n", messageID)
		default:
			fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent for deleted message %s\n", messageID)
		}
	}

	return nil
}

func (w *WhatsAppProvider) SendFile(conversationID string, file *core.Attachment, threadID *string) (*models.Message, error) {
	if w.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}

	if file == nil {
		return nil, fmt.Errorf("file is required")
	}

	markUnused(threadID)

	rawConvID := core.StripConvID(conversationID)
	nsConvID := core.BuildConvID(w.getInstanceId(), rawConvID)

	// Parse conversation ID (JID)
	jid, err := types.ParseJID(rawConvID)
	if err != nil {
		return nil, fmt.Errorf("invalid conversation ID: %w", err)
	}

	// Determine media type and upload with correct type
	var attachmentType string
	var uploadType whatsmeow.MediaType

	mimeType := strings.ToLower(strings.TrimSpace(file.MimeType))
	if isWhatsAppImageMIME(mimeType) {
		uploadType = whatsmeow.MediaImage
		attachmentType = "image"
	} else if strings.HasPrefix(mimeType, "video/") {
		uploadType = whatsmeow.MediaVideo
		attachmentType = "video"
	} else if strings.HasPrefix(mimeType, "audio/") {
		uploadType = whatsmeow.MediaAudio
		attachmentType = "audio"
	} else {
		uploadType = whatsmeow.MediaDocument
		attachmentType = "document"
	}

	// Upload the file
	uploadResp, err := w.client.Upload(w.ctx, file.Data, uploadType)
	if err != nil {
		return nil, fmt.Errorf("failed to upload file: %w", err)
	}

	// Create message based on media type
	var msg *waE2E.Message
	if attachmentType == "image" {
		msg = &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				URL:           &uploadResp.URL,
				DirectPath:    &uploadResp.DirectPath,
				Mimetype:      &file.MimeType,
				Caption:       nil,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    &uploadResp.FileLength,
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
			},
		}
	} else if attachmentType == "video" {
		msg = &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				URL:           &uploadResp.URL,
				DirectPath:    &uploadResp.DirectPath,
				Mimetype:      &file.MimeType,
				Caption:       nil,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    &uploadResp.FileLength,
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
			},
		}
	} else if attachmentType == "audio" {
		msg = &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				URL:           &uploadResp.URL,
				DirectPath:    &uploadResp.DirectPath,
				Mimetype:      &file.MimeType,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    &uploadResp.FileLength,
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
			},
		}
	} else {
		// Send as document
		fileName := file.FileName
		if fileName == "" {
			fileName = "file"
		}
		msg = &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				URL:           &uploadResp.URL,
				DirectPath:    &uploadResp.DirectPath,
				Mimetype:      &file.MimeType,
				FileName:      &fileName,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    &uploadResp.FileLength,
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
			},
		}
	}

	// Send message
	resp, err := w.client.SendMessage(w.ctx, jid, msg)
	if err != nil {
		return nil, fmt.Errorf("failed to send file: %w", err)
	}

	// Cache the file locally
	configDir, err := os.UserConfigDir()
	if err == nil {
		cacheDir := filepath.Join(configDir, "Loom", "whatsapp", "attachments")
		os.MkdirAll(cacheDir, 0700)

		hash := sha256.Sum256([]byte(resp.ID + attachmentType))
		ext := filepath.Ext(file.FileName)
		if ext == "" {
			// Determine extension from mime type
			switch {
			case strings.HasPrefix(mimeType, "image/"):
				ext = ".jpg"
			case strings.HasPrefix(mimeType, "video/"):
				ext = ".mp4"
			case strings.HasPrefix(mimeType, "audio/"):
				ext = ".mp3"
			case mimeType == "application/pdf":
				ext = ".pdf"
			default:
				ext = ".bin"
			}
		}
		filename := hex.EncodeToString(hash[:]) + ext
		cachePath := filepath.Join(cacheDir, filename)

		// Save file to cache
		if err := os.WriteFile(cachePath, file.Data, 0644); err == nil {
			// Create attachment info
			attachment := models.Attachment{
				Type:     attachmentType,
				URL:      cachePath,
				FileName: file.FileName,
				FileSize: int64(file.FileSize),
				MimeType: file.MimeType,
			}

			// Convert to JSON for storage
			attachmentsJSON, _ := json.Marshal([]models.Attachment{attachment})

			// Convert to our Message model
			senderID := w.client.Store.ID.ToNonAD().String()
			senderName := w.lookupSenderName(*w.client.Store.ID)
			if senderName == "" {
				senderName = senderID
			}
			senderAvatarURL := w.getProfilePictureURL(*w.client.Store.ID)

			sentMessage := &models.Message{
				ProtocolConvID:  nsConvID,
				ProtocolMsgID:   resp.ID,
				SenderID:        senderID,
				SenderName:      senderName,
				SenderAvatarURL: senderAvatarURL,
				Body:            "",
				Attachments:     string(attachmentsJSON),
				Timestamp:       time.Now(),
				IsFromMe:        true,
			}

			// Store message in conversation cache and database
			w.appendMessageToConversation(sentMessage)

			// Emit MessageEvent to notify frontend
			select {
			case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *sentMessage}:
				fmt.Printf("WhatsApp: MessageEvent emitted successfully for sent file %s\n", sentMessage.ProtocolMsgID)
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent (channel full) for sent file %s\n", sentMessage.ProtocolMsgID)
			}

			return sentMessage, nil
		}
	}

	// If caching failed, still return the message without attachment info
	senderID := w.client.Store.ID.ToNonAD().String()
	senderName := w.lookupSenderName(*w.client.Store.ID)
	if senderName == "" {
		senderName = senderID
	}
	senderAvatarURL := w.getProfilePictureURL(*w.client.Store.ID)

	sentMessage := &models.Message{
		ProtocolConvID:  nsConvID,
		ProtocolMsgID:   resp.ID,
		SenderID:        senderID,
		SenderName:      senderName,
		SenderAvatarURL: senderAvatarURL,
		Body:            "",
		Timestamp:       time.Now(),
		IsFromMe:        true,
	}

	w.appendMessageToConversation(sentMessage)

	select {
	case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *sentMessage}:
		fmt.Printf("WhatsApp: MessageEvent emitted successfully for sent file %s\n", sentMessage.ProtocolMsgID)
	default:
		fmt.Printf("WhatsApp: WARNING - Failed to emit MessageEvent (channel full) for sent file %s\n", sentMessage.ProtocolMsgID)
	}

	return sentMessage, nil
}

// isWhatsAppImageMIME only returns true for formats that WhatsApp clients can
// render as an ImageMessage. In particular, Google Messages commonly exposes
// iPhone photos as image/heic. The media upload endpoint accepts those bytes,
// but recipients don't receive a usable image message, so SendFile must fall
// back to a DocumentMessage for such formats.
func isWhatsAppImageMIME(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

// inferGroupReceipts infers delivery/read receipts for group messages based on participant activity.
// Logic: If at least 1 participant replied/reacted → all get "delivered"
//
//	If ALL participants replied/reacted → all get "read"
func (w *WhatsAppProvider) inferGroupReceipts(messages []models.Message, conversationID string) {
	fmt.Printf("WhatsApp: inferGroupReceipts called for %s with %d messages\n", conversationID, len(messages))

	if len(messages) == 0 {
		return
	}

	// Only process group chats
	if len(conversationID) < 5 || conversationID[len(conversationID)-5:] != "@g.us" {
		fmt.Printf("WhatsApp: Skipping inference - not a group chat: %s\n", conversationID)
		return
	}

	// Get current user ID
	var currentUserID string
	w.mu.RLock()
	if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
		currentUserID = w.client.Store.ID.String()
	}
	w.mu.RUnlock()
	if currentUserID == "" {
		return
	}

	// Build a map of participant activity (latest timestamp of reply or reaction)
	participantActivity := make(map[string]time.Time)

	// Collect all participants who have sent messages or reactions
	for _, msg := range messages {
		if msg.SenderID == currentUserID {
			continue // Skip current user's messages
		}

		// Track message timestamp as activity
		if existing, ok := participantActivity[msg.SenderID]; !ok || msg.Timestamp.After(existing) {
			participantActivity[msg.SenderID] = msg.Timestamp
		}

		// Track reactions as activity
		for _, reaction := range msg.Reactions {
			if reaction.UserID == currentUserID {
				continue // Skip current user's reactions
			}
			if existing, ok := participantActivity[reaction.UserID]; !ok || reaction.CreatedAt.After(existing) {
				participantActivity[reaction.UserID] = reaction.CreatedAt
			}
		}
	}

	if len(participantActivity) == 0 {
		fmt.Printf("WhatsApp: No participant activity found for group %s\n", conversationID)
		return
	}

	fmt.Printf("WhatsApp: Found %d active participants in group %s\n", len(participantActivity), conversationID)

	// Process each message sent by current user
	for i := range messages {
		msg := &messages[i]

		// Only process messages from current user
		if !msg.IsFromMe {
			continue
		}

		// Skip if message already has receipts from actual events
		if len(msg.Receipts) > 0 {
			continue
		}

		// Count participants with activity after this message
		participantsWithActivity := 0
		for _, activityTime := range participantActivity {
			if activityTime.After(msg.Timestamp) {
				participantsWithActivity++
			}
		}

		if participantsWithActivity == 0 {
			continue // No activity after this message
		}

		// Determine receipt type
		var receiptType string
		if participantsWithActivity == len(participantActivity) {
			// ALL participants have activity → "read"
			receiptType = "read"
		} else {
			// At least 1 participant has activity → "delivered"
			receiptType = "delivery"
		}

		// Create receipts for all participants
		receipts := make([]models.MessageReceipt, 0, len(participantActivity))
		for userID := range participantActivity {
			receipts = append(receipts, models.MessageReceipt{
				UserID:      userID,
				ReceiptType: receiptType,
				Timestamp:   msg.Timestamp, // Use message timestamp as we don't have exact receipt time
				CreatedAt:   time.Now(),
				UpdatedAt:   time.Now(),
			})
		}

		msg.Receipts = receipts
		fmt.Printf("WhatsApp: Inferred %d %s receipts for group message %s\n", len(receipts), receiptType, msg.ProtocolMsgID)
	}
}
