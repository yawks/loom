package googlemessages

import (
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"
)

// Exercise the actual encrypted libgm decoder, not a provider-side fallback:
// IDs must be restored before libgm deduplicates and dispatches live updates.
func TestRelayRestoresNestedIDsBeforeDispatch(t *testing.T) {
	p := NewProvider()
	p.instance = "googlemessages-1"
	p.auth = libgm.NewAuthData()
	p.newClientLocked()
	var conversations []*gmproto.Conversation
	var messages []*libgm.WrappedMessage
	p.client.SetEventHandler(func(event any) {
		switch event := event.(type) {
		case *gmproto.Conversation:
			conversations = append(conversations, event)
		case *libgm.WrappedMessage:
			messages = append(messages, event)
		}
	})
	deliver := func(update *gmproto.UpdateEvents) {
		t.Helper()
		body, err := proto.Marshal(update)
		if err != nil {
			t.Fatal(err)
		}
		encrypted, err := p.auth.RequestCrypto.Encrypt(body)
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := proto.Marshal(&gmproto.RPCMessageData{
			Action: gmproto.ActionType_GET_UPDATES, EncryptedData: encrypted,
		})
		if err != nil {
			t.Fatal(err)
		}
		p.client.HandleRPCMsg(&gmproto.IncomingRPCMessage{
			BugleRoute: gmproto.BugleRoute_DataEvent, MessageData: envelope,
		})
	}
	deliver(&gmproto.UpdateEvents{Event: &gmproto.UpdateEvents_ConversationEvent{
		ConversationEvent: &gmproto.ConversationEvent{Data: []*gmproto.Conversation{
			{SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "chat"},
				LatestMessageAnotherID: &gmproto.AnotherMessageID{MessageID: "second"}},
		}},
	}})
	deliver(&gmproto.UpdateEvents{Event: &gmproto.UpdateEvents_MessageEvent{
		MessageEvent: &gmproto.MessageEvent{Data: []*gmproto.Message{
			{SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "chat"}, AnotherMessageID: &gmproto.AnotherMessageID{MessageID: "first"}},
			{SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "chat"}, AnotherMessageID: &gmproto.AnotherMessageID{MessageID: "second"}},
		}},
	}})
	if len(conversations) != 1 || conversations[0].GetConversationID() != "chat" || conversations[0].GetLatestMessageID() != "second" {
		t.Fatalf("conversation nested IDs were not restored: %+v", conversations)
	}
	if len(messages) != 2 {
		t.Fatalf("dispatched %d messages, want both messages in the same update", len(messages))
	}
	for i, id := range []string{"first", "second"} {
		if messages[i].IsOld {
			t.Fatal("live message marked old")
		}
		canonical := p.toModelMessage(messages[i].Message, "", "")
		if canonical.ProtocolMsgID != id || canonical.ProtocolConvID != "googlemessages-1::chat" {
			t.Fatalf("message %d lost canonical IDs: %+v", i, canonical)
		}
	}
}
