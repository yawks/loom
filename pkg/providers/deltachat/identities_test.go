package deltachat

import (
	"testing"
	"time"

	"Loom/pkg/db"
	"Loom/pkg/models"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
)

func TestChatContactCollisionMigratesAccountAndRepairsSenderProfile(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	meta := models.MetaContact{DisplayName: "Aneeta"}
	if err := database.Create(&meta).Error; err != nil {
		t.Fatal(err)
	}
	account := models.LinkedAccount{MetaContactID: meta.ID, Protocol: "deltachat", ProviderInstanceID: p.instanceID, UserID: "12", Username: "Aneeta"}
	if err := database.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	conversation := models.Conversation{LinkedAccountID: account.ID, ProtocolConvID: p.convID(12)}
	if err := database.Create(&conversation).Error; err != nil {
		t.Fatal(err)
	}
	profiles := []models.ParticipantProfile{
		{ProviderInstanceID: p.instanceID, UserID: "12", DisplayName: "Aneeta", RefreshedAt: time.Now()},
		{ProviderInstanceID: "deltachat-2", UserID: "12", DisplayName: "Other person", RefreshedAt: time.Now()},
	}
	if err := database.Create(&profiles).Error; err != nil {
		t.Fatal(err)
	}
	chats, err := p.persistChats([]*dc.ChatListItemFetchResultChatListItem{{Id: 12, Name: "Aneeta", ChatType: dc.ChatTypeSingle}})
	if err != nil {
		t.Fatal(err)
	}
	if chats[12].ID != conversation.ID || chats[12].LinkedAccountID != account.ID {
		t.Fatal("migration lost conversation links")
	}
	var migrated models.LinkedAccount
	if err := database.First(&migrated, account.ID).Error; err != nil {
		t.Fatal(err)
	}
	if migrated.UserID != "chat-12" || migrated.Username != "Aneeta" {
		t.Fatalf("incorrect migration: %+v", migrated)
	}
	msg := p.canonicalMessage(dc.Message{Id: 62, ChatId: 13, FromId: 12, Sender: dc.Contact{Id: 12, DisplayName: "Parine"}, Text: "message", Timestamp: 100})
	if _, err = p.persistMessages([]models.Message{msg}, nil); err != nil {
		t.Fatal(err)
	}
	// Reproduce a poisoned display cache even when history is unchanged.
	if err := database.Model(&models.ParticipantProfile{}).Where("provider_instance_id = ? AND user_id = ?", p.instanceID, "12").
		Update("display_name", "Aneeta").Error; err != nil {
		t.Fatal(err)
	}
	changed, err := p.persistMessages([]models.Message{msg}, nil)
	if err != nil || len(changed) != 0 {
		t.Fatalf("unchanged history: %v %v", changed, err)
	}
	var repaired models.ParticipantProfile
	if err := database.Where("provider_instance_id = ? AND user_id = ?", p.instanceID, "12").First(&repaired).Error; err != nil {
		t.Fatal(err)
	}
	if repaired.DisplayName != "Parine" {
		t.Fatalf("sender still misidentified: %s", repaired.DisplayName)
	}
	var foreign models.ParticipantProfile
	database.Where("provider_instance_id = ? AND user_id = ?", "deltachat-2", "12").First(&foreign)
	if foreign.DisplayName != "Other person" {
		t.Fatal("modified another instance's identity")
	}
	var count int64
	db.ForProvider(database, p.instanceID).LinkedAccounts().Where("user_id = ?", "12").Count(&count)
	if count != 0 {
		t.Fatal("chat still collides with contact")
	}
}
