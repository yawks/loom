package main

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"gorm.io/gorm"
)

const (
	notificationScopeAll  = "all"
	notificationScopeDM   = "dm"
	notificationEvery     = "every_message"
	notificationAttention = "attention"
)

type SystemNotification struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	Subtitle       string    `json:"subtitle,omitempty"`
	Body           string    `json:"body,omitempty"`
	ConversationID string    `json:"conversationId"`
	MessageID      string    `json:"messageId"`
	Timestamp      time.Time `json:"timestamp"`
}

type notificationNavigationTarget struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId,omitempty"`
}

// registerNotificationNavigation forwards the canonical target attached to a
// system notification to the WebView. The frontend never has to decode a
// provider-specific notification identifier.
func (a *App) registerNotificationNavigation() {
	if a.ctx == nil {
		return
	}
	runtime.OnNotificationResponse(a.ctx, func(result runtime.NotificationResult) {
		if result.Error != nil {
			log.Printf("[Notifications] Failed to handle notification response: %v", result.Error)
			return
		}
		conversationID, _ := result.Response.UserInfo["conversationId"].(string)
		messageID, _ := result.Response.UserInfo["messageId"].(string)
		if strings.TrimSpace(conversationID) == "" {
			return
		}
		payload, err := json.Marshal(notificationNavigationTarget{ConversationID: conversationID, MessageID: messageID})
		if err != nil {
			return
		}
		runtime.WindowShow(a.ctx)
		runtime.EventsEmit(a.ctx, "system-notification-open", string(payload))
	})
}

func defaultNotificationSettings(instanceID string) models.NotificationSettings {
	return models.NotificationSettings{
		ProviderInstanceID: instanceID,
		UseGlobal:          instanceID != "",
		Enabled:            false, ShowConversationName: true, ShowMessageDetail: true,
		ConversationScope: notificationScopeAll, Trigger: notificationEvery,
	}
}

// GetNotificationSettings returns a stored policy or its default value.
func (a *App) GetNotificationSettings(providerInstanceID string) (models.NotificationSettings, error) {
	settings := defaultNotificationSettings(providerInstanceID)
	if db.DB == nil {
		return settings, nil
	}
	// Missing policies are expected: Find preserves defaults without logging
	// ErrRecordNotFound on every incoming message.
	err := db.DB.Where("provider_instance_id = ?", providerInstanceID).Limit(1).Find(&settings).Error
	return settings, err
}

// SaveNotificationSettings validates and persists a global or account policy.
func (a *App) SaveNotificationSettings(settings models.NotificationSettings) (models.NotificationSettings, error) {
	if db.DB == nil {
		return settings, fmt.Errorf("database is not initialized")
	}
	if settings.ConversationScope != notificationScopeAll && settings.ConversationScope != notificationScopeDM {
		return settings, fmt.Errorf("invalid notification conversation scope")
	}
	if settings.Trigger != notificationEvery && settings.Trigger != notificationAttention {
		return settings, fmt.Errorf("invalid notification trigger")
	}
	if settings.ProviderInstanceID == "" {
		settings.UseGlobal = false
	}
	if !settings.ShowConversationName {
		settings.ShowMessageDetail = false
	}
	input := settings
	err := db.Transaction(db.DB, func(tx *gorm.DB) error {
		settings = input
		var existing models.NotificationSettings
		result := tx.Where("provider_instance_id = ?", settings.ProviderInstanceID).Limit(1).Find(&existing)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			settings.ID = existing.ID
			settings.CreatedAt = existing.CreatedAt
		}
		return tx.Save(&settings).Error
	})
	return settings, err
}

func (a *App) effectiveNotificationSettings(instanceID string) (models.NotificationSettings, error) {
	account, err := a.GetNotificationSettings(instanceID)
	if err != nil {
		return account, err
	}
	if account.UseGlobal {
		return a.GetNotificationSettings("")
	}
	return account, nil
}

func messageNeedsAttention(database *gorm.DB, message models.Message) bool {
	if len(message.HighlightReasons) > 0 {
		return true
	}
	if database == nil || message.ConversationID == 0 {
		return false
	}
	var rules []models.MessageWatchRule
	if database.Where("conversation_id = ?", message.ConversationID).Find(&rules).Error != nil {
		return false
	}
	text := messageWatchText(message)
	for _, rule := range rules {
		matcher, err := watchMatcher(rule)
		if err == nil && matcher(text) {
			return true
		}
	}
	return false
}

func (a *App) prepareSystemNotification(event core.MessageEvent) *SystemNotification {
	message := event.Message
	if message.IsFromMe || message.IsDeleted || message.IsStatusMessage {
		return nil
	}
	settings, err := a.effectiveNotificationSettings(event.InstanceID)
	if err != nil || !settings.Enabled {
		return nil
	}

	var conversation models.Conversation
	if db.DB == nil {
		return nil
	}
	var lookupErr error
	if message.ConversationID != 0 {
		lookupErr = db.DB.Where("id = ?", message.ConversationID).First(&conversation).Error
	}
	if message.ConversationID == 0 || lookupErr != nil {
		lookupErr = db.DB.Where("protocol_conv_id = ?", message.ProtocolConvID).First(&conversation).Error
	}
	if lookupErr != nil {
		return nil
	}
	message.ConversationID = conversation.ID
	if settings.ConversationScope == notificationScopeDM && conversation.IsGroup {
		return nil
	}
	if settings.Trigger == notificationAttention && !messageNeedsAttention(db.DB, message) {
		return nil
	}

	title := "New message"
	subtitle := ""
	body := ""
	if settings.ShowConversationName {
		title = strings.TrimSpace(conversation.GroupName)
		if title == "" {
			var account models.LinkedAccount
			if db.DB.First(&account, conversation.LinkedAccountID).Error == nil {
				title = strings.TrimSpace(account.Username)
			}
		}
		if title == "" {
			title = "New message"
		}
		if settings.ShowMessageDetail {
			if conversation.IsGroup {
				subtitle = strings.TrimSpace(message.SenderName)
			}
			body = strings.TrimSpace(message.Body)
			if body == "" {
				body = strings.TrimSpace(message.NotificationBody)
			}
			if body == "" && strings.TrimSpace(message.Attachments) != "" && message.Attachments != "[]" {
				body = "Attachment"
			}
		}
	}
	return &SystemNotification{ID: event.InstanceID + ":" + message.ProtocolMsgID, Title: title, Subtitle: subtitle, Body: body, ConversationID: message.ProtocolConvID, MessageID: message.ProtocolMsgID, Timestamp: message.Timestamp}
}
