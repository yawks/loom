package whatsapp

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"gorm.io/gorm"
)

func (w *WhatsAppProvider) cancelSyncFallback() {
	w.syncFallbackMu.Lock()
	if w.syncFallbackTimer != nil {
		w.syncFallbackTimer.Stop()
		w.syncFallbackTimer = nil
	}
	w.syncFallbackMu.Unlock()
}

func (w *WhatsAppProvider) scheduleSyncFallback() {
	w.syncFallbackMu.Lock()
	if w.syncFallbackTimer != nil {
		w.syncFallbackTimer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(30*time.Second, func() {
		w.syncFallbackMu.Lock()
		if w.syncFallbackTimer != timer {
			w.syncFallbackMu.Unlock()
			return
		}
		w.syncFallbackTimer = nil
		w.syncFallbackMu.Unlock()

		w.mu.RLock()
		connected := w.client != nil && w.client.Store != nil && w.client.Store.ID != nil && !w.disconnected
		w.mu.RUnlock()
		if !connected {
			return
		}
		startedAt := time.Now()
		fmt.Printf("WhatsApp: Sync fallback starting contact finalization after 30s quiet period\n")
		contacts, err := w.GetContacts()
		if err != nil {
			fmt.Printf("WhatsApp: Sync fallback contact finalization failed after %s: %v\n", time.Since(startedAt), err)
			w.emitSyncStatus(core.SyncStatusError, fmt.Sprintf("Failed to refresh conversations: %v", err), -1)
			return
		}
		fmt.Printf("WhatsApp: Fallback completed contact finalization in %s with %d conversations\n", time.Since(startedAt), len(contacts))
		w.emitSyncStatus(core.SyncStatusCompleted, fmt.Sprintf("Sync completed - %d conversations available", len(contacts)), 100)
	})
	w.syncFallbackTimer = timer
	w.syncFallbackMu.Unlock()
}

func (w *WhatsAppProvider) eventHandler(evt interface{}) {
	// Log ALL events to help debug
	eventType := fmt.Sprintf("%T", evt)
	verboseLogf("WhatsApp: [EVENT] Received event type: %s\n", eventType)

	switch v := evt.(type) {
	case *events.GroupInfo:
		convID := core.BuildConvID(w.getInstanceId(), v.JID.String())
		changeType := core.GroupChangeUpdated
		participantID := ""
		switch {
		case len(v.Join) > 0:
			changeType, participantID = core.GroupChangeParticipantAdded, v.Join[0].String()
		case len(v.Leave) > 0:
			changeType, participantID = core.GroupChangeParticipantRemoved, v.Leave[0].String()
		case len(v.Promote) > 0:
			changeType, participantID = core.GroupChangeParticipantPromoted, v.Promote[0].String()
		case len(v.Demote) > 0:
			changeType, participantID = core.GroupChangeParticipantDemoted, v.Demote[0].String()
		}
		groupName := ""
		if v.Name != nil {
			groupName = v.Name.Name
			w.mu.Lock()
			w.knownGroups[v.JID.String()] = groupName
			w.mu.Unlock()
		}
		w.scheduleGroupParticipantsCache(v.JID)
		select {
		case w.eventChan <- core.GroupChangeEvent{InstanceID: w.getInstanceId(), ConversationID: convID, ChangeType: changeType, GroupName: groupName, ParticipantID: participantID, Timestamp: v.Timestamp.Unix()}:
		default:
		}
	case *events.JoinedGroup:
		// GetContacts normally discovers groups through GetJoinedGroups, but that
		// list is cached for an hour. Record a newly joined group immediately so
		// the refresh triggered by GroupChangeEvent can expose it without waiting
		// for the cache to expire.
		w.cacheJoinedGroup(v.JID, v.Name)
		w.scheduleGroupParticipantsCache(v.JID)
		select {
		case w.eventChan <- core.GroupChangeEvent{InstanceID: w.getInstanceId(), ConversationID: core.BuildConvID(w.getInstanceId(), v.JID.String()), ChangeType: core.GroupChangeCreated, GroupName: v.Name, Timestamp: time.Now().Unix()}:
		default:
		}
	case *events.Picture:
		if v.JID.Server != types.GroupServer {
			break
		}
		w.avatarFailuresMu.Lock()
		delete(w.avatarFailures, v.JID.String())
		w.avatarFailuresMu.Unlock()
		avatar := ""
		if !v.Remove {
			avatar = w.getProfilePictureURL(v.JID)
			if avatar == "" {
				break // A failed download must not erase the previous photo.
			}
		}
		if err := db.UpdateConversationAvatar(w.getInstanceId(), core.BuildConvID(w.getInstanceId(), v.JID.String()), avatar); err != nil {
			fmt.Printf("WhatsApp: Failed to update group avatar: %v\n", err)
			break
		}
		w.mu.Lock()
		if account, ok := w.conversations[v.JID.String()]; ok {
			account.AvatarURL = avatar
			w.conversations[v.JID.String()] = account
		}
		w.mu.Unlock()
		select {
		case w.eventChan <- core.GroupChangeEvent{InstanceID: w.getInstanceId(), ConversationID: core.BuildConvID(w.getInstanceId(), v.JID.String()), ChangeType: core.GroupChangeUpdated, Timestamp: v.Timestamp.Unix()}:
		default:
		}
	case *events.Message:
		w.logLegacyMessageResponse(v)
		// Convert WhatsApp message to our Message model
		verboseLogf("WhatsApp: Received message event from %s in chat %s\n", v.Info.Sender.String(), v.Info.Chat.String())

		// IMPORTANT: Create LID -> JID mapping for typing indicators
		// WhatsApp now sends typing indicators with LIDs instead of JIDs
		// We need to extract and persist the mapping from incoming messages

		// Log all message info fields for debugging
		verboseLogf("WhatsApp: [MESSAGE] Chat: %s (server: %s), Sender: %s (server: %s), PushName: %s, IsFromMe: %v\n",
			v.Info.Chat.String(), v.Info.Chat.Server,
			v.Info.Sender.String(), v.Info.Sender.Server,
			v.Info.PushName, v.Info.IsFromMe)

		// Strategy 1: Chat is LID + Sender is standard JID (messages FROM others)
		if v.Info.Chat.Server == "lid" && v.Info.Sender.Server == types.DefaultUserServer {
			chatLID := v.Info.Chat.String()
			senderJID := v.Info.Sender.String()

			fmt.Printf("WhatsApp: *** FOUND LID MAPPING (incoming) *** Chat LID: %s -> Sender JID: %s\n", chatLID, senderJID)

			if err := w.saveLIDMapping(chatLID, senderJID); err != nil {
				fmt.Printf("WhatsApp: Warning - Failed to save LID mapping: %v\n", err)
			} else {
				// Also store in LinkedAccount.Extra for persistence
				w.storeContactMapping(chatLID, senderJID)
				w.lidToJIDMu.RLock()
				totalMappings := len(w.lidToJIDMap)
				w.lidToJIDMu.RUnlock()
				fmt.Printf("WhatsApp: Saved LID->JID mapping! Total mappings: %d\n", totalMappings)
			}
		}

		// Strategy 2: Sender is LID + Chat is standard JID (messages TO others - our outgoing messages)
		if v.Info.Sender.Server == "lid" && v.Info.Chat.Server == types.DefaultUserServer {
			senderLID := v.Info.Sender.String()
			chatJID := v.Info.Chat.String()

			fmt.Printf("WhatsApp: *** FOUND LID MAPPING (outgoing) *** Sender LID: %s -> Chat JID: %s\n", senderLID, chatJID)

			if err := w.saveLIDMapping(senderLID, chatJID); err != nil {
				fmt.Printf("WhatsApp: Warning - Failed to save LID mapping: %v\n", err)
			} else {
				// Also store in LinkedAccount.Extra for persistence
				w.storeContactMapping(senderLID, chatJID)
				w.lidToJIDMu.RLock()
				totalMappings := len(w.lidToJIDMap)
				w.lidToJIDMu.RUnlock()
				fmt.Printf("WhatsApp: Saved LID->JID mapping! Total mappings: %d\n", totalMappings)
			}
		}

		// Log if neither condition matched
		if v.Info.Chat.Server != "lid" && v.Info.Sender.Server != "lid" {
			verboseLogf("WhatsApp: [MESSAGE] No LID detected, both are standard JIDs\n")

			// WORKAROUND: WhatsApp normalizes LIDs in MessageInfo but keeps them in XML
			// The raw XML message contains sender_lid that we can't access through whatsmeow
			// As a workaround, we'll query the database to see if we've received any
			// ChatPresence events with LIDs recently and try to map them to this contact

			// This is a known limitation: we need to rely on the user exchanging messages
			// AFTER receiving a ChatPresence event to create the mapping
			fmt.Printf("WhatsApp: [MESSAGE] Note: If this contact uses LID privacy, the mapping will be created from ChatPresence fallback\n")
		} else if v.Info.Chat.Server == "lid" && v.Info.Sender.Server == "lid" {
			fmt.Printf("WhatsApp: [MESSAGE] WARNING - Both Chat and Sender are LIDs! Cannot create mapping.\n")
		}

		if w.handlePollVote(v, true) {
			break
		}

		// Check if this is a reaction message
		if v.Message != nil && v.Message.GetReactionMessage() != nil {
			reactionMsg := v.Message.GetReactionMessage()
			key := reactionMsg.GetKey()
			if key != nil {
				targetMsgID := key.GetID()
				rawTargetConvID := key.GetRemoteJID()
				if rawTargetConvID == "" {
					rawTargetConvID = v.Info.Chat.String()
				}
				// Use namespaced ID so the DB lookup in app.go (protocol_conv_id column) matches.
				nsTargetConvID := core.BuildConvID(w.getInstanceId(), rawTargetConvID)
				emoji := reactionMsg.GetText()
				senderID := w.canonicalReactionUserID(v.Info.Sender.String())

				// Empty emoji means reaction was removed
				added := emoji != ""

				fmt.Printf("WhatsApp: Received reaction event: message=%s, emoji=%s, added=%v, sender=%s\n", targetMsgID, emoji, added, senderID)

				// Emit reaction event
				select {
				case w.eventChan <- core.ReactionEvent{InstanceID: w.getInstanceId(),
					ConversationID: nsTargetConvID,
					MessageID:      targetMsgID,
					UserID:         senderID,
					Emoji:          emoji,
					Added:          added,
					Timestamp:      v.Info.Timestamp.Unix(),
				}:
					fmt.Printf("WhatsApp: ReactionEvent emitted successfully for message %s, emoji %s\n", targetMsgID, emoji)
				default:
					fmt.Printf("WhatsApp: WARNING - Failed to emit ReactionEvent (channel full) for message %s\n", targetMsgID)
				}
				break
			}
		}

		if w.tryHandleProtocolMessage(v, true) {
			fmt.Printf("WhatsApp: Message event was a protocol update (handled separately)\n")
			break
		}

		// Check if this is an edited message (message with same ID as existing message)
		rawConvID := v.Info.Chat.String()
		convID := core.BuildConvID(w.getInstanceId(), rawConvID)
		msgID := v.Info.ID
		verboseLogf("WhatsApp: Processing message event: ID=%s, Chat=%s, Sender=%s\n", msgID, convID, v.Info.Sender.String())

		// First, convert the message to get its body
		msg := w.convertMessage(v)
		if msg == nil {
			fmt.Printf("WhatsApp: WARNING - convertMessage returned nil for message %s\n", msgID)
			break
		}
		if msg.Poll != nil && v.SourceWebMsg != nil {
			w.applyPollSnapshot(msg, v.SourceWebMsg)
		}
		if msg.CallType != "" {
			duration := "unknown"
			if msg.CallDurationSecs != nil {
				duration = fmt.Sprintf("%ds", *msg.CallDurationSecs)
			}
			w.log("WhatsApp: Live call message=%s outcome=%s duration=%s\n", msg.ProtocolMsgID, msg.CallOutcome, duration)
		}
		msgID = msg.ProtocolMsgID

		// Check if message with same ID already exists
		var existingMsg *models.Message
		w.mu.RLock()
		if msgs, ok := w.conversationMessages[convID]; ok {
			for _, m := range msgs {
				if m.ProtocolMsgID == msgID {
					existingMsg = &m
					break
				}
			}
		}
		w.mu.RUnlock()

		// If not found in cache, check database
		if existingMsg == nil && db.DB != nil {
			var dbMsg models.Message
			result := db.ForProvider(db.DB, w.getInstanceId()).Messages().Preload("Receipts").Preload("Reactions").Where("protocol_conv_id = ? AND protocol_msg_id = ?", convID, msgID).Find(&dbMsg)
			if result.Error == nil && result.RowsAffected > 0 {
				existingMsg = &dbMsg
				verboseLogf("WhatsApp: Found existing message %s in database\n", msgID)
				// Also add to cache if we found it in DB
				w.mu.Lock()
				if msgs, ok := w.conversationMessages[convID]; ok {
					// Check if it's not already there (shouldn't be, but just in case)
					found := false
					for _, m := range msgs {
						if m.ProtocolMsgID == msgID {
							found = true
							break
						}
					}
					if !found {
						w.setCachedConversationMessagesLocked(convID, append(msgs, dbMsg))
					}
				}
				w.mu.Unlock()
			} else if result.Error != nil {
				fmt.Printf("WhatsApp: Failed to look up message %s in database: %v\n", msgID, result.Error)
			}
		}

		// If message exists, it might be an edit - check if content changed
		if existingMsg != nil {
			verboseLogf("WhatsApp: Found existing message %s: old body='%s', new body='%s'\n", msgID, existingMsg.Body, msg.Body)
			if v.Message.GetLiveLocationMessage() != nil {
				existingMsg.Attachments = msg.Attachments
				if msg.Body != "" {
					existingMsg.Body = msg.Body
				}
				w.mu.Lock()
				if messages, ok := w.conversationMessages[convID]; ok {
					for index := range messages {
						if messages[index].ProtocolMsgID == msgID {
							messages[index] = *existingMsg
							break
						}
					}
				}
				w.mu.Unlock()
				if db.DB != nil {
					db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("protocol_conv_id = ? AND protocol_msg_id = ?", convID, msgID).Updates(map[string]interface{}{
						"attachments": existingMsg.Attachments,
						"body":        existingMsg.Body,
					})
				}
				select {
				case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *existingMsg}:
				default:
				}
				break
			}
			// Normal Message events with an existing protocol ID are re-deliveries or
			// richer history representations, not edits. Real WhatsApp edits arrive as
			// ProtocolMessage_MESSAGE_EDIT and are handled above. Merge fields that may
			// have been missing during the first conversion (notably image captions and
			// downloaded attachments) without showing a false "edited" indicator.
			reconcileDuplicateMessage(existingMsg, msg)
			w.mu.Lock()
			if msgs, ok := w.conversationMessages[convID]; ok {
				for idx := range msgs {
					if msgs[idx].ProtocolMsgID == msgID {
						msgs[idx] = *existingMsg
						break
					}
				}
			}
			w.mu.Unlock()
			if db.DB != nil {
				var encodedPoll interface{}
				var encodedPollVoteState interface{}
				if existingMsg.Poll != nil {
					if pollJSON, marshalErr := json.Marshal(existingMsg.Poll); marshalErr == nil {
						encodedPoll = string(pollJSON)
					} else {
						fmt.Printf("WhatsApp: Failed to encode reconciled poll %s: %v\n", msgID, marshalErr)
					}
				}
				if existingMsg.PollVoteState != nil {
					if stateJSON, marshalErr := json.Marshal(existingMsg.PollVoteState); marshalErr == nil {
						encodedPollVoteState = string(stateJSON)
					} else {
						fmt.Printf("WhatsApp: Failed to encode reconciled poll state %s: %v\n", msgID, marshalErr)
					}
				}
				if err := db.ForProvider(db.DB, w.getInstanceId()).Messages().
					Where("protocol_conv_id = ? AND protocol_msg_id = ?", convID, msgID).
					Updates(map[string]interface{}{
						"call_type":                existingMsg.CallType,
						"call_outcome":             existingMsg.CallOutcome,
						"call_duration_secs":       existingMsg.CallDurationSecs,
						"call_is_video":            existingMsg.CallIsVideo,
						"call_participants":        existingMsg.CallParticipants,
						"body":                     existingMsg.Body,
						"attachments":              existingMsg.Attachments,
						"poll":                     encodedPoll,
						"poll_transport_sender_id": existingMsg.PollTransportSenderID,
						"poll_vote_state":          encodedPollVoteState,
					}).Error; err != nil {
					fmt.Printf("WhatsApp: Failed to reconcile duplicate message %s: %v\n", msgID, err)
				}
			}
			select {
			case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *existingMsg, IsUpdate: true}:
			default:
			}
			break
		}

		// Normal message processing
		msg = w.convertMessage(v)
		if msg != nil {
			verboseLogf("WhatsApp: Converted message successfully, ID: %s, Body: %s, Attachments: %s\n", msg.ProtocolMsgID, msg.Body, msg.Attachments)
			// Check if message has media but no attachments
			if msg.Attachments == "" && (v.Message.GetImageMessage() != nil || v.Message.GetVideoMessage() != nil || v.Message.GetAudioMessage() != nil || v.Message.GetDocumentMessage() != nil || v.Message.GetStickerMessage() != nil) {
				fmt.Printf("WhatsApp: WARNING - Message %s has media but no attachments were extracted! Chat: %s, Sender: %s\n", msg.ProtocolMsgID, v.Info.Chat.String(), v.Info.Sender.String())
			}
			if err := w.appendMessageToConversation(msg); err != nil {
				w.log("WhatsApp: Failed to persist live message %s in %s: %v\n", msg.ProtocolMsgID, msg.ProtocolConvID, err)
				break
			}
			if msg.QuotedMessageID != nil && *msg.QuotedMessageID != "" && msg.QuotedSenderID != nil && *msg.QuotedSenderID != "" {
				go w.requestMissingQuotedMessage(msg.ProtocolConvID, *msg.QuotedMessageID, *msg.QuotedSenderID)
			}

			// Update last sync timestamp when receiving a new message
			w.saveLastSyncTimestamp(msg.Timestamp)

			// A persisted live message must reach the application listener so its
			// last-message caches are invalidated. Dropping this event when a history
			// burst fills the queue leaves the conversation body current but its
			// sidebar snippet stale indefinitely.
			select {
			case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *msg}:
				verboseLogf("WhatsApp: MessageEvent emitted successfully for message %s\n", msg.ProtocolMsgID)
			case <-w.ctx.Done():
				return
			}
			select {
			case w.eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "message_received"}:
				fmt.Printf("WhatsApp: ContactStatusEvent emitted successfully\n")
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit ContactStatusEvent (channel full)\n")
			}
		} else {
			fmt.Printf("WhatsApp: WARNING - convertMessage returned nil for message from %s in chat %s\n", v.Info.Sender.String(), v.Info.Chat.String())
		}
	case *events.ChatPresence:
		// Handle chat presence updates (typing indicators)
		chatJID := v.MessageSource.Chat
		senderJID := v.MessageSource.Sender

		verboseLogf("WhatsApp: Received ChatPresence event - Chat: %s (server: %s), Sender: %s (server: %s), State: %s\n",
			chatJID.String(),
			chatJID.Server,
			senderJID.String(),
			senderJID.Server,
			v.State)

		// Determine the real conversation ID
		conversationID := chatJID.String()
		userID := w.NormalizeParticipantID(senderJID.String())

		// For 1-on-1 chats, the Chat field in ChatPresence can be a LID
		// In that case, the actual conversation ID should be the phone number JID of the other person
		// We need to check if we have this conversation in our database and use its actual JID
		if chatJID.Server == "lid" {
			fmt.Printf("WhatsApp: Chat is a LID, need to resolve to actual conversation ID\n")

			// Strategy 1: Check the memory cache (fastest)
			w.lidToJIDMu.RLock()
			cached, found := w.lidToJIDMap[chatJID.String()]
			w.lidToJIDMu.RUnlock()

			if found {
				conversationID = cached
				fmt.Printf("WhatsApp: Resolved LID %s to conversation ID %s from cache\n", chatJID.String(), conversationID)
			} else {
				// Strategy 2: Check the database (persistent storage)
				if db.DB != nil {
					var mapping models.LIDMapping
					if err := db.DB.Where("lid = ? AND protocol = ?", chatJID.String(), "whatsapp").First(&mapping).Error; err == nil {
						if parsed, parseErr := types.ParseJID(mapping.JID); parseErr == nil && !parsed.IsEmpty() {
							conversationID = parsed.ToNonAD().String()
						}
						fmt.Printf("WhatsApp: Resolved LID %s to conversation ID %s from database\n", chatJID.String(), conversationID)

						if conversationID != chatJID.String() {
							w.lidToJIDMu.Lock()
							w.lidToJIDMap[chatJID.String()] = conversationID
							w.lidToJIDMu.Unlock()
						}
					} else {
						fmt.Printf("WhatsApp: LID %s not found in database: %v\n", chatJID.String(), err)
					}
				}

				// Strategy 3: Try other resolution methods if still not found
				if conversationID == chatJID.String() {
					// Try to get contact info from WhatsApp for this LID
					// The LID should be resolvable through the WhatsApp client
					if w.client != nil && w.client.Store != nil {
						// Try to find this contact in the store
						contactInfo, err := w.client.Store.Contacts.GetContact(w.ctx, chatJID)
						if err == nil && contactInfo.Found {
							fmt.Printf("WhatsApp: Found contact info for LID %s: FullName=%s, PushName=%s\n",
								chatJID.String(), contactInfo.FullName, contactInfo.PushName)
						} else {
							fmt.Printf("WhatsApp: Could not find contact info for LID %s (error: %v)\n", chatJID.String(), err)
						}
					}

					// Try using the sender's JID as it's likely the contact's actual JID
					if senderJID.Server == types.DefaultUserServer {
						conversationID = senderJID.String()
						fmt.Printf("WhatsApp: Using sender JID %s as conversation ID for LID %s\n", conversationID, chatJID.String())

						// Save this mapping for future use
						if err := w.saveLIDMapping(chatJID.String(), conversationID); err != nil {
							fmt.Printf("WhatsApp: Warning - Failed to save LID mapping: %v\n", err)
						}
					} else if senderJID.Server == "lid" {
						// There is no reliable association between two unknown LIDs and a
						// phone-number chat in this event. Guessing from the most recently
						// active conversation can show one contact as typing in another.
						// Wait for an authoritative mapping from message/group metadata.
						fmt.Printf("WhatsApp: Skipping typing event with unresolved chat and sender LIDs (%s, %s)\n", chatJID.String(), senderJID.String())
						return

						// Both Chat and Sender are LIDs - this is tricky
						// WhatsApp normalizes sender_lid in the XML to standard JID in MessageInfo
						// but ChatPresence still uses LIDs for both fields

						// Strategy: Search recent messages to find a conversation that might match this LID
						// We'll look for recent messages from any contact and try to match
						fmt.Printf("WhatsApp: Both Chat and Sender are LIDs (%s, %s) - attempting smart resolution\n",
							chatJID.String(), senderJID.String())

						if db.DB != nil {
							// Get the most recent message from ANY conversation to see active chats
							// We're looking for 1-on-1 conversations (not groups)
							var recentMessages []models.Message
							if err := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("is_from_me = ? AND protocol_conv_id LIKE ?", false, "%@s.whatsapp.net").
								Order("timestamp DESC").
								Limit(10).
								Find(&recentMessages).Error; err == nil && len(recentMessages) > 0 {

								fmt.Printf("WhatsApp: Found %d recent incoming messages, checking for potential match\n", len(recentMessages))

								// Look for a conversation that has recent activity
								for _, msg := range recentMessages {
									// This is a candidate - the LID might be for this conversation
									fmt.Printf("WhatsApp: Candidate conversation: %s (last message: %v)\n",
										msg.ProtocolConvID, msg.Timestamp)

									// For now, try the most recent one as it's likely the active conversation
									// where typing is happening
									if msg.ProtocolConvID != "" && !strings.HasSuffix(msg.ProtocolConvID, "@lid") {
										conversationID = msg.ProtocolConvID
										fmt.Printf("WhatsApp: Tentatively mapping LID %s to most recent conversation %s\n",
											chatJID.String(), conversationID)

										// Save this mapping (it might be wrong, but we'll update it if needed)
										if err := w.saveLIDMapping(chatJID.String(), conversationID); err != nil {
											fmt.Printf("WhatsApp: Warning - Failed to save tentative LID mapping: %v\n", err)
										} else {
											fmt.Printf("WhatsApp: Saved tentative LID mapping based on recent activity\n")
										}
										break
									}
								}
							}
						}
					}

					// Last resort: skip this typing event if we still can't resolve it
					if conversationID == chatJID.String() {
						fmt.Printf("WhatsApp: WARNING - Could not resolve LID %s to any JID. Skipping typing event.\n", chatJID.String())
						fmt.Printf("WhatsApp: TIP - Send or receive a message in this conversation to create the LID mapping\n")
						return
					}
				}
			}
		}

		// ChatPresence events contain typing indicator information
		// State can be "composing" (typing) or "paused" (stopped typing)

		// Get the display name of the user who is typing
		// For groups, we need the name of the participant who is typing, not the group name
		var userName string
		conversationJID, err := types.ParseJID(conversationID)
		if err == nil && conversationJID.Server == types.GroupServer {
			// This is a group conversation - get the name of the participant who is typing
			userJID, err := types.ParseJID(userID)
			if err == nil {
				userName = w.lookupSenderNameInGroup(userJID, conversationJID)
				fmt.Printf("WhatsApp: Resolved participant name for group %s: %s (user: %s)\n", conversationID, userName, userID)
			} else {
				fmt.Printf("WhatsApp: Failed to parse userID %s as JID: %v\n", userID, err)
				userName = userID
			}
		} else {
			// This is a 1-on-1 conversation - get the name of the contact
			userName, err = w.GetContactName(conversationID)
			if err != nil {
				fmt.Printf("WhatsApp: Failed to get contact name for %s: %v, using fallback\n", conversationID, err)
				// Fallback to the conversation ID if we can't get the name
				userName = conversationID
			}
			fmt.Printf("WhatsApp: Resolved contact name for %s: %s\n", conversationID, userName)
		}

		if v.State == types.ChatPresenceComposing {
			// User started typing
			fmt.Printf("WhatsApp: User %s (%s) started typing in conversation %s\n", userName, userID, conversationID)

			// If user is typing, they are online - emit a presence event
			// This ensures we show online status even if we haven't subscribed to their presence
			select {
			case w.eventChan <- core.PresenceEvent{InstanceID: w.getInstanceId(),
				UserID:   userID,
				IsOnline: true,
				LastSeen: 0,
			}:
				fmt.Printf("WhatsApp: PresenceEvent (online) emitted for typing user %s\n", userID)
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit PresenceEvent for typing user\n")
			}

			// Also emit for the conversation ID if it's different (for LID resolution)
			if conversationID != userID {
				select {
				case w.eventChan <- core.PresenceEvent{InstanceID: w.getInstanceId(),
					UserID:   conversationID,
					IsOnline: true,
					LastSeen: 0,
				}:
					fmt.Printf("WhatsApp: PresenceEvent (online) emitted for conversation %s\n", conversationID)
				default:
				}
			}

			select {
			case w.eventChan <- core.TypingEvent{InstanceID: w.getInstanceId(),
				ConversationID: core.BuildConvID(w.getInstanceId(), conversationID),
				UserID:         userID,
				UserName:       userName,
				IsTyping:       true,
			}:
				fmt.Printf("WhatsApp: TypingEvent (started) emitted successfully\n")
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit TypingEvent (channel full)\n")
			}
		} else if v.State == types.ChatPresencePaused {
			// User stopped typing
			fmt.Printf("WhatsApp: User %s (%s) stopped typing in conversation %s\n", userName, userID, conversationID)
			select {
			case w.eventChan <- core.TypingEvent{InstanceID: w.getInstanceId(),
				ConversationID: core.BuildConvID(w.getInstanceId(), conversationID),
				UserID:         userID,
				UserName:       userName,
				IsTyping:       false,
			}:
				fmt.Printf("WhatsApp: TypingEvent (stopped) emitted successfully\n")
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit TypingEvent (channel full)\n")
			}
		}
	case *events.Presence:
		// Handle presence updates (online/offline status)
		userID := v.From.String()
		isOnline := !v.Unavailable
		var lastSeen int64
		if !v.LastSeen.IsZero() {
			lastSeen = v.LastSeen.Unix()
		}

		verboseLogf("WhatsApp: Presence update: %s is %s (LastSeen: %v)\n",
			userID,
			map[bool]string{true: "online", false: "offline"}[isOnline],
			v.LastSeen)

		// Emit PresenceEvent to frontend for the original userID (might be LID)
		select {
		case w.eventChan <- core.PresenceEvent{InstanceID: w.getInstanceId(),
			UserID:   userID,
			IsOnline: isOnline,
			LastSeen: lastSeen,
		}:
			verboseLogf("WhatsApp: PresenceEvent emitted for %s\n", userID)
		default:
			fmt.Printf("WhatsApp: WARNING - Failed to emit PresenceEvent (channel full)\n")
		}

		// If this is a LID, also emit for the resolved JID
		if strings.HasSuffix(userID, "@lid") {
			// Try to resolve LID to JID
			w.lidToJIDMu.RLock()
			resolvedJID, found := w.lidToJIDMap[userID]
			w.lidToJIDMu.RUnlock()

			if found && resolvedJID != userID {
				// Emit presence event for the resolved JID as well
				select {
				case w.eventChan <- core.PresenceEvent{InstanceID: w.getInstanceId(),
					UserID:   resolvedJID,
					IsOnline: isOnline,
					LastSeen: lastSeen,
				}:
					verboseLogf("WhatsApp: PresenceEvent emitted for resolved JID %s\n", resolvedJID)
				default:
					fmt.Printf("WhatsApp: WARNING - Failed to emit PresenceEvent for resolved JID (channel full)\n")
				}
			} else {
				verboseLogf("WhatsApp: LID %s not found in mapping, only emitting for LID\n", userID)
			}
		}
	case *events.QR:
		// QR code event - this is handled by the QR channel
		// No need to log here as it's already handled by the QR channel goroutine
	case *events.Connected:
		fmt.Println("WhatsApp: Connected event received - client is now fully connected")
		// Check if we're logged in now
		if w.client != nil && w.client.Store.ID != nil {
			fmt.Printf("WhatsApp: Successfully logged in as %s\n", w.client.Store.ID)

			// IMPORTANT: Mark client as available to receive typing indicators
			// Without this, WhatsApp will not send ChatPresence events (typing notifications)
			// Reference: https://github.com/tulir/whatsmeow/discussions/681
			err := w.client.SendPresence(w.ctx, types.PresenceAvailable)
			if err != nil {
				fmt.Printf("WhatsApp: Warning - Failed to send presence available: %v\n", err)
			} else {
				fmt.Println("WhatsApp: Marked self as available - will now receive typing indicators and presence updates")
			}

			// Subscribe to presence updates for DM contacts
			// This allows us to receive online/offline status updates
			go w.subscribeToContactPresence()

			// Build LID mappings from existing conversations
			// This allows typing indicators to work immediately on existing chats
			go w.buildLIDMappingsFromConversations()

			// Older Loom versions persisted unsupported payloads as empty rows. Now
			// that the linked device is connected, proactively ask WhatsApp for the
			// affected recent history so the current converter can enrich those
			// rows (notably poll creations and votes).
			go w.requestRecentLegacyMessageBackfills()

			// Note: Device name is set during initial pairing via QR code
			// To change the name to "loom", you need to unpair and re-pair the device
			// The name will appear as "loom" after re-pairing
			fmt.Println("WhatsApp: Ready to receive messages and conversations")
			// Emit sync status event - connection successful, starting sync
			// Don't emit completed here - wait for OfflineSyncCompleted which is the final event
			w.emitSyncStatus(core.SyncStatusFetchingContacts, "Connected, synchronizing...", -1)

			// Fallback only if OfflineSyncCompleted never arrives. A new reconnect
			// replaces the previous timer and the real completion cancels it.
			w.scheduleSyncFallback()
		}
	case *events.Disconnected:
		w.cancelSyncFallback()
		fmt.Printf("WhatsApp: Disconnected event received\n")
	case *events.LoggedOut:
		fmt.Println("WhatsApp: Logged out event received")
		w.cancelSyncFallback()
		w.emitSyncStatus(core.SyncStatusNeedsReauth, "WhatsApp session ended. Please link your account again in the provider settings.", -1)
	case *events.StreamError:
		fmt.Printf("WhatsApp: Stream error: %v\n", v)
	case *events.Receipt:
		// Handle read receipts (message read confirmations)
		// Convert to ReceiptEvent and emit
		if len(v.MessageIDs) == 0 {
			fmt.Printf("WhatsApp: Receipt event has no message IDs, skipping.\n")
			break
		}
		var receiptType core.ReceiptType
		switch v.Type {
		case types.ReceiptTypeRead, types.ReceiptTypePlayed:
			receiptType = core.ReceiptTypeRead
		case types.ReceiptTypeReadSelf, types.ReceiptTypePlayedSelf:
			// Current user read these messages on another device — mark locally without
			// looping a receipt back to the server.
			receiptType = core.ReceiptTypeSelfRead
		case types.ReceiptTypeDelivered:
			receiptType = core.ReceiptTypeDelivery
		default:
			// "sender" comes from one of our own linked devices, while retry/error
			// receipts do not confirm delivery to the remote recipient.
			fmt.Printf("WhatsApp: Ignoring non-recipient receipt type %s for messages %v\n", v.Type, v.MessageIDs)
			break
		}
		if receiptType == "" {
			break
		}
		fmt.Printf("WhatsApp: Processing receipt event for chat %s, type: %s, message IDs: %v\n", v.Chat.String(), receiptType, v.MessageIDs)
		// Emit a ReceiptEvent for each message ID
		for _, msgID := range v.MessageIDs {
			userID := v.Sender.ToNonAD().String()
			if userID == "" {
				// In a direct chat the chat JID is the remote participant.
				userID = v.Chat.ToNonAD().String()
			} else {
				userID = w.canonicalReactionUserID(userID)
			}
			select {
			case w.eventChan <- core.ReceiptEvent{InstanceID: w.getInstanceId(),
				ConversationID: core.BuildConvID(w.getInstanceId(), v.Chat.String()),
				MessageID:      msgID,
				ReceiptType:    receiptType,
				UserID:         userID,
				Timestamp:      v.Timestamp.Unix(),
			}:
				fmt.Printf("WhatsApp: ReceiptEvent emitted successfully for message %s\n", msgID)
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit ReceiptEvent for message %s (channel full)\n", msgID)
			}
		}
	case *events.HistorySync:
		// History sync contains conversations and messages
		fmt.Println("WhatsApp: History sync received - conversations are being synced")
		w.emitSyncStatus(core.SyncStatusFetchingHistory, "Processing message history...", -1)

		// Cache conversations from the history sync data so we can display them immediately
		// IMPORTANT: We only cache conversations, not messages (like Slack)
		// Messages will be loaded on-demand when user selects a conversation or when a new message arrives
		if v != nil && v.Data != nil {
			w.log("WhatsApp: HistorySync type=%s conversations=%d callLogs=%d\n", v.Data.GetSyncType(), len(v.Data.GetConversations()), len(v.Data.GetCallLogRecords()))
			w.cacheConversationsFromHistory(v.Data)
			// Process history messages to populate previews and cache
			persistedHistory := w.cacheMessagesFromHistory(v.Data)
			// Call summaries are separate from regular history messages. In particular,
			// this is the only payload that contains the real start time, outcome and
			// duration for calls that happened while Loom was offline.
			w.processCallLogRecords(v.Data)

			// A failed batch must leave the old watermark in place so the next
			// startup retries the same interval instead of cementing a hole.
			if persistedHistory {
				w.saveLastSyncTimestamp(time.Now())
			}
		}

		// Message conversion and persistence above can dominate a large resync. Only
		// advertise contact synchronization after that work has actually completed.
		w.emitSyncStatus(core.SyncStatusFetchingContacts, "Fetching conversations...", -1)
		// OfflineSyncCompleted is not guaranteed to be the last event: full imports
		// can deliver another HistorySync afterwards. Rearm the quiet-period fallback
		// so a late chunk cannot leave the UI permanently in an active state.
		w.scheduleSyncFallback()
		// Trigger a contact refresh after history sync
		// Use a goroutine to delay the refresh slightly to allow whatsmeow to process the sync
		go func() {
			time.Sleep(2 * time.Second) // Wait a bit for sync to complete
			// Check if provider is still active before sending event
			w.mu.RLock()
			disconnected := w.disconnected
			eventChan := w.eventChan
			ctx := w.ctx
			w.mu.RUnlock()

			if disconnected || eventChan == nil || ctx == nil {
				fmt.Printf("WhatsApp: Skipping contact refresh event - provider disconnected or channel closed\n")
				return
			}

			select {
			case <-ctx.Done():
				// Provider was cancelled/disconnected
				fmt.Printf("WhatsApp: Skipping contact refresh event - context cancelled\n")
				return
			case eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "sync_complete"}:
				// Event sent successfully
			default:
				// Channel full, skip
			}
		}()
	case *events.AppState:
		// Incremental call history is delivered through App State Sync on normal
		// reconnects. HistorySync.callLogRecords is primarily used for full history
		// syncs, so handling only that path loses calls made while Loom was offline.
		if v != nil && v.SyncActionValue != nil {
			if action := v.GetCallLogAction(); action != nil {
				if record := action.GetCallLogRecord(); record != nil {
					w.callLogRecordsSeen.Add(1)
					history := &waHistorySync.HistorySync{}
					history.CallLogRecords = append(history.CallLogRecords, record)
					w.processCallLogRecords(history)
				}
			}
		}
	case *events.AppStateSyncComplete:
		// App state sync completed - contacts and conversations are now available
		fmt.Printf("WhatsApp: App state sync completed for collection: %s\n", v.Name)
		// After app state sync, conversations should be available
		// Emit sync status event - app state sync completed, now fetching contacts
		// Don't emit completed here - wait for OfflineSyncCompleted which is the final event
		w.emitSyncStatus(core.SyncStatusFetchingContacts, "Fetching conversations...", -1)
		w.scheduleSyncFallback()
		go func() {
			// Check if provider is still active before sending event
			w.mu.RLock()
			disconnected := w.disconnected
			eventChan := w.eventChan
			ctx := w.ctx
			w.mu.RUnlock()

			if disconnected || eventChan == nil || ctx == nil {
				fmt.Printf("WhatsApp: Skipping contact refresh event - provider disconnected or channel closed\n")
				return
			}

			select {
			case <-ctx.Done():
				// Provider was cancelled/disconnected
				fmt.Printf("WhatsApp: Skipping contact refresh event - context cancelled\n")
				return
			case eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "sync_complete"}:
				// Event sent successfully
			default:
				// Channel full, skip
			}
		}()
	case *events.Star:
		if db.DB == nil || v.Action == nil {
			return
		}
		convID := core.BuildConvID(w.getInstanceId(), v.ChatJID.String())
		if !v.Action.GetStarred() {
			db.DB.Where("provider_instance_id = ? AND protocol_msg_id = ?", w.getInstanceId(), v.MessageID).Delete(&models.MessagePin{})
			return
		}
		pin := models.MessagePin{
			ProviderInstanceID: w.getInstanceId(), ProtocolConvID: convID,
			ProtocolMsgID: v.MessageID, SenderID: w.NormalizeParticipantID(v.SenderJID.String()), MessageIsFromMe: v.IsFromMe,
			Scope: models.MessagePinScopePersonal, Resolution: models.MessagePinResolutionUnresolved,
			PinnedAt: &v.Timestamp,
		}
		var message models.Message
		if db.DB.Where("protocol_conv_id = ? AND protocol_msg_id = ?", convID, v.MessageID).First(&message).Error == nil {
			pin.MessageTimestamp, pin.Resolution = &message.Timestamp, models.MessagePinResolutionResolved
		}
		db.DB.Where("provider_instance_id = ? AND protocol_msg_id = ?", pin.ProviderInstanceID, pin.ProtocolMsgID).Assign(pin).FirstOrCreate(&pin)
	case *events.Mute:
		if v.Action == nil {
			return
		}
		conversationID := core.BuildConvID(w.getInstanceId(), v.JID.String())
		select {
		case w.eventChan <- core.ConversationMuteStatusEvent{
			InstanceID:     w.getInstanceId(),
			ConversationID: conversationID,
			Muted:          v.Action.GetMuted(),
		}:
		default:
		}
	case *events.OfflineSyncCompleted:
		w.cancelSyncFallback()
		// Offline sync completed - all data is now synced
		// This is the FINAL sync event - emit completed status here
		fmt.Println("WhatsApp: Offline sync completed - conversations should now be available")
		go w.syncOfflineCallLogs()

		// Wait a bit for the store to be fully populated, then fetch contacts and emit final completed
		go func() {
			time.Sleep(2 * time.Second) // Wait for store to be fully populated

			// HistorySync may report the unread cursor that was current before an
			// action performed from another linked client. Re-run the persisted
			// own-activity reconciliation at the end of offline sync, after both
			// history storage and the renderer event subscription are ready.
			startedAt := time.Now()
			fmt.Printf("WhatsApp: Final sync reconciliation starting\n")
			w.lookbackSync()
			fmt.Printf("WhatsApp: Final sync lookback completed in %s; refreshing contacts\n", time.Since(startedAt))

			contacts, err := w.GetContacts()
			if err != nil {
				fmt.Printf("WhatsApp: Failed to fetch contacts after offline sync: %v\n", err)
				fmt.Printf("WhatsApp: Emitting error sync status event\n")
				w.emitSyncStatus(core.SyncStatusError, fmt.Sprintf("Failed to refresh conversations: %v", err), -1)
			} else {
				w.cancelSyncFallback()
				fmt.Printf("WhatsApp: Fetched %d conversations after offline sync\n", len(contacts))
				// This is the final completed event - sync is fully done
				fmt.Printf("WhatsApp: Emitting completed sync status event with %d conversations\n", len(contacts))
				w.emitSyncStatus(core.SyncStatusCompleted, fmt.Sprintf("Sync completed - %d conversations available", len(contacts)), 100)
				fmt.Printf("WhatsApp: Completed sync status event emitted\n")
			}
			// Emit a contact refresh event
			select {
			case w.eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "sync_complete"}:
			default:
			}
		}()
	case *events.CallOffer:
		w.log("WhatsApp: CallOffer call=%s eventTime=%s\n", v.CallID, v.Timestamp.Format(time.RFC3339Nano))
		// Handle incoming call offer
		fmt.Printf("WhatsApp: Received CallOffer event - CallCreator: %s (server: %s), CallID: %s\n",
			v.CallCreator.String(), v.CallCreator.Server, v.CallID)

		// CallID is NOT the conversation ID - it's a unique call identifier
		// The conversation ID should be the CallCreator (the person calling us)
		callCreatorJID := v.CallCreator
		callID := v.CallID // Keep CallID for message ID generation

		// Resolve CallCreator LID to JID if needed (this is the actual conversation ID)
		// Use the unified resolveContactID function
		callCreatorJIDStr := callCreatorJID.String()
		resolvedID, err := w.resolveContactID(callCreatorJIDStr)
		if err != nil {
			fmt.Printf("WhatsApp: WARNING - Could not resolve CallCreator LID %s to JID: %v\n", callCreatorJIDStr, err)
			fmt.Printf("WhatsApp: TIP - Send or receive a message in this conversation to create the LID mapping\n")
			// Don't skip - try to create the message anyway, it will be resolved later
			resolvedID = callCreatorJIDStr
		} else {
			// Store the mapping if it was a LID
			if callCreatorJIDStr != resolvedID {
				w.storeContactMapping(callCreatorJIDStr, resolvedID)
			}
		}

		// Parse resolved ID back to JID
		var parseErr error
		callCreatorJID, parseErr = types.ParseJID(resolvedID)
		if parseErr != nil {
			fmt.Printf("WhatsApp: Failed to parse resolved CallCreator JID %s: %v\n", resolvedID, parseErr)
			return
		}

		// Group call offers carry both the creator and the group. Keep the creator
		// as the sender, but attach the call message to the group conversation.
		// Otherwise the group call incorrectly appears as a direct call from the
		// person who started it.
		conversationJID := resolvedID
		if !v.GroupJID.IsEmpty() {
			conversationJID = v.GroupJID.String()
		}
		convID := core.BuildConvID(w.getInstanceId(), conversationJID)

		fmt.Printf("WhatsApp: Using conversation ID %s (creator %s, group %s) for call %s\n",
			convID, v.CallCreator.String(), v.GroupJID.String(), callID)

		// Determine if it's a group call
		isGroup := !v.GroupJID.IsEmpty() || strings.Contains(conversationJID, "@g.us")

		// Determine call type based on call offer
		// CallOffer is an incoming call (ringing), not a missed call yet
		// The actual call type will be determined later from CallTerminate
		callType := "incoming_call"
		if isGroup {
			callType = "incoming_group_call"
		}

		// Queued offers may be delivered when Loom reconnects. Keep WhatsApp's event
		// time so an offline call is not displayed at the reconnection time.
		callTimestamp := v.Timestamp
		if callTimestamp.IsZero() {
			callTimestamp = time.Now()
		}
		callMsgID := fmt.Sprintf("call_%s_%d", callID, callTimestamp.Unix())

		// Use resolved CallCreator JID for sender ID
		senderID := callCreatorJID.String()
		if callCreatorJID.Server == "lid" {
			// If still a LID, use original
			senderID = v.CallCreator.String()
		}

		callMessage := &models.Message{
			ProtocolConvID: convID,
			ProtocolMsgID:  callMsgID,
			SenderID:       senderID,
			SenderName:     "", // Will be filled from contact info if available
			Body:           "", // Call messages don't have body text
			Timestamp:      callTimestamp,
			IsFromMe:       false, // Incoming call
			CallType:       callType,
			CallIsVideo:    false, // Will be updated from call logs if available
		}

		// Try to get sender name using centralized function (handles LID resolution, etc.)
		if callCreatorJID.Server != "lid" {
			callMessage.SenderName = w.lookupDisplayName(callCreatorJID, "")
		}

		// If we still don't have a name, try using GetContactName helper
		if callMessage.SenderName == "" && senderID != "" {
			if name, err := w.GetContactName(senderID); err == nil && name != "" {
				callMessage.SenderName = name
			}
		}

		// Track active call in memory
		w.activeCallsMu.Lock()
		w.activeCalls[callID] = &activeCallInfo{
			CallID:      callID,
			StartTime:   callTimestamp,
			IsAccepted:  false,
			IsRejected:  false,
			IsOutgoing:  false,
			IsGroup:     isGroup,
			GroupJID:    v.GroupJID.String(),
			CreatorJID:  callCreatorJID.String(),
			CallMessage: callMessage,
		}
		w.activeCallsMu.Unlock()

		// Store the message
		fmt.Printf("WhatsApp: [CALL MSG] CallOffer - Storing call message: ProtocolMsgID=%s, ProtocolConvID=%s, CallType=%s\n",
			callMessage.ProtocolMsgID, callMessage.ProtocolConvID, callMessage.CallType)
		w.appendMessageToConversation(callMessage)

		// Emit as a message event so it appears in the conversation
		select {
		case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *callMessage}:
			fmt.Printf("WhatsApp: [CALL MSG] CallOffer message event emitted successfully for call %s in conversation %s\n", callID, convID)
		default:
			fmt.Printf("WhatsApp: [CALL MSG] WARNING - Failed to emit CallOffer message event (channel full) for call %s\n", callID)
		}

		// Also emit a contact refresh to update the conversation list
		select {
		case w.eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "call_received"}:
			fmt.Printf("WhatsApp: ContactStatusEvent emitted for call\n")
		default:
		}
	case *events.CallPreAccept:
		w.log("WhatsApp: CallPreAccept call=%s eventTime=%s\n", v.CallID, v.Timestamp.Format(time.RFC3339Nano))
		// On some companion devices this is the earliest reliable indication that
		// media setup has begun. Preserve it so a late/replayed CallAccept cannot
		// collapse a real call to zero seconds.
		w.markCallAccepted(v.CallID, v.Timestamp, time.Now())
	case *events.CallTransport:
		w.log("WhatsApp: CallTransport call=%s eventTime=%s\n", v.CallID, v.Timestamp.Format(time.RFC3339Nano))
		// Transport may precede CallAccept, especially when the call is answered on
		// another linked device. Keep the earliest connected timestamp observed.
		w.markCallAccepted(v.CallID, v.Timestamp, time.Now())
	case *events.CallAccept:
		w.log("WhatsApp: CallAccept call=%s eventTime=%s\n", v.CallID, v.Timestamp.Format(time.RFC3339Nano))
		fmt.Printf("WhatsApp: Received CallAccept event - CallCreator: %s (server: %s), CallID: %s\n",
			v.CallCreator.String(), v.CallCreator.Server, v.CallID)

		callID := v.CallID
		acceptObservedTime := time.Now()
		acceptTime := acceptObservedTime
		if !v.Timestamp.IsZero() {
			acceptTime = v.Timestamp
		}

		w.markCallAccepted(callID, acceptTime, acceptObservedTime)

		// Update call message in database if exists
		callCreatorJIDStr := v.CallCreator.String()
		resolvedID, err := w.resolveContactID(callCreatorJIDStr)
		if err != nil {
			resolvedID = callCreatorJIDStr
		}
		conversationJID := resolvedID
		if !v.GroupJID.IsEmpty() {
			conversationJID = v.GroupJID.String()
		}
		convID := core.BuildConvID(w.getInstanceId(), conversationJID)

		if db.DB != nil {
			var dbMsg models.Message
			if err := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("protocol_msg_id LIKE ? AND protocol_conv_id = ?", fmt.Sprintf("call_%s%%", callID), convID).First(&dbMsg).Error; err == nil {
				dbMsg.CallOutcome = "CONNECTED"
				if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
					return tx.Save(&dbMsg).Error
				}); err == nil {
					w.mu.Lock()
					if msgs, ok := w.conversationMessages[convID]; ok {
						for i := range msgs {
							if msgs[i].ProtocolMsgID == dbMsg.ProtocolMsgID {
								msgs[i] = dbMsg
								break
							}
						}
					}
					w.mu.Unlock()

					select {
					case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: dbMsg}:
						fmt.Printf("WhatsApp: [CALL MSG] CallAccept updated message event emitted for call %s\n", callID)
					default:
					}
				}
			}
		}
	case *events.CallReject:
		fmt.Printf("WhatsApp: Received CallReject event - CallID: %s\n", v.CallID)
		w.activeCallsMu.Lock()
		if info, exists := w.activeCalls[v.CallID]; exists {
			info.IsRejected = true
		}
		w.activeCallsMu.Unlock()
	case *events.CallTerminate:
		w.log("WhatsApp: CallTerminate call=%s eventTime=%s reason=%s\n", v.CallID, v.Timestamp.Format(time.RFC3339Nano), v.Reason)
		// Handle call termination - received for both incoming calls that end and,
		// sometimes, outgoing calls when the callee rejects or the call times out.
		fmt.Printf("WhatsApp: Received CallTerminate event - CallCreator: %s (server: %s), From: %s, CallID: %s\n",
			v.CallCreator.String(), v.CallCreator.Server, v.From.String(), v.CallID)

		callID := v.CallID

		// Determine if this is an outgoing call: we are the CallCreator.
		isOutgoing := false
		if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
			isOutgoing = v.CallCreator.User == w.client.Store.ID.User
		}
		fmt.Printf("WhatsApp: CallTerminate isOutgoing=%v\n", isOutgoing)

		// Pick the raw JID that identifies the conversation:
		//  - outgoing call → the person/group we called (v.From or v.GroupJID)
		//  - incoming call → the person who called us (v.CallCreator)
		var rawConvJIDStr string
		if !v.GroupJID.IsEmpty() {
			rawConvJIDStr = v.GroupJID.String()
		} else if isOutgoing {
			rawConvJIDStr = v.From.String()
		} else {
			rawConvJIDStr = v.CallCreator.String()
		}

		// Resolve LID → JID if needed
		resolvedID, err := w.resolveContactID(rawConvJIDStr)
		if err != nil {
			fmt.Printf("WhatsApp: WARNING - Could not resolve LID %s to JID: %v\n", rawConvJIDStr, err)
			resolvedID = rawConvJIDStr
		} else if rawConvJIDStr != resolvedID {
			w.storeContactMapping(rawConvJIDStr, resolvedID)
		}

		if _, parseErr := types.ParseJID(resolvedID); parseErr != nil {
			fmt.Printf("WhatsApp: Failed to parse resolved JID %s: %v\n", resolvedID, parseErr)
			return
		}

		convID := core.BuildConvID(w.getInstanceId(), resolvedID)
		fmt.Printf("WhatsApp: Using conversation ID %s for call %s (outgoing=%v)\n", convID, callID, isOutgoing)

		isGroup := !v.GroupJID.IsEmpty() || strings.Contains(resolvedID, "@g.us")

		// Try to find existing call message created by CallOffer (incoming) or a prior outgoing record.
		var existingCallMessage *models.Message
		if db.DB != nil {
			var dbMsg models.Message
			if err := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("protocol_msg_id LIKE ? AND protocol_conv_id = ?", fmt.Sprintf("call_%s%%", callID), convID).First(&dbMsg).Error; err == nil {
				existingCallMessage = &dbMsg
				fmt.Printf("WhatsApp: Found existing call message for call %s, will update it\n", callID)
			} else {
				// Fallback: search by call ID only — handles LID→JID conv ID mismatch
				allTypes := []string{"incoming_call", "incoming_group_call", "outgoing_voice", "outgoing_group_voice"}
				if err2 := db.ForProvider(db.DB, w.getInstanceId()).Messages().Where("protocol_msg_id LIKE ? AND call_type IN ?",
					fmt.Sprintf("call_%s%%", callID), allTypes).First(&dbMsg).Error; err2 == nil {
					existingCallMessage = &dbMsg
					fmt.Printf("WhatsApp: Found existing call message for call %s via fallback (conv mismatch: stored=%s resolved=%s)\n", callID, dbMsg.ProtocolConvID, convID)
				}
			}
		}

		// Also check in-memory cache
		if existingCallMessage == nil {
			w.mu.RLock()
			if msgs, ok := w.conversationMessages[convID]; ok {
				for i := range msgs {
					if strings.HasPrefix(msgs[i].ProtocolMsgID, fmt.Sprintf("call_%s", callID)) {
						existingCallMessage = &msgs[i]
						fmt.Printf("WhatsApp: Found existing call message in cache for call %s\n", callID)
						break
					}
				}
			}
			w.mu.RUnlock()
		}

		terminateObservedTime := time.Now()
		callTimestamp := terminateObservedTime
		if !v.Timestamp.IsZero() {
			callTimestamp = v.Timestamp
		}

		w.activeCallsMu.Lock()
		activeInfo, wasActive := w.activeCalls[callID]
		delete(w.activeCalls, callID)
		w.activeCallsMu.Unlock()

		var isAccepted bool
		var isRejected bool
		var durationSecs *int32
		if v.Reason == "accepted_elsewhere" {
			// This ends ringing on this companion, not the conversation on the
			// answering device. Neither server nor observed timing measures its
			// duration; only a later call-log summary can supply that information.
			// The reason itself proves acceptance even without a CallAccept event.
			isAccepted = true
			if existingCallMessage != nil {
				durationSecs = existingCallMessage.CallDurationSecs
			}
		} else if wasActive {
			isAccepted = activeInfo.IsAccepted
			isRejected = activeInfo.IsRejected
			if isAccepted {
				durationSecs = completedCallDuration(activeInfo, callTimestamp, terminateObservedTime)
			}
		} else if existingCallMessage != nil && existingCallMessage.CallOutcome == "CONNECTED" {
			isAccepted = true
			if existingCallMessage.CallDurationSecs != nil {
				durationSecs = existingCallMessage.CallDurationSecs
			}
		}

		durationLabel := "unknown"
		if durationSecs != nil {
			durationLabel = fmt.Sprintf("%ds", *durationSecs)
		}
		w.log("WhatsApp: CallTerminate summary call=%s tracked=%v accepted=%v rejected=%v duration=%s\n",
			callID, wasActive, isAccepted, isRejected, durationLabel)
		if wasActive {
			w.log("WhatsApp: CallTerminate timing call=%s start=%s accept=%s acceptObserved=%s terminateObserved=%s\n",
				callID, activeInfo.StartTime.Format(time.RFC3339Nano), activeInfo.AcceptTime.Format(time.RFC3339Nano),
				activeInfo.AcceptObservedTime.Format(time.RFC3339Nano), terminateObservedTime.Format(time.RFC3339Nano))
		}

		// Determine call type and outcome
		var callType string
		var callOutcome string
		if isAccepted {
			callOutcome = "CONNECTED"
			if isOutgoing {
				if isGroup {
					callType = "outgoing_group_voice"
				} else {
					callType = "outgoing_voice"
				}
			} else {
				if isGroup {
					callType = "incoming_group_call"
				} else {
					callType = "incoming_call"
				}
			}
		} else if isRejected {
			callOutcome = "REJECTED"
			if isGroup {
				callType = "missed_group_voice"
			} else {
				callType = "missed_voice"
			}
		} else {
			callOutcome = "MISSED"
			if isOutgoing {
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
		}

		if existingCallMessage != nil {
			// Update existing message with termination info
			existingCallMessage.CallType = callType
			existingCallMessage.CallOutcome = callOutcome
			// A call message is timestamped at its start, not at its termination.
			// This matters for delayed events and also keeps its position stable in
			// the conversation when the summary arrives.
			if wasActive && !activeInfo.StartTime.IsZero() {
				existingCallMessage.Timestamp = activeInfo.StartTime
			}
			if durationSecs != nil {
				existingCallMessage.CallDurationSecs = durationSecs
			}

			if db.DB != nil {
				if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
					return tx.Save(existingCallMessage).Error
				}); err != nil {
					fmt.Printf("WhatsApp: Failed to update call message in database: %v\n", err)
				} else {
					fmt.Printf("WhatsApp: Updated call message in database for call %s\n", callID)
				}
			}

			w.mu.Lock()
			if msgs, ok := w.conversationMessages[convID]; ok {
				for i := range msgs {
					if msgs[i].ProtocolMsgID == existingCallMessage.ProtocolMsgID {
						msgs[i] = *existingCallMessage
						break
					}
				}
			}
			w.mu.Unlock()

			select {
			case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *existingCallMessage}:
				fmt.Printf("WhatsApp: CallTerminate updated message event emitted for call %s in conversation %s\n", callID, convID)
			default:
				fmt.Printf("WhatsApp: WARNING - Failed to emit CallTerminate update event (channel full) for call %s\n", callID)
			}
		} else {
			// No existing message found — create a new one.
			fmt.Printf("WhatsApp: No existing call message found for call %s, creating new termination message\n", callID)
			callMsgID := fmt.Sprintf("call_%s_%d", callID, callTimestamp.Unix())

			var senderID string
			if isOutgoing {
				// We placed the call; store our own JID as sender
				if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
					senderID = w.client.Store.ID.ToNonAD().String()
				}
			} else {
				senderID = v.CallCreator.String()
				if resolvedCreator, resolveErr := w.resolveContactID(senderID); resolveErr == nil {
					senderID = resolvedCreator
				}
			}

			callMessage := &models.Message{
				ProtocolConvID: convID,
				ProtocolMsgID:  callMsgID,
				SenderID:       senderID,
				SenderName:     "",
				Body:           "",
				Timestamp:      callTimestamp,
				IsFromMe:       isOutgoing,
				CallType:       callType,
				CallIsVideo:    false,
				CallOutcome:    callOutcome,
			}

			if !isOutgoing {
				if senderJID, senderErr := types.ParseJID(senderID); senderErr == nil && senderJID.Server != "lid" {
					callMessage.SenderName = w.lookupDisplayName(senderJID, "")
				}
			}
			if callMessage.SenderName == "" && senderID != "" {
				if name, err := w.GetContactName(senderID); err == nil && name != "" {
					callMessage.SenderName = name
				}
			}

			fmt.Printf("WhatsApp: [CALL MSG] CallTerminate - Storing call message: ProtocolMsgID=%s, ProtocolConvID=%s, CallType=%s, IsFromMe=%v\n",
				callMessage.ProtocolMsgID, callMessage.ProtocolConvID, callMessage.CallType, callMessage.IsFromMe)
			w.appendMessageToConversation(callMessage)

			select {
			case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *callMessage}:
				fmt.Printf("WhatsApp: [CALL MSG] CallTerminate new message emitted for call %s in conversation %s\n", callID, convID)
			default:
				fmt.Printf("WhatsApp: [CALL MSG] WARNING - Failed to emit CallTerminate message (channel full) for call %s\n", callID)
			}
		}

		if v.Reason == "accepted_elsewhere" || isAccepted {
			w.scheduleCallLogRefresh()
		}

		// Emit contact refresh
		select {
		case w.eventChan <- core.ContactStatusEvent{InstanceID: w.getInstanceId(), UserID: "refresh", Status: "call_received"}:
			fmt.Printf("WhatsApp: ContactStatusEvent emitted for call terminate\n")
		default:
		}
	default:
		// Log other events for debugging
		fmt.Printf("WhatsApp: Unhandled event type: %T\n", evt)
	}
}

func (w *WhatsAppProvider) markCallAccepted(callID string, eventTime, observedTime time.Time) {
	if eventTime.IsZero() {
		eventTime = observedTime
	}
	w.activeCallsMu.Lock()
	defer w.activeCallsMu.Unlock()
	info, exists := w.activeCalls[callID]
	if !exists {
		return
	}
	info.IsAccepted = true
	if info.AcceptTime.IsZero() || eventTime.Before(info.AcceptTime) {
		info.AcceptTime = eventTime
	}
	if info.AcceptObservedTime.IsZero() || observedTime.Before(info.AcceptObservedTime) {
		info.AcceptObservedTime = observedTime
	}
}

// completedCallDuration prefers WhatsApp's event timestamps, while retaining a
// local observed-time fallback. Some companion-device events use the same
// server timestamp for accept and terminate even though the call lasted several
// seconds. A zero value is not a useful duration and would prevent the later
// call-log summary from being represented accurately in the UI.
func completedCallDuration(info *activeCallInfo, terminateTime, terminateObservedTime time.Time) *int32 {
	var duration time.Duration
	start := info.AcceptTime
	if start.IsZero() {
		start = info.StartTime
	}
	if !start.IsZero() && terminateTime.After(start) {
		duration = terminateTime.Sub(start)
	}
	if !info.AcceptObservedTime.IsZero() && terminateObservedTime.After(info.AcceptObservedTime) {
		observedDuration := terminateObservedTime.Sub(info.AcceptObservedTime)
		if observedDuration > duration {
			duration = observedDuration
		}
	}
	secs := int32(duration / time.Second)
	if secs <= 0 {
		return nil
	}
	return &secs
}

func (w *WhatsAppProvider) syncOfflineCallLogs() {
	w.callLogFullSyncOnce.Do(func() {
		if w.client == nil || w.ctx == nil {
			return
		}
		w.log("WhatsApp: Replaying app state to recover offline call logs\n")
		ctx, cancel := context.WithTimeout(w.ctx, 45*time.Second)
		defer cancel()

		collections := []appstate.WAPatchName{
			appstate.WAPatchRegular,
			appstate.WAPatchRegularLow,
			appstate.WAPatchRegularHigh,
		}

		previousEmitFullSync := w.client.EmitAppStateEventsOnFullSync
		w.client.EmitAppStateEventsOnFullSync = true
		defer func() {
			w.client.EmitAppStateEventsOnFullSync = previousEmitFullSync
		}()

		for _, name := range collections {
			syncedEvents, err := w.client.DangerousInternals().FetchAppState(
				ctx, name, true, false,
			)
			if err != nil {
				w.log("WhatsApp: Failed to replay app state %s call logs: %v\n", name, err)
				continue
			}

			processed := 0
			for _, syncedEvent := range syncedEvents {
				appStateEvent, ok := syncedEvent.(*events.AppState)
				if !ok || appStateEvent == nil || appStateEvent.GetCallLogAction() == nil {
					continue
				}
				w.eventHandler(appStateEvent)
				processed++
			}
			w.log("WhatsApp: Recovered %d call log actions from %d %s app state events\n", processed, len(syncedEvents), name)
		}
	})
}

func callLogOutcome(callResult string, durationSecs *int32) string {
	// WhatsApp reports calls answered on another linked device as
	// ACCEPTEDELSEWHERE. For the conversation history this is still a connected
	// call, not a missed one.
	if callResult == "CONNECTED" || callResult == "ACCEPTEDELSEWHERE" || callResult == "ACCEPTED_ELSEWHERE" {
		return "CONNECTED"
	}
	if callResult != "" && callResult != "UNKNOWN" {
		return callResult
	}
	if durationSecs != nil && *durationSecs > 0 {
		return "CONNECTED"
	}
	return "MISSED"
}

func (w *WhatsAppProvider) processCallLogRecords(history *waHistorySync.HistorySync) {
	fmt.Printf("WhatsApp: [CALL LOGS] processCallLogRecords called\n")
	if history == nil {
		fmt.Printf("WhatsApp: [CALL LOGS] ERROR - history is nil, skipping\n")
		return
	}

	callLogRecords := history.GetCallLogRecords()
	fmt.Printf("WhatsApp: [CALL LOGS] Found %d call log records in history sync\n", len(callLogRecords))
	if len(callLogRecords) == 0 {
		fmt.Printf("WhatsApp: [CALL LOGS] No call log records found in history sync, returning\n")
		return
	}

	fmt.Printf("WhatsApp: [CALL LOGS] Processing %d call log records from history sync\n", len(callLogRecords))

	for i, record := range callLogRecords {
		fmt.Printf("WhatsApp: [CALL LOGS] Processing record %d/%d\n", i+1, len(callLogRecords))
		if record == nil {
			fmt.Printf("WhatsApp: [CALL LOGS] Record %d is nil, skipping\n", i+1)
			continue
		}

		// Get conversation ID from the record. For outgoing one-to-one calls the
		// creator is our own account, so the remote participant identifies the chat.
		groupJID := record.GetGroupJID()
		callCreatorJIDStr := record.GetCallCreatorJID()
		callID := record.GetCallID()
		fmt.Printf("WhatsApp: [CALL LOGS] Record %d - CallID: %s, GroupJID: %s, CallCreatorJID: %s\n", i+1, callID, groupJID, callCreatorJIDStr)

		var rawCallConvID string
		var originalLID string // Store original LID if we resolve it
		if groupJID != "" {
			// Group call - use GroupJID directly
			rawCallConvID = groupJID
			fmt.Printf("WhatsApp: Using GroupJID %s as conversation ID\n", rawCallConvID)
		} else if !record.GetIsIncoming() && len(record.GetParticipants()) > 0 && record.GetParticipants()[0] != nil {
			participantJID := record.GetParticipants()[0].GetUserJID()
			resolvedID, err := w.resolveContactID(participantJID)
			if err != nil {
				rawCallConvID = participantJID
			} else {
				rawCallConvID = resolvedID
				if participantJID != resolvedID {
					originalLID = participantJID
					w.storeContactMapping(participantJID, resolvedID)
				}
			}
		} else if callCreatorJIDStr != "" {
			// Individual call - use CallCreatorJID and resolve LID to JID if needed
			// Use the unified resolveContactID function
			resolvedID, err := w.resolveContactID(callCreatorJIDStr)
			if err != nil {
				fmt.Printf("WhatsApp: WARNING - Could not resolve CallCreator LID %s to JID for call log: %v\n", callCreatorJIDStr, err)
				fmt.Printf("WhatsApp: Skipping this call log - it will be processed when LID mapping is available\n")
				// Skip this call log if we can't resolve it - we need a valid conversation ID
				continue
			} else {
				rawCallConvID = resolvedID
				// Store original LID if it was different
				if callCreatorJIDStr != resolvedID {
					originalLID = callCreatorJIDStr
					w.storeContactMapping(callCreatorJIDStr, resolvedID)
					fmt.Printf("WhatsApp: Resolved CallCreatorJID %s to conversation ID %s\n", callCreatorJIDStr, rawCallConvID)
				} else {
					fmt.Printf("WhatsApp: Using CallCreatorJID %s as conversation ID\n", rawCallConvID)
				}
			}
		} else {
			fmt.Printf("WhatsApp: Call log record without GroupJID or CallCreatorJID, skipping\n")
			continue
		}
		convID := core.BuildConvID(w.getInstanceId(), rawCallConvID)

		// Get call ID - we'll use this to find the corresponding message
		if callID == "" {
			fmt.Printf("WhatsApp: [CALL LOGS] Record %d has no call ID, skipping\n", i+1)
			continue
		}

		// Extract call information from CallLogRecord
		duration := record.GetDuration()
		isVideo := record.GetIsVideo()
		isIncoming := record.GetIsIncoming()
		callResult := record.GetCallResult()
		participants := record.GetParticipants()
		callType := record.GetCallType()

		var durationSecs *int32
		if duration > 0 {
			// CallLogRecord duration is already expressed in seconds.
			secs := int32(duration)
			durationSecs = &secs
		}

		durationStr := "N/A"
		if durationSecs != nil {
			durationStr = fmt.Sprintf("%ds", *durationSecs)
		}
		// Determine if it's a group call
		isGroupCall := strings.Contains(convID, "@g.us")

		verboseLogf("WhatsApp: Processing call log for call %s in conversation %s: duration=%s, isVideo=%v, result=%v, type=%v, participants=%d, isGroup=%v\n",
			callID, convID, durationStr, isVideo, callResult, callType, len(participants), isGroupCall)

		// Find the call by its stable WhatsApp call ID first. Older Loom versions
		// timestamped delayed offers at reconnection time, so a timestamp-only
		// lookup cannot repair those rows.
		startTime := record.GetStartTime()
		if startTime == 0 {
			fmt.Printf("WhatsApp: Call log record without start time, skipping\n")
			continue
		}

		// CallLogRecord.startTime is Unix seconds (unlike duration, which is
		// milliseconds). Dividing it by 1000 places calls in January 1970.
		startTimestamp := time.Unix(startTime, 0)
		// Search window: 5 minutes before and after
		timeWindow := 5 * time.Minute
		startSearch := startTimestamp.Add(-timeWindow)
		endSearch := startTimestamp.Add(timeWindow)
		fmt.Printf("WhatsApp: [CALL LOGS] Record %d - Call start time: %s, search window: %s to %s\n",
			i+1, startTimestamp.Format("2006-01-02 15:04:05"), startSearch.Format("2006-01-02 15:04:05"), endSearch.Format("2006-01-02 15:04:05"))

		// Find and update call messages in the database
		// Search with resolved convID, and also with original LID if we resolved one
		if db.DB != nil {
			var dbMsgs []models.Message
			fmt.Printf("WhatsApp: Searching for call messages in conversation %s between %s and %s\n", convID, startSearch.Format("2006-01-02 15:04:05"), endSearch.Format("2006-01-02 15:04:05"))

			// Search with resolved convID, and also with the namespaced original LID if available.
			providerMessages := db.ForProvider(db.DB, w.getInstanceId()).Messages()
			query := providerMessages
			if originalLID != "" {
				query = query.Where("(protocol_conv_id = ? OR protocol_conv_id = ?)", convID, core.BuildConvID(w.getInstanceId(), originalLID))
			} else {
				query = query.Where("protocol_conv_id = ?", convID)
			}
			query = query.Where("call_type != ''")

			err := query.Where("protocol_msg_id LIKE ?", fmt.Sprintf("call_%s%%", callID)).Find(&dbMsgs).Error
			if err == nil && len(dbMsgs) == 0 {
				// Search provider-wide for the call ID in case of conversation ID format differences (e.g. LID vs phone number)
				_ = providerMessages.Where("call_type != '' AND protocol_msg_id LIKE ?", fmt.Sprintf("call_%s%%", callID)).Find(&dbMsgs).Error
			}
			if err == nil && len(dbMsgs) == 0 {
				// Compatibility fallback for call rows created before the call ID was
				// included in ProtocolMsgID.
				err = query.Where("timestamp >= ? AND timestamp <= ?", startSearch, endSearch).Find(&dbMsgs).Error
			}
			if err != nil {
				fmt.Printf("WhatsApp: Failed to find call messages for call %s: %v\n", callID, err)
				continue
			}
			fmt.Printf("WhatsApp: Found %d existing call messages for call %s in conversation %s\n", len(dbMsgs), callID, convID)

			// Check in-memory cache if no database rows were found
			if len(dbMsgs) == 0 {
				w.mu.RLock()
				for _, msgs := range w.conversationMessages {
					for _, m := range msgs {
						if strings.HasPrefix(m.ProtocolMsgID, fmt.Sprintf("call_%s", callID)) {
							dbMsgs = append(dbMsgs, m)
							break
						}
					}
					if len(dbMsgs) > 0 {
						break
					}
				}
				w.mu.RUnlock()
			}

			// Update ProtocolConvID to resolved ID if any messages were found with LID
			for j := range dbMsgs {
				if dbMsgs[j].ProtocolConvID != convID {
					fmt.Printf("WhatsApp: Updating ProtocolConvID from %s to %s for call message %s\n", dbMsgs[j].ProtocolConvID, convID, dbMsgs[j].ProtocolMsgID)
					dbMsgs[j].ProtocolConvID = convID
					_ = db.Transaction(db.DB, func(tx *gorm.DB) error {
						return tx.Save(&dbMsgs[j]).Error
					})
				}
			}

			if len(dbMsgs) == 0 {
				// No existing call messages found - create one from the call log record
				fmt.Printf("WhatsApp: No call messages found for call %s in conversation %s, creating new message from call log\n", callID, convID)

				// Determine call type based on call log record
				callTypeEnum := record.GetCallType()
				callTypeStr := callTypeEnum.String()
				callResultStr := callResult.String()

				callOutcome := callLogOutcome(callResultStr, durationSecs)

				var callType string
				if !isIncoming {
					if isGroupCall {
						callType = "outgoing_group_voice"
					} else {
						callType = "outgoing_voice"
					}
				} else if callOutcome == "CONNECTED" {
					if isGroupCall {
						if isVideo {
							callType = "incoming_group_video"
						} else {
							callType = "incoming_group_call"
						}
					} else {
						if isVideo {
							callType = "incoming_video"
						} else {
							callType = "incoming_call"
						}
					}
				} else if callTypeStr != "" && callTypeStr != "UNKNOWN" {
					switch callTypeStr {
					case "REGULAR":
						if isVideo {
							callType = "missed_video"
						} else {
							callType = "missed_voice"
						}
					case "SCHEDULED_CALL":
						callType = "scheduled_start"
					case "VOICE_CHAT":
						callType = "missed_group_voice"
					default:
						if isVideo {
							callType = "missed_video"
						} else {
							callType = "missed_voice"
						}
					}
				} else {
					// Default based on video flag
					if isVideo {
						callType = "missed_video"
					} else {
						callType = "missed_voice"
					}
				}

				// Get sender ID - for group calls use convID, for individual calls use the resolved JID
				senderID := convID
				isGroupCall := strings.Contains(convID, "@g.us")
				// For individual calls, senderID is already the resolved JID (convID)

				// Create call message from call log record
				callMsgID := fmt.Sprintf("call_%s_%d", callID, startTimestamp.Unix())
				callMessage := &models.Message{
					ProtocolConvID:   convID,
					ProtocolMsgID:    callMsgID,
					SenderID:         senderID,
					SenderName:       "",
					Body:             "",
					Timestamp:        startTimestamp,
					IsFromMe:         !isIncoming,
					CallType:         callType,
					CallIsVideo:      isVideo,
					CallOutcome:      callOutcome,
					CallDurationSecs: durationSecs,
				}

				// Store participants as JSON array
				if len(participants) > 0 {
					participantJIDs := make([]string, 0, len(participants))
					for _, p := range participants {
						if p != nil {
							if jid := p.GetUserJID(); jid != "" {
								if resolved, resolveErr := w.resolveContactID(jid); resolveErr == nil {
									jid = resolved
								}
								participantJIDs = append(participantJIDs, jid)
							}
						}
					}
					if len(participantJIDs) > 0 {
						participantsJSON, err := json.Marshal(participantJIDs)
						if err == nil {
							callMessage.CallParticipants = string(participantsJSON)
						}
					}
				}

				// Try to get sender name for individual calls using centralized function
				if !isGroupCall {
					senderJID, err := types.ParseJID(senderID)
					if err == nil {
						callMessage.SenderName = w.lookupDisplayName(senderJID, "")
					}
				}

				// Store the message in cache and database
				// appendMessageToConversation will save to database, but we also save explicitly to ensure it's persisted
				fmt.Printf("WhatsApp: [CALL LOGS] Storing call message in cache for conversation %s\n", convID)
				w.appendMessageToConversation(callMessage)

				// Also save explicitly to database to ensure it's persisted with correct ProtocolConvID
				if db.DB != nil {
					// Ensure ProtocolConvID is set correctly
					callMessage.ProtocolConvID = convID
					fmt.Printf("WhatsApp: [CALL LOGS] Saving call message to database: ProtocolMsgID=%s, ProtocolConvID=%s, CallType=%s\n",
						callMsgID, callMessage.ProtocolConvID, callType)

					if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
						var existingMsg models.Message
						if err := tx.Where("protocol_msg_id LIKE ? AND protocol_conv_id = ?", fmt.Sprintf("call_%s%%", callID), convID).First(&existingMsg).Error; err == nil {
							existingMsg.ProtocolConvID = convID
							existingMsg.CallType = callType
							existingMsg.CallIsVideo = isVideo
							existingMsg.CallOutcome = callOutcome
							existingMsg.CallDurationSecs = durationSecs
							if callMessage.CallParticipants != "" {
								existingMsg.CallParticipants = callMessage.CallParticipants
							}
							return tx.Save(&existingMsg).Error
						}
						return tx.Create(callMessage).Error
					}); err != nil {
						fmt.Printf("WhatsApp: [CALL LOGS] ERROR - Failed to save call message from call log %s: %v\n", callID, err)
					} else {
						durationStr := "N/A"
						if durationSecs != nil {
							durationStr = fmt.Sprintf("%ds", *durationSecs)
						}
						fmt.Printf("WhatsApp: [CALL LOGS] SUCCESS - Saved call message %s from call log in conversation %s (duration=%s, outcome=%s, type=%s, senderID=%s, timestamp=%s, ProtocolConvID=%s)\n",
							callMsgID, convID, durationStr, callMessage.CallOutcome, callType, senderID, startTimestamp.Format("2006-01-02 15:04:05"), callMessage.ProtocolConvID)
					}
				} else {
					fmt.Printf("WhatsApp: [CALL LOGS] WARNING - Database not available, cannot save call message from call log\n")
				}

				continue
			}

			// Update all matching call messages with summary information
			for i := range dbMsgs {
				dbMsg := &dbMsgs[i]

				// Update message with call summary information
				dbMsg.Timestamp = startTimestamp
				if durationSecs != nil {
					dbMsg.CallDurationSecs = durationSecs
				}
				dbMsg.CallIsVideo = isVideo

				// Store call outcome as string
				dbMsg.CallOutcome = callLogOutcome(callResult.String(), durationSecs)

				// Store participants as JSON array, resolving LIDs to phone numbers
				if len(participants) > 0 {
					participantJIDs := make([]string, 0, len(participants))
					for _, p := range participants {
						if p != nil {
							// Get user JID from participant info
							if jid := p.GetUserJID(); jid != "" {
								// Resolve LID to phone number if needed
								resolvedJID, err := w.resolveContactID(jid)
								if err == nil {
									participantJIDs = append(participantJIDs, resolvedJID)
									// Store mapping if it was a LID
									if jid != resolvedJID {
										w.storeContactMapping(jid, resolvedJID)
									}
								} else {
									// If resolution failed, use original JID
									participantJIDs = append(participantJIDs, jid)
								}
							}
						}
					}
					if len(participantJIDs) > 0 {
						participantsJSON, err := json.Marshal(participantJIDs)
						if err == nil {
							dbMsg.CallParticipants = string(participantsJSON)
						}
					}
				}

				// Update call type if we have more specific information
				callTypeStr := callType.String()
				if callTypeStr != "" {
					// Map call type from protobuf enum to our string format
					switch callTypeStr {
					case "REGULAR":
						if !isIncoming {
							if isGroupCall {
								dbMsg.CallType = "outgoing_group_voice"
							} else {
								dbMsg.CallType = "outgoing_voice"
							}
							dbMsg.IsFromMe = true
						} else if dbMsg.CallOutcome == "CONNECTED" {
							if isVideo {
								dbMsg.CallType = "incoming_video"
							} else {
								dbMsg.CallType = "incoming_call"
							}
						} else if isVideo {
							dbMsg.CallType = "missed_video"
						} else {
							dbMsg.CallType = "missed_voice"
						}
					case "SCHEDULED_CALL":
						dbMsg.CallType = "scheduled_start"
					case "VOICE_CHAT":
						if dbMsg.CallOutcome == "CONNECTED" {
							dbMsg.CallType = "incoming_group_call"
						} else {
							dbMsg.CallType = "missed_group_voice"
						}
					}
				}

				// Save updated message
				if db.DB != nil {
					if err := db.Transaction(db.DB, func(tx *gorm.DB) error {
						return tx.Save(dbMsg).Error
					}); err != nil {
						fmt.Printf("WhatsApp: Failed to update call message %s with summary: %v\n", dbMsg.ProtocolMsgID, err)
					}
				}
				w.mu.Lock()
				for cacheConvID, messages := range w.conversationMessages {
					for messageIndex := range messages {
						if messages[messageIndex].ProtocolMsgID == dbMsg.ProtocolMsgID {
							messages[messageIndex] = *dbMsg
							w.conversationMessages[cacheConvID] = messages
						}
					}
				}
				w.mu.Unlock()

				select {
				case w.eventChan <- core.MessageEvent{InstanceID: w.getInstanceId(), Message: *dbMsg}:
				default:
				}

				durationStr := "N/A"
				if durationSecs != nil {
					durationStr = fmt.Sprintf("%ds", *durationSecs)
				}
				fmt.Printf("WhatsApp: Successfully updated call message %s with summary (duration=%s, outcome=%s)\n",
					dbMsg.ProtocolMsgID, durationStr, dbMsg.CallOutcome)
			}
		}
	}
}

func (w *WhatsAppProvider) cacheConversationsFromHistory(history *waHistorySync.HistorySync) {
	if history == nil {
		return
	}

	conversations := history.GetConversations()
	if len(conversations) == 0 {
		fmt.Printf("WhatsApp: History sync contained 0 conversations\n")
		return
	}
	fmt.Printf("WhatsApp: Processing %d conversations from history sync\n", len(conversations))

	// Get instance ID for this provider
	w.mu.Lock()
	instanceID := ""
	if w.config != nil {
		if id, ok := w.config["_instance_id"].(string); ok {
			instanceID = id
		}
	}
	if w.conversations == nil {
		w.conversations = make(map[string]models.LinkedAccount)
	}
	w.mu.Unlock()

	added := 0
	skippedNil := 0
	skippedEmptyID := 0
	skippedInvalidJID := 0

	for i, conv := range conversations {
		if conv == nil {
			skippedNil++
			fmt.Printf("WhatsApp: Conversation[%d] is nil\n", i)
			continue
		}

		jidString := conv.GetID()
		if jidString == "" {
			skippedEmptyID++
			fmt.Printf("WhatsApp: Conversation[%d] has empty ID\n", i)
			continue
		}

		// Note: conv.GetMessages() is always empty during HistorySync
		// Messages are processed separately in the HistorySync event
		// So we should NOT filter based on message count here

		jid, err := types.ParseJID(jidString)
		if err != nil {
			skippedInvalidJID++
			fmt.Printf("WhatsApp: Conversation[%d] has invalid JID %s: %v\n", i, jidString, err)
			continue
		}

		// Normalize LID JIDs to phone number JIDs to avoid duplicate DM conversations.
		// WhatsApp may send the same contact as both "267859930403006@lid" and
		// "33617590388@s.whatsapp.net"; normalizing here ensures we use one canonical ID.
		if jid.Server == "lid" {
			if normalized := w.normalizeChatJID(jid); normalized.Server != "lid" {
				fmt.Printf("WhatsApp: Normalized conversation LID %s → %s\n", jidString, normalized.String())
				jid = normalized
			}
		}

		// Get display name using centralized function (handles LID resolution, phone formatting, etc.)
		// Try conversation name fields first as fallback
		fallbackName := ""
		convName := conv.GetName()
		if convName != "" && !isPhoneNumber(convName) {
			fallbackName = convName
		}
		if fallbackName == "" {
			convDisplayName := conv.GetDisplayName()
			if convDisplayName != "" && !isPhoneNumber(convDisplayName) {
				fallbackName = convDisplayName
			}
		}
		displayName := w.lookupDisplayName(jid, fallbackName)

		lastActivity := time.Now()
		if ts := conv.GetConversationTimestamp(); ts > 0 {
			lastActivity = time.Unix(int64(ts), 0)
		}

		// Avatars will be loaded asynchronously to avoid blocking (via loadAvatarsAsync)
		// But we can try to get from cache if available
		avatarURL := ""
		w.mu.RLock()
		if cached, exists := w.conversations[jid.String()]; exists && cached.AvatarURL != "" {
			avatarURL = cached.AvatarURL
		}
		w.mu.RUnlock()

		linked := models.LinkedAccount{
			Protocol:           "whatsapp",
			ProviderInstanceID: instanceID,
			UserID:             jid.String(),
			Username:           displayName,
			AvatarURL:          avatarURL, // Will be loaded asynchronously if empty
			IsGroup:            jid.Server == types.GroupServer,
			Status:             "offline",
			CreatedAt:          lastActivity,
			UpdatedAt:          lastActivity,
		}

		w.mu.Lock()
		w.conversations[linked.UserID] = linked
		if linked.IsGroup {
			w.knownGroups[linked.UserID] = displayName
		}
		w.mu.Unlock()
		verboseLogf("WhatsApp: Cached conversation[%d]: %s (%s)\n", i, displayName, jid.String())

		// For group conversations, cache participants to extract LID mappings
		// This ensures we can resolve participant names even during initial sync
		if jid.Server == types.GroupServer {
			verboseLogf("WhatsApp: Caching participants for group %s\n", jid.String())
			w.scheduleGroupParticipantsCache(jid)
		}

		// Persist the complete snapshot once in GetContacts. Writing every partial
		// HistorySync chunk here caused a SELECT/SAVE sequence per conversation, then
		// repeated the same reconciliation during the contact refresh.

		if jid.Server == types.GroupServer {
			verboseLogf("WhatsApp: Also cached as group: %s\n", displayName)
		}

		added++
	}

	fmt.Printf("WhatsApp: Cache summary - Added: %d, Skipped (nil): %d, Skipped (empty ID): %d, Skipped (invalid JID): %d\n",
		added, skippedNil, skippedEmptyID, skippedInvalidJID)

	w.mu.RLock()
	cachedCount := len(w.conversations)
	w.mu.RUnlock()
	fmt.Printf("WhatsApp: Cached %d conversations from history sync (total cached: %d)\n", added, cachedCount)
	if added == 0 {
		fmt.Printf("WhatsApp: WARNING - No conversations were cached despite %d in history sync!\n", len(conversations))
	}

	// Load avatars asynchronously for the cached conversations
	// Convert cached conversations to LinkedAccount slice for loadAvatarsAsync
	if added > 0 {
		w.mu.RLock()
		cachedAccounts := make([]models.LinkedAccount, 0, len(w.conversations))
		for _, conv := range w.conversations {
			cachedAccounts = append(cachedAccounts, conv)
		}
		w.mu.RUnlock()

		// Load avatars asynchronously in background (non-blocking)
		// Only load avatars during the very first sync to avoid redundant requests
		if w.lastSyncTimestamp == nil {
			go func() {
				// Only load top 50 avatars during history sync
				w.loadAvatarsAsync(cachedAccounts, 50)
			}()
		}
	}
}

func (w *WhatsAppProvider) loadConversationsFromDatabaseLocked() {
	if db.DB == nil {
		return
	}

	// The caller already holds w.mu. Reading the config directly is required
	// here: getInstanceId() takes RLock and would deadlock during Init.
	instanceID, _ := w.config["_instance_id"].(string)
	var linkedAccounts []models.LinkedAccount
	if err := db.DB.Where(
		"protocol = ? AND provider_instance_id = ?",
		"whatsapp", instanceID,
	).Find(&linkedAccounts).Error; err == nil {
		// w.mu is already locked, so we can directly access w.conversations
		if w.conversations == nil {
			w.conversations = make(map[string]models.LinkedAccount)
		}
		for _, acc := range linkedAccounts {
			// Verify avatar file exists before using it
			if acc.AvatarURL != "" {
				if _, err := os.Stat(acc.AvatarURL); err != nil {
					// File doesn't exist, clear the avatar URL
					acc.AvatarURL = ""
				}
			}

			// Only add if not already in cache
			if existing, exists := w.conversations[acc.UserID]; !exists {
				w.conversations[acc.UserID] = acc
			} else {
				// Update if existing entry is missing name or avatar
				if existing.Username == "" || existing.Username == existing.UserID {
					existing.Username = acc.Username
				}
				// Only update avatar if the one from DB exists and is valid
				if existing.AvatarURL == "" && acc.AvatarURL != "" {
					existing.AvatarURL = acc.AvatarURL
				} else if existing.AvatarURL != "" && acc.AvatarURL != "" {
					// Both have avatars, prefer the one from DB if file exists
					if _, err := os.Stat(acc.AvatarURL); err == nil {
						existing.AvatarURL = acc.AvatarURL
					}
				}
				w.conversations[acc.UserID] = existing
			}
		}
		fmt.Printf("WhatsApp: Loaded %d conversations from database\n", len(linkedAccounts))
	}
}
