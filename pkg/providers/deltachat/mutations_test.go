package deltachat

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"Loom/pkg/core"
	"Loom/pkg/models"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
	"gorm.io/gorm"
)

func TestEditAndDeleteOwnMessageUseRemoteAPIsAndPersistCanonicalState(t *testing.T) {
	database := testDatabase(t)
	p := newTestProvider()
	p.ctx, p.account = context.Background(), 7
	message := models.Message{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(42), Body: "old",
		SenderID: "1", IsFromMe: true, Attachments: `[{"type":"document","fileName":"keep.txt"}]`}
	foreign := models.Message{ProtocolConvID: "deltachat-2::10", ProtocolMsgID: "deltachat-2::msg-42", Body: "private"}
	if err := database.Create(&message).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Callback().Query().After("gorm:query").Register("assert_mutation_scope", func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*models.Message); ok && row.ID == foreign.ID {
			t.Error("provider read a foreign message as mutation work")
		}
	}); err != nil {
		t.Fatal(err)
	}
	const input = `https://www.allocine.fr/film/fichefilm\_gen\_cfilm=285584.html`
	const want = "https://www.allocine.fr/film/fichefilm_gen_cfilm=285584.html"
	edits, deletes := 0, 0
	f := &fakeTransport{handle: func(method string, params []any) (any, error) {
		if params[0] != uint32(7) {
			t.Fatal("wrong engine account")
		}
		switch method {
		case "get_message":
			if params[1] != uint32(42) {
				t.Fatal("wrong message")
			}
			return dc.Message{Id: 42, ChatId: 10, FromId: dc.ContactSelf, ShowPadlock: true, Text: "old"}, nil
		case "send_edit_request":
			edits++
			if params[1] != uint32(42) || params[2] != want {
				t.Fatalf("incorrect edit parameters: %v", params)
			}
			return nil, nil
		case "delete_messages_for_all":
			deletes++
			if !reflect.DeepEqual(params[1], []uint32{42}) {
				t.Fatal("wrong deletion target")
			}
			return nil, nil
		default:
			t.Fatalf("unexpected method %s (local-only deletion is not acceptable)", method)
			return nil, nil
		}
	}}
	p.rpc = &dc.Rpc{Context: p.ctx, Transport: f}
	updated, err := p.EditMessage(p.convID(10), p.msgID(42), input)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != message.ID || updated.Body != want || !updated.IsEdited || updated.EditedTimestamp == nil || updated.Attachments != message.Attachments {
		t.Fatalf("incorrect canonical edit: %+v", updated)
	}
	if err = p.DeleteMessage(p.convID(10), p.msgID(42)); err != nil {
		t.Fatal(err)
	}
	// Deliberate test-only verification uses a slice, not the provider's
	// single-row query contract checked by the callback above.
	var rows []models.Message
	if err = database.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || !rows[0].IsDeleted || rows[0].Body != "" || rows[0].Attachments != "[]" || rows[0].DeletedTimestamp == nil {
		t.Fatalf("decrypted content not cleared: %+v", rows)
	}
	if rows[1].Body != "private" || rows[1].IsDeleted || rows[1].IsEdited {
		t.Fatal("foreign message modified")
	}
	if edits != 1 || deletes != 1 {
		t.Fatalf("mutation unexpectedly retried: edits=%d deletes=%d", edits, deletes)
	}
	for range 2 {
		event, ok := (<-p.events).(core.MessageEvent)
		if !ok || !event.IsUpdate || core.ValidateProviderEventOwnership(p.instanceID, event) != nil {
			t.Fatalf("invalid update event: %+v", event)
		}
	}
}

func TestMessageMutationsRejectInvalidTargetsAndPreserveLocalStateOnRemoteFailure(t *testing.T) {
	for _, operation := range []string{"edit", "delete"} {
		for _, scenario := range []string{"other-instance-message", "other-instance-chat", "wrong-chat", "wrong-message", "received", "system", "unencrypted", "remote-error"} {
			t.Run(operation+"/"+scenario, func(t *testing.T) {
				database := testDatabase(t)
				p := newTestProvider()
				p.ctx, p.account = context.Background(), 7
				stored := models.Message{ProtocolConvID: p.convID(10), ProtocolMsgID: p.msgID(42), Body: "unchanged", IsFromMe: true}
				if err := database.Create(&stored).Error; err != nil {
					t.Fatal(err)
				}
				chat, message := p.convID(10), p.msgID(42)
				loaded := dc.Message{Id: 42, ChatId: 10, FromId: dc.ContactSelf, ShowPadlock: true}
				switch scenario {
				case "other-instance-message":
					message = "deltachat-2::msg-42"
				case "other-instance-chat":
					chat = "deltachat-2::10"
				case "wrong-chat":
					loaded.ChatId = 99
				case "wrong-message":
					loaded.Id = 99
				case "received":
					loaded.FromId = 11
				case "system":
					loaded.IsInfo = true
				case "unencrypted":
					loaded.ShowPadlock = false
				}
				mutations := 0
				f := &fakeTransport{handle: func(method string, _ []any) (any, error) {
					if method == "get_message" {
						return loaded, nil
					}
					mutations++
					return nil, errors.New("remote failure")
				}}
				p.rpc = &dc.Rpc{Context: p.ctx, Transport: f}
				var err error
				if operation == "edit" {
					_, err = p.EditMessage(chat, message, "new")
				} else {
					err = p.DeleteMessage(chat, message)
				}
				if err == nil {
					t.Fatal("unsafe or failed mutation reported success")
				}
				wantCalls := 0
				if scenario == "remote-error" {
					wantCalls = 1
				}
				if mutations != wantCalls {
					t.Fatalf("unsafe mutation or automatic retry: %d calls", mutations)
				}
				var unchanged models.Message
				database.First(&unchanged, stored.ID)
				if unchanged.Body != "unchanged" || unchanged.IsEdited || unchanged.IsDeleted || len(p.events) != 0 {
					t.Fatal("failed mutation changed canonical state")
				}
			})
		}
	}
}

func TestMutationCapabilitiesMatchImplementedOperations(t *testing.T) {
	caps := NewProvider().GetCapabilities()
	if !caps.SupportsEditMessage || !caps.SupportsDeleteMessage {
		t.Fatal("edit/delete capabilities missing")
	}
	if caps.SupportsReactions || caps.SupportsThreads {
		t.Fatal("unimplemented operations were enabled")
	}
}
