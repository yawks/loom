package deltachat

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Loom/pkg/db"
	"Loom/pkg/models"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
	"gorm.io/gorm"
)

func writeAvatar(t *testing.T, path string, pixel color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.SetRGBA(0, 0, pixel)
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buffer.Bytes())
}

func TestChatAvatarPersistsUpdatesAndRemovalWithoutCrossingProviders(t *testing.T) {
	store := db.ContactStore
	database := testDatabase(t)
	db.ContactStore = store
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	p := newTestProvider()
	p.directory = t.TempDir()
	path := filepath.Join(p.directory, "avatar.png")
	expected := writeAvatar(t, path, color.RGBA{R: 255, A: 255})
	foreignMeta := models.MetaContact{DisplayName: "Other", AvatarURL: "foreign-avatar"}
	if err := database.Create(&foreignMeta).Error; err != nil {
		t.Fatal(err)
	}
	foreign := models.LinkedAccount{MetaContactID: foreignMeta.ID, ProviderInstanceID: "deltachat-2",
		Protocol: "deltachat", UserID: "10", AvatarURL: "foreign-avatar"}
	if err := database.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Callback().Query().After("gorm:query").Register("assert_avatar_scope", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]models.LinkedAccount); ok {
			for _, row := range *rows {
				if row.ProviderInstanceID != p.instanceID {
					t.Error("loaded another provider's avatar as work")
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	item := &dc.ChatListItemFetchResultChatListItem{Id: 10, Name: "Alice", ChatType: dc.ChatTypeSingle, AvatarPath: &path}
	assertAvatar := func(expected string) {
		t.Helper()
		if _, err := p.persistChats([]*dc.ChatListItemFetchResultChatListItem{item}); err != nil {
			t.Fatal(err)
		}
		var account models.LinkedAccount
		if err := db.ForProvider(database, p.instanceID).LinkedAccounts().Where("user_id = ?", "chat-10").First(&account).Error; err != nil {
			t.Fatal(err)
		}
		var meta models.MetaContact
		if err := database.First(&meta, account.MetaContactID).Error; err != nil {
			t.Fatal(err)
		}
		cached, ok := store.FindByProviderUser(p.instanceID, "chat-10")
		if account.AvatarURL != expected || meta.AvatarURL != expected || !ok || cached.AvatarURL != expected {
			t.Fatal("avatar missing or stale in the database/contact cache")
		}
		// Primary-key reads here deliberately verify, rather than enumerate, the
		// foreign fixture. Provider background queries above must stay scoped.
		var untouched models.LinkedAccount
		database.First(&untouched, foreign.ID)
		if untouched.AvatarURL != "foreign-avatar" {
			t.Fatal("changed another provider's avatar")
		}
		var untouchedMeta models.MetaContact
		database.First(&untouchedMeta, foreignMeta.ID)
		if untouchedMeta.AvatarURL != "foreign-avatar" {
			t.Fatal("changed another provider's meta-contact avatar")
		}
	}
	assertAvatar(expected)
	expected = writeAvatar(t, path, color.RGBA{B: 255, A: 255})
	assertAvatar(expected) // Replacement at the same path must not stay stale.
	missing := filepath.Join(p.directory, "missing.png")
	item.AvatarPath = &missing
	assertAvatar(expected) // Transient read failure must retain the cached photo.
	item.AvatarPath = nil
	assertAvatar("") // Explicitly absent photo must clear both stores.
}

func TestAvatarReaderRejectsInvalidOrExternalFiles(t *testing.T) {
	p := newTestProvider()
	p.directory = t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.png")
	writeAvatar(t, outside, color.RGBA{A: 255})
	link := filepath.Join(p.directory, "linked.png")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	text := filepath.Join(p.directory, "not-an-image.png")
	if err := os.WriteFile(text, []byte("not an image"), 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(p.directory, "too-large.png")
	if err := os.WriteFile(large, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, maxAvatarBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, link, text, large, p.directory, filepath.Join(p.directory, "missing")} {
		if avatar, err := p.avatarDataURL(&path); err == nil || avatar != "" {
			t.Fatalf("accepted unsafe avatar %q", path)
		}
	}
	if avatar, err := p.avatarDataURL(nil); err != nil || avatar != "" {
		t.Fatal("absence of an avatar should not be an error")
	}
}

func TestGetContactsExposesCanonicalAvatarInsteadOfLocalPath(t *testing.T) {
	p := newTestProvider()
	p.directory = t.TempDir()
	path := filepath.Join(p.directory, "photo.png")
	expected := writeAvatar(t, path, color.RGBA{G: 255, A: 255})
	p.ctx = context.Background()
	p.account = 7
	f := &fakeTransport{handle: func(method string, params []any) (any, error) {
		switch method {
		case "get_chatlist_entries":
			if *params[1].(*uint32)&dc.ChatListFlagArchivedOnly != 0 {
				return []uint32{}, nil
			}
			return []uint32{10}, nil
		case "get_chatlist_items_by_entries":
			return map[string]any{"10": &dc.ChatListItemFetchResultChatListItem{Id: 10, Name: "Alice", ChatType: dc.ChatTypeSingle, AvatarPath: &path}}, nil
		default:
			t.Fatalf("unexpected method %s", method)
			return nil, nil
		}
	}}
	p.rpc = &dc.Rpc{Context: p.ctx, Transport: f}
	contacts, err := p.GetContacts()
	if err != nil || len(contacts) != 1 || contacts[0].AvatarURL != expected {
		t.Fatalf("missing canonical avatar: %+v %v", contacts, err)
	}
	if strings.Contains(contacts[0].AvatarURL, p.directory) {
		t.Fatal("local core file path exposed to the UI")
	}
}

func TestContactPhotoChangeSchedulesMetadataRefreshForOwningInstance(t *testing.T) {
	for _, account := range []uint32{7, 99} {
		p := newTestProvider()
		ctx, cancel := context.WithCancel(context.Background())
		f := &fakeTransport{handle: func(method string, _ []any) (any, error) {
			if method != "get_next_event" {
				t.Fatalf("unexpected method %s", method)
			}
			cancel()
			return map[string]any{"contextId": account, "event": map[string]any{"kind": "ContactsChanged", "contactId": 123}}, nil
		}}
		p.wg.Add(1)
		p.eventLoop(ctx, &dc.Rpc{Context: ctx, Transport: f}, 7)
		if p.dirty[0] != (account == 7) {
			t.Fatal("contact photo change was ignored or crossed an engine account boundary")
		}
		if _, mistakenChatID := p.dirty[123]; mistakenChatID {
			t.Fatal("contact ID was interpreted as a conversation ID")
		}
	}
}
