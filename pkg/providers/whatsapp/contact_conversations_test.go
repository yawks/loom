package whatsapp

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"testing"
)

func TestReconcileContactConversationsRepairsMissingLinksAndIsolatesProviders(t *testing.T) {
	if err := db.InitMockDatabase(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB, _ := db.DB.DB(); _ = sqlDB.Close(); db.DB = nil })
	w := NewWhatsAppProvider()
	w.config["_instance_id"] = "whatsapp-1"
	accounts := make(map[string]models.LinkedAccount)
	for _, instance := range []string{"whatsapp-1", "whatsapp-2"} {
		meta := models.MetaContact{DisplayName: "New group"}
		if err := db.DB.Create(&meta).Error; err != nil {
			t.Fatal(err)
		}
		account := models.LinkedAccount{ProviderInstanceID: instance, Protocol: "whatsapp", UserID: "123@g.us", Username: meta.DisplayName, MetaContactID: meta.ID, IsGroup: true}
		if err := db.DB.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		accounts[instance] = account
		db.ContactStore.UpsertLinkedAccount(account)
		message := models.Message{ProtocolConvID: core.BuildConvID(instance, account.UserID), ProtocolMsgID: instance + "-message", Body: "Already received"}
		// A NULL link models messages received before directory discovery while
		// keeping this fixture valid with foreign-key enforcement enabled.
		if err := db.DB.Omit("ConversationID").Create(&message).Error; err != nil {
			t.Fatal(err)
		}
	}
	for pass := 0; pass < 2; pass++ {
		if err := w.reconcileContactConversations(); err != nil {
			t.Fatal(err)
		}
		var conversations []models.Conversation
		if err := db.DB.Find(&conversations).Error; err != nil {
			t.Fatal(err)
		}
		if len(conversations) != 1 {
			t.Fatalf("conversations = %+v", conversations)
		}
		conv := conversations[0]
		own := accounts["whatsapp-1"]
		if conv.LinkedAccountID != own.ID || !conv.IsGroup || conv.GroupName != own.Username {
			t.Fatalf("conversation = %+v", conv)
		}
		if got := db.ContactStore.GetConversation(own.ID); got != conv.ProtocolConvID {
			t.Fatalf("cache mapping = %q", got)
		}
		if got := db.ContactStore.GetConversation(accounts["whatsapp-2"].ID); got != "" {
			t.Fatalf("foreign mapping published: %q", got)
		}
		for _, instance := range []string{"whatsapp-1", "whatsapp-2"} {
			var message models.Message
			if err := db.ForProvider(db.DB, instance).Messages().First(&message).Error; err != nil {
				t.Fatal(err)
			}
			expected := uint(0)
			if instance == "whatsapp-1" {
				expected = conv.ID
			}
			if message.ConversationID != expected || message.Body != "Already received" {
				t.Fatalf("%s message changed incorrectly: %+v", instance, message)
			}
		}
		// Existing user preferences must survive another reconciliation.
		if pass == 0 {
			if err := db.DB.Model(&conv).Updates(map[string]interface{}{"is_muted": true, "is_pinned": true}).Error; err != nil {
				t.Fatal(err)
			}
		} else if !conv.IsMuted || !conv.IsPinned {
			t.Fatal("conversation preferences lost")
		}
	}
	w.config["_instance_id"] = ""
	if err := w.reconcileContactConversations(); err == nil {
		t.Fatal("empty instance accepted")
	}
}

func TestReconcileContactConversationsDoesNotLetLegacyAccountsStealSearchResults(t *testing.T) {
	if err := db.InitMockDatabase(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB, _ := db.DB.DB(); _ = sqlDB.Close(); db.DB = nil })
	w := NewWhatsAppProvider()
	w.config["_instance_id"] = "whatsapp-1"

	accounts := make(map[string]models.LinkedAccount)
	conversations := make(map[string]models.Conversation)
	for _, instance := range []string{"whatsapp-1", "whatsapp-2"} {
		meta := models.MetaContact{DisplayName: "Searchable contact"}
		if err := db.DB.Create(&meta).Error; err != nil {
			t.Fatal(err)
		}
		account := models.LinkedAccount{MetaContactID: meta.ID, ProviderInstanceID: instance, Protocol: "whatsapp", UserID: "123@s.whatsapp.net"}
		if err := db.DB.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		accounts[instance] = account
		db.ContactStore.UpsertLinkedAccount(account)
		id := core.BuildConvID(instance, account.UserID)
		legacy := models.LinkedAccount{ProviderInstanceID: instance, Protocol: "whatsapp", UserID: id}
		// Old databases contain meta_contact_id=0; NULL reproduces the same
		// unlinked model without disabling foreign-key enforcement in this test.
		if err := db.DB.Omit("MetaContactID").Create(&legacy).Error; err != nil {
			t.Fatal(err)
		}
		conversation := models.Conversation{LinkedAccountID: legacy.ID, ProtocolConvID: id, IsPinned: true}
		if err := db.DB.Create(&conversation).Error; err != nil {
			t.Fatal(err)
		}
		conversations[instance] = conversation
		message := models.Message{ConversationID: conversation.ID, ProtocolConvID: id, ProtocolMsgID: instance + "-message", Body: "search needle"}
		if err := db.DB.Create(&message).Error; err != nil {
			t.Fatal(err)
		}
	}
	for pass := 0; pass < 2; pass++ {
		if err := w.reconcileContactConversations(); err != nil {
			t.Fatal(err)
		}
		for _, instance := range []string{"whatsapp-1", "whatsapp-2"} {
			var conversation models.Conversation
			before := conversations[instance]
			if err := db.DB.First(&conversation, before.ID).Error; err != nil {
				t.Fatal(err)
			}
			expected := before.LinkedAccountID
			if instance == "whatsapp-1" {
				expected = accounts[instance].ID
			}
			if conversation.LinkedAccountID != expected || !conversation.IsPinned {
				t.Fatalf("%s conversation changed incorrectly: %+v", instance, conversation)
			}
		}
		var count int64
		if err := db.DB.Model(&models.Message{}).
			Joins("JOIN conversations c ON c.id = messages.conversation_id").
			Joins("JOIN linked_accounts la ON la.id = c.linked_account_id").
			Joins("JOIN meta_contacts mc ON mc.id = la.meta_contact_id").
			Where("mc.id = ? AND messages.body LIKE ?", accounts["whatsapp-1"].MetaContactID, "%needle%").
			Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("searchable messages = %d, want 1", count)
		}
		if pass == 0 {
			// A namespaced alias must also stay excluded if it subsequently
			// acquires a meta-contact during directory synchronization.
			if err := db.DB.Model(&models.LinkedAccount{}).
				Where("id = ?", conversations["whatsapp-1"].LinkedAccountID).
				Update("meta_contact_id", accounts["whatsapp-1"].MetaContactID).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
}
