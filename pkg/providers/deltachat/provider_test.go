package deltachat

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type fakeTransport struct {
	calls  []string
	handle func(string, []any) (any, error)
}

func (f *fakeTransport) Call(ctx context.Context, method string, params ...any) error {
	return f.CallResult(ctx, nil, method, params...)
}
func (f *fakeTransport) CallResult(ctx context.Context, result any, method string, params ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.calls = append(f.calls, method)
	value, err := f.handle(method, params)
	if err != nil || result == nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

func TestRestoreUsesExistingProfileWithoutReimport(t *testing.T) {
	f := &fakeTransport{handle: func(method string, _ []any) (any, error) {
		switch method {
		case "get_all_account_ids":
			return []uint32{7}, nil
		case "is_configured":
			return true, nil
		default:
			t.Fatalf("unexpected call %s", method)
			return nil, nil
		}
	}}
	rpc := &dc.Rpc{Context: context.Background(), Transport: f}
	id, err := restoreProfile(rpc, core.ProviderConfig{"backup_path": "/missing-backup"}, "unused")
	if err != nil || id != 7 {
		t.Fatalf("id=%d err=%v", id, err)
	}
}

func TestRestoreRequiresBackupRatherThanCreatingNewIdentity(t *testing.T) {
	f := &fakeTransport{handle: func(method string, _ []any) (any, error) {
		if method != "get_all_account_ids" {
			t.Fatalf("unexpected %s", method)
		}
		return []uint32{}, nil
	}}
	_, err := restoreProfile(&dc.Rpc{Context: context.Background(), Transport: f}, core.ProviderConfig{}, "")
	if err == nil || !strings.Contains(err.Error(), "existing profile") {
		t.Fatalf("expected backup requirement: %v", err)
	}
	if !reflect.DeepEqual(f.calls, []string{"get_all_account_ids"}) {
		t.Fatal(f.calls)
	}
}

func TestRestoreImportsBackupAndRemovesPartialAccountOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "wrong-password"}[fail], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile.tar")
			if err := os.WriteFile(path, []byte("test backup"), 0600); err != nil {
				t.Fatal(err)
			}
			f := &fakeTransport{handle: func(method string, params []any) (any, error) {
				switch method {
				case "get_all_account_ids":
					return []uint32{}, nil
				case "add_account":
					return uint32(9), nil
				case "import_backup":
					if params[0] != uint32(9) || params[1] != path || *params[2].(*string) != "secret" {
						t.Fatal("wrong import parameters")
					}
					if fail {
						return nil, errors.New("bad password")
					}
					return nil, nil
				case "is_configured":
					return true, nil
				case "remove_account":
					return nil, nil
				default:
					t.Fatalf("unexpected %s", method)
					return nil, nil
				}
			}}
			id, err := restoreProfile(&dc.Rpc{Context: context.Background(), Transport: f}, core.ProviderConfig{"backup_path": path}, "secret")
			if fail {
				if err == nil || f.calls[len(f.calls)-1] != "remove_account" {
					t.Fatalf("partial account retained: %v %v", f.calls, err)
				}
			} else if err != nil || id != 9 {
				t.Fatalf("id=%d err=%v", id, err)
			}
			if data, _ := os.ReadFile(path); string(data) != "test backup" {
				t.Fatal("source backup modified")
			}
		})
	}
}

func TestInitErasesOneShotPasswordEvenWhenValidationFails(t *testing.T) {
	config := core.ProviderConfig{"_instance_id": "../escape", "backup_passphrase": "secret"}
	if err := NewProvider().Init(config); err == nil {
		t.Fatal("unsafe instance accepted")
	}
	if _, ok := config["backup_passphrase"]; ok {
		t.Fatal("backup password retained")
	}
}

func testDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "loom.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = database.AutoMigrate(&models.MetaContact{}, &models.LinkedAccount{}, &models.Conversation{}, &models.Message{}, &models.ParticipantProfile{}); err != nil {
		t.Fatal(err)
	}
	old, store := db.DB, db.ContactStore
	db.DB = database
	db.ContactStore = nil
	t.Cleanup(func() { db.DB, db.ContactStore = old, store; sql, _ := database.DB(); _ = sql.Close() })
	return database
}

func newTestProvider() *Provider {
	p := NewProvider()
	p.instanceID = "deltachat-1"
	return p
}

func TestCanonicalMessageUsesNamespacedIDsAndPreservesQuotes(t *testing.T) {
	p := newTestProvider()
	p.directory = t.TempDir()
	path := filepath.Join(p.directory, "blob", "picture.png")
	mime, name := "image/png", "photo.png"
	var quote dc.MessageQuote = &dc.MessageQuoteWithMessage{MessageId: 40, ChatId: 10, Text: "previous", AuthorDisplayName: "Alice"}
	m := p.canonicalMessage(dc.Message{Id: 42, ChatId: 10, FromId: 11, Sender: dc.Contact{DisplayName: "Bob"}, Text: "hello", Timestamp: 100,
		Quote: &quote, File: &path, FileName: &name, FileMime: &mime, DownloadState: dc.DownloadStateDone, DimensionsWidth: 640, DimensionsHeight: 480})
	if m.ProtocolMsgID != "deltachat-1::msg-42" || m.ProtocolConvID != "deltachat-1::10" || *m.QuotedMessageID != "deltachat-1::msg-40" || m.QuotedSenderName != "Alice" {
		t.Fatalf("%+v", m)
	}
	var attachments []models.Attachment
	if err := json.Unmarshal([]byte(m.Attachments), &attachments); err != nil || len(attachments) != 1 || attachments[0].Width != 640 {
		t.Fatalf("%s %v", m.Attachments, err)
	}
	outside := "/etc/passwd"
	m = p.canonicalMessage(dc.Message{File: &outside, DownloadState: dc.DownloadStateDone})
	if m.Attachments != "[]" {
		t.Fatal("exposed a file outside the core profile")
	}
}

func TestIdentifiersRejectOtherInstances(t *testing.T) {
	p := newTestProvider()
	for _, value := range []string{"deltachat-2::10", "other::10", "0", "-1", "bad"} {
		if _, err := p.parseID(value, false); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	if id, err := p.parseID("deltachat-1::msg-42", true); err != nil || id != 42 {
		t.Fatalf("%d %v", id, err)
	}
}

func TestBatchUpsertIsIdempotentAndScoped(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	other := models.Message{ProtocolConvID: "deltachat-2::10", ProtocolMsgID: "deltachat-2::msg-42", Body: "private"}
	if err := database.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Callback().Query().After("gorm:query").Register("assert_scope", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]models.Message); ok {
			for _, row := range *rows {
				if strings.HasPrefix(row.ProtocolConvID, "deltachat-2::") {
					t.Error("read other provider as work")
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	m := p.canonicalMessage(dc.Message{Id: 42, ChatId: 10, Text: "one", Timestamp: 100})
	changed, err := p.persistMessages([]models.Message{m}, nil)
	if err != nil || len(changed) != 1 {
		t.Fatalf("%v %v", changed, err)
	}
	changed, err = p.persistMessages([]models.Message{m}, nil)
	if err != nil || len(changed) != 0 {
		t.Fatalf("not idempotent: %v %v", changed, err)
	}
	m.Body = "two"
	if _, err = p.persistMessages([]models.Message{m}, nil); err != nil {
		t.Fatal(err)
	}
	var loaded models.Message
	if err = database.First(&loaded, other.ID).Error; err != nil || loaded.Body != "private" {
		t.Fatal("other provider mutated")
	}
	var count int64
	database.Model(&models.Message{}).Count(&count)
	if count != 2 {
		t.Fatalf("duplicates: %d", count)
	}
	if _, err = p.persistMessages([]models.Message{other}, nil); err == nil {
		t.Fatal("cross-provider write accepted")
	}
}

func TestSyncImportsOldHistoryArchivedChatsAndPreservesUnread(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.ctx = ctx
	p.account = 7
	f := &fakeTransport{handle: func(method string, params []any) (any, error) {
		if params[0] != uint32(7) {
			t.Fatalf("wrong engine account: %v", params)
		}
		switch method {
		case "get_chatlist_entries":
			if *params[1].(*uint32)&dc.ChatListFlagArchivedOnly != 0 {
				return []uint32{11}, nil
			}
			return []uint32{10}, nil
		case "get_chatlist_items_by_entries":
			out := map[string]any{}
			for _, id := range params[1].([]uint32) {
				out[number(id)] = &dc.ChatListItemFetchResultChatListItem{Id: id, Name: "Existing chat", ChatType: dc.ChatTypeSingle, IsEncrypted: true}
			}
			return out, nil
		case "get_message_ids":
			return []uint32{params[1].(uint32) + 100}, nil
		case "get_messages":
			id := params[1].([]uint32)[0]
			return map[string]any{number(id): &dc.MessageLoadResultMessage{Id: id, ChatId: id - 100, Text: "old backup message", Timestamp: 1, State: dc.MsgStateInFresh}}, nil
		default:
			t.Fatalf("unexpected %s", method)
			return nil, nil
		}
	}}
	p.rpc = &dc.Rpc{Context: ctx, Transport: f}
	if err := p.SyncHistory(time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var count int64
	database.Model(&models.Message{}).Count(&count)
	if count != 2 {
		t.Fatalf("lost imported history: %d", count)
	}
	found := 0
	for len(p.events) > 0 {
		event := <-p.events
		if err := core.ValidateProviderEventOwnership(p.instanceID, event); err != nil {
			t.Fatal(err)
		}
		if batch, ok := event.(core.MessageBatchEvent); ok {
			if !batch.IsHistorical || !batch.ForceUnread || batch.ForceRead {
				t.Fatalf("wrong read policy: %+v", batch)
			}
			found++
		}
	}
	if found != 2 {
		t.Fatalf("missing batches: %d", found)
	}
	if err := p.SyncHistory(time.Time{}); err != nil {
		t.Fatal(err)
	}
	for len(p.events) > 0 {
		if _, ok := (<-p.events).(core.MessageBatchEvent); ok {
			t.Fatal("unchanged history reemitted")
		}
	}
}

func TestReconciliationClearsOnlyThisProvider(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	rows := []models.Message{
		{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(41), Body: "expired", Attachments: "secret"},
		{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(42), Body: "keep"},
		{ProtocolConvID: "deltachat-2::10", ProtocolMsgID: "deltachat-2::msg-41", Body: "other"},
	}
	if err := database.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.reconcileDeleted(context.Background(), []chatSnapshot{{p.convID(10), []uint32{42}, rows[2].ID}}); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []string{"", "keep", "other"} {
		var m models.Message
		if err := database.First(&m, rows[i].ID).Error; err != nil {
			t.Fatal(err)
		}
		if m.Body != expected || m.IsDeleted != (i == 0) {
			t.Fatalf("%+v", m)
		}
	}
}

func TestEngineSmoke(t *testing.T) {
	path := os.Getenv("LOOM_DELTACHAT_ENGINE")
	if path == "" {
		t.Skip("set LOOM_DELTACHAT_ENGINE to test the real pinned engine")
	}
	p := newTestProvider()
	p.directory = t.TempDir()
	p.config = core.ProviderConfig{"engine_path": path}
	if err := p.open(); err != nil {
		t.Fatal(err)
	}
	defer p.closeTransport()
	rpc, _, cancel, err := p.session(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	accounts, err := rpc.GetAllAccountIds()
	if err != nil || len(accounts) != 0 {
		t.Fatalf("temporary engine accounts=%v error=%v", accounts, err)
	}
}

func TestReadStateTransitionIsEmittedWithoutContentChange(t *testing.T) {
	testDatabase(t)
	p := newTestProvider()
	m := p.canonicalMessage(dc.Message{Id: 42, ChatId: 10, Text: "same text", Timestamp: 100})
	if _, err := p.persistMessages([]models.Message{m}, map[string]bool{m.ProtocolMsgID: true}); err != nil {
		t.Fatal(err)
	}
	changed, err := p.persistMessages([]models.Message{m}, map[string]bool{m.ProtocolMsgID: false})
	if err != nil || len(changed) != 1 {
		t.Fatalf("lost remote read transition: %v %v", changed, err)
	}
	changed, err = p.persistMessages([]models.Message{m}, map[string]bool{m.ProtocolMsgID: false})
	if err != nil || len(changed) != 0 {
		t.Fatal("read transition repeated")
	}
}

func TestMetadataBatchReusesRecordsAndDoesNotReadOtherProvider(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	other := models.LinkedAccount{ProviderInstanceID: "deltachat-2", UserID: "10", Username: "private"}
	if err := database.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Callback().Query().After("gorm:query").Register("assert_accounts_scope", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]models.LinkedAccount); ok {
			for _, row := range *rows {
				if row.ProviderInstanceID != "deltachat-1" {
					t.Error("read foreign provider account")
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	items := []*dc.ChatListItemFetchResultChatListItem{
		{Id: 10, Name: "Alice", ChatType: dc.ChatTypeSingle},
		{Id: 11, Name: "Group", ChatType: dc.ChatTypeGroup},
	}
	first, err := p.persistChats(items)
	if err != nil {
		t.Fatal(err)
	}
	items[0].Name = "Alice updated"
	second, err := p.persistChats(items)
	if err != nil || first[10].ID != second[10].ID {
		t.Fatalf("unstable conversations: %v", err)
	}
	for model, want := range map[any]int64{&models.MetaContact{}: 2, &models.LinkedAccount{}: 3, &models.Conversation{}: 2} {
		var count int64
		database.Model(model).Count(&count)
		if count != want {
			t.Fatalf("%T count=%d want=%d", model, count, want)
		}
	}
	var loaded models.LinkedAccount
	database.First(&loaded, other.ID)
	if loaded.Username != "private" {
		t.Fatal("foreign account mutated")
	}
}

func TestReconciliationProtectsRowsWrittenAfterSnapshot(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	old := models.Message{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(41), Body: "old"}
	if err := database.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	newMessage := models.Message{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(42), Body: "concurrent send"}
	if err := database.Create(&newMessage).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.reconcileDeleted(context.Background(), []chatSnapshot{{p.convID(10), nil, old.ID}}); err != nil {
		t.Fatal(err)
	}
	var loaded models.Message
	database.First(&loaded, newMessage.ID)
	if loaded.IsDeleted || loaded.Body != "concurrent send" {
		t.Fatal("deleted a concurrent send")
	}
}

func TestSendUsesOfficialEngineOnceAndRejectsPlaintextChats(t *testing.T) {
	for _, encrypted := range []bool{true, false} {
		t.Run(map[bool]string{true: "encrypted", false: "plaintext"}[encrypted], func(t *testing.T) {
			p := newTestProvider()
			p.ctx = context.Background()
			p.account = 7
			sends := 0
			f := &fakeTransport{handle: func(method string, _ []any) (any, error) {
				switch method {
				case "get_chatlist_items_by_entries":
					return map[string]any{"10": &dc.ChatListItemFetchResultChatListItem{Id: 10, IsEncrypted: encrypted}}, nil
				case "send_msg":
					sends++
					return uint32(42), nil
				case "get_message":
					return nil, errors.New("engine interrupted after send")
				default:
					t.Fatalf("unexpected %s", method)
					return nil, nil
				}
			}}
			p.rpc = &dc.Rpc{Context: p.ctx, Transport: f}
			m, err := p.SendMessage(p.convID(10), "hello", nil, nil)
			if encrypted {
				if err != nil || sends != 1 || m.ProtocolMsgID != p.msgID(42) {
					t.Fatalf("send result %+v %v count=%d", m, err, sends)
				}
			} else if err == nil || sends != 0 {
				t.Fatal("plaintext send was accepted")
			}
		})
	}
}
