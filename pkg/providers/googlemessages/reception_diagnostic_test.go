package googlemessages

import (
	"Loom/pkg/core"
	"context"
	"os"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// Explicit, read-only relay diagnostic: no message contents, identifiers,
// credentials, database writes or session persistence.
func TestLiveReceptionDiagnostic(t *testing.T) {
	if os.Getenv("LOOM_GMESSAGES_RECEPTION_DIAGNOSTIC") != "1" {
		t.Skip("requires explicit live diagnostic opt-in")
	}
	p := NewProvider()
	if err := p.Init(core.ProviderConfig{"_instance_id": "googlemessages-1"}); err != nil {
		t.Fatal(err)
	}
	p.client.SetEventHandler(func(any) {})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := p.client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer p.client.Disconnect()
	response, err := p.client.ListConversations(ctx, &gmproto.ListConversationsRequest{Count: 10, Folder: gmproto.ListConversationsRequest_INBOX})
	if err != nil {
		t.Fatal(err)
	}
	missing := 0
	for _, conversation := range response.GetConversations() {
		if conversation.GetConversationID() == "" {
			missing++
		}
	}
	t.Logf("conversations=%d missing_top_level_id=%d", len(response.GetConversations()), missing)
	if len(response.GetConversations()) == 0 || missing != 0 {
		t.Fatal("relay did not return usable conversation IDs")
	}
	messages, err := p.client.FetchMessages(ctx, response.GetConversations()[0].GetConversationID(), 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	var missingMessageIDs int
	var newest time.Time
	for _, message := range messages.GetMessages() {
		if message.GetMessageID() == "" || message.GetConversationID() == "" {
			missingMessageIDs++
		}
		if timestamp := time.UnixMicro(message.GetTimestamp()); timestamp.After(newest) {
			newest = timestamp
		}
	}
	t.Logf("messages=%d missing_ids=%d newest=%s", len(messages.GetMessages()), missingMessageIDs, newest.UTC().Format(time.RFC3339))
	if missingMessageIDs != 0 {
		t.Fatal("relay did not return usable message IDs")
	}
}
