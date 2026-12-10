package whatsapp

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"Loom/pkg/core"
	"Loom/pkg/models"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"
)

func TestCanonicalWhatsAppPollSupportsCurrentVariants(t *testing.T) {
	creation := &waE2E.PollCreationMessage{
		Name:                   proto.String("Lunch?"),
		Options:                []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Pizza")}, {OptionName: proto.String("Sushi")}},
		SelectableOptionsCount: proto.Uint32(1),
	}
	for name, message := range map[string]*waE2E.Message{
		"v1": {PollCreationMessage: creation},
		"v2": {PollCreationMessageV2: creation},
		"v3": {PollCreationMessageV3: creation},
		"v4": {PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: creation}}},
		"v5": {PollCreationMessageV5: creation},
		"v6": {PollCreationMessageV6: creation},
	} {
		t.Run(name, func(t *testing.T) {
			poll := canonicalWhatsAppPoll(message)
			if poll == nil || poll.Question != "Lunch?" || poll.MaxSelections != 1 || len(poll.Options) != 2 {
				t.Fatalf("unexpected canonical poll: %+v", poll)
			}
			hash := sha256.Sum256([]byte("Pizza"))
			if poll.Options[0].ID != hex.EncodeToString(hash[:]) {
				t.Fatalf("option ID is not the WhatsApp option hash")
			}
		})
	}
}

func TestReconcileLegacyEmptyMessageWithPoll(t *testing.T) {
	existing := &models.Message{ProtocolMsgID: "poll-1"}
	incoming := &models.Message{
		ProtocolMsgID:         "poll-1",
		Body:                  "Lunch?",
		Poll:                  &models.Poll{Question: "Lunch?", Options: []models.PollOption{{ID: "pizza", Text: "Pizza"}}},
		PollTransportSenderID: "123@lid",
	}
	reconcileDuplicateMessage(existing, incoming)
	if existing.Poll == nil || existing.Poll.Question != "Lunch?" || existing.Body != "Lunch?" {
		t.Fatalf("legacy message was not enriched: %+v", existing)
	}
	if existing.PollTransportSenderID != "123@lid" {
		t.Fatalf("poll transport sender was not retained: %q", existing.PollTransportSenderID)
	}
}

func TestWhatsAppAdvertisesPollVoting(t *testing.T) {
	if !NewWhatsAppProvider().GetCapabilities().SupportsPollVoting {
		t.Fatal("WhatsApp must advertise poll voting")
	}
}

func TestCanonicalWhatsAppPollResultSnapshot(t *testing.T) {
	message := &waE2E.Message{PollResultSnapshotMessageV3: &waE2E.PollResultSnapshotMessage{
		Name: proto.String("Lunch?"),
		PollVotes: []*waE2E.PollResultSnapshotMessage_PollVote{
			{OptionName: proto.String("Pizza"), OptionVoteCount: proto.Int64(3)},
			{OptionName: proto.String("Sushi"), OptionVoteCount: proto.Int64(2)},
		},
	}}
	poll := canonicalWhatsAppPoll(message)
	if poll == nil || poll.Question != "Lunch?" || !poll.Closed || len(poll.Options) != 2 || poll.Options[0].Votes != 3 {
		t.Fatalf("unexpected snapshot poll: %+v", poll)
	}
}

func TestLegacyMessageBackfillDetector(t *testing.T) {
	base := time.Date(2026, time.September, 6, 19, 6, 0, 0, time.Local)
	messages := []models.Message{
		{ProtocolMsgID: "text", Body: "hello", Timestamp: base},
		{ProtocolMsgID: "empty-1", Timestamp: base.Add(time.Second)},
		{ProtocolMsgID: "empty-2", Timestamp: base.Add(15 * time.Second)},
		{ProtocolMsgID: "empty-3", Timestamp: base.Add(50 * time.Second)},
	}
	count, needed := legacyMessageBackfillState(messages)
	if count != 3 || !needed {
		t.Fatalf("count=%d needed=%v", count, needed)
	}
	messages[2].Poll = &models.Poll{Question: "Already canonical"}
	if _, needed = legacyMessageBackfillState(messages); needed {
		t.Fatal("two legacy empty rows must not trigger a backfill")
	}
	messages = append(messages, models.Message{ProtocolMsgID: "empty-4", Timestamp: base.Add(70 * time.Second)})
	messages[2].Poll.TotalVoters = 1
	if count, needed = legacyMessageBackfillState(messages); count != 3 || !needed {
		t.Fatalf("persisted live votes must not suppress historical recovery: count=%d needed=%v", count, needed)
	}

	spreadOut := []models.Message{
		{ProtocolMsgID: "media-1", Timestamp: base},
		{ProtocolMsgID: "media-2", Timestamp: base.Add(24 * time.Hour)},
		{ProtocolMsgID: "media-3", Timestamp: base.Add(48 * time.Hour)},
	}
	if count, needed = legacyMessageBackfillState(spreadOut); count != 3 || needed {
		t.Fatalf("spread-out empty messages must not trigger a backfill: count=%d needed=%v", count, needed)
	}
}

func TestApplyHistoricalPollUpdates(t *testing.T) {
	provider := NewWhatsAppProvider()
	pizzaHash := sha256.Sum256([]byte("Pizza"))
	sushiHash := sha256.Sum256([]byte("Sushi"))
	pizzaID := hex.EncodeToString(pizzaHash[:])
	sushiID := hex.EncodeToString(sushiHash[:])
	message := &models.Message{Poll: &models.Poll{Options: []models.PollOption{{ID: pizzaID, Text: "Pizza"}, {ID: sushiID, Text: "Sushi"}}}}
	provider.applyHistoricalPollUpdates(message, []*waWeb.PollUpdate{
		{PollUpdateMessageKey: &waCommon.MessageKey{Participant: proto.String("33611111111@s.whatsapp.net")}, Vote: &waE2E.PollVoteMessage{SelectedOptions: [][]byte{pizzaHash[:]}}},
		{PollUpdateMessageKey: &waCommon.MessageKey{Participant: proto.String("33622222222@s.whatsapp.net")}, Vote: &waE2E.PollVoteMessage{SelectedOptions: [][]byte{sushiHash[:]}}},
	})
	if message.Poll.TotalVoters != 2 || message.Poll.Options[0].Votes != 1 || message.Poll.Options[1].Votes != 1 {
		t.Fatalf("unexpected historical poll aggregation: %+v", message.Poll)
	}
}

func TestApplyPollSnapshotFromWebMessageInfo(t *testing.T) {
	provider := NewWhatsAppProvider()
	optionHash := sha256.Sum256([]byte("Oui"))
	message := &models.Message{Poll: &models.Poll{Options: []models.PollOption{{ID: hex.EncodeToString(optionHash[:]), Text: "Oui"}}}}
	webMessage := &waWeb.WebMessageInfo{PollUpdates: []*waWeb.PollUpdate{{
		PollUpdateMessageKey: &waCommon.MessageKey{Participant: proto.String("33611111111@s.whatsapp.net")},
		Vote:                 &waE2E.PollVoteMessage{SelectedOptions: [][]byte{optionHash[:]}},
	}}}

	if count := provider.applyPollSnapshot(message, webMessage); count != 1 {
		t.Fatalf("snapshot update count=%d", count)
	}
	if message.Poll.TotalVoters != 1 || message.Poll.Options[0].Votes != 1 {
		t.Fatalf("snapshot was not applied: %+v", message.Poll)
	}
}

func TestLegacyHistoryAnchorSkipsEmptyPollVoteRows(t *testing.T) {
	base := time.Date(2026, time.September, 6, 19, 0, 0, 0, time.UTC)
	messages := []models.Message{
		{ProtocolMsgID: "poll", Timestamp: base, Poll: &models.Poll{Question: "Question"}},
		{ProtocolMsgID: "answer", Timestamp: base.Add(time.Minute), Body: "Message after poll"},
		{ProtocolMsgID: "encrypted-vote-1", Timestamp: base.Add(2 * time.Minute)},
		{ProtocolMsgID: "encrypted-vote-2", Timestamp: base.Add(3 * time.Minute)},
	}

	anchor, ok := legacyHistoryAnchor(messages)
	if !ok || anchor.ProtocolMsgID != "answer" {
		t.Fatalf("unexpected history anchor: ok=%v message=%+v", ok, anchor)
	}
}

func TestWhatsAppPollEncKeyExtraction(t *testing.T) {
	key := []byte("secret-key-32-bytes-long-1234567")
	creation := &waE2E.PollCreationMessage{
		Name:                   proto.String("Lunch?"),
		Options:                []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Pizza")}},
		SelectableOptionsCount: proto.Uint32(1),
		EncKey:                 key,
	}
	msg := &waE2E.Message{PollCreationMessage: creation}
	if encKey := whatsappPollEncKey(msg); string(encKey) != string(key) {
		t.Fatalf("failed to extract encKey directly: %v", encKey)
	}

	futureProof := &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: creation}}}
	if encKey := whatsappPollEncKey(futureProof); string(encKey) != string(key) {
		t.Fatalf("failed to extract encKey from future proof message: %v", encKey)
	}

	contextMsg := &waE2E.Message{
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: key},
	}
	if encKey := whatsappPollEncKey(contextMsg); string(encKey) != string(key) {
		t.Fatalf("failed to extract encKey from context info: %v", encKey)
	}
}

func TestReconcileRetainsPollEncKey(t *testing.T) {
	key := []byte("secret-key-bytes")
	existing := &models.Message{ProtocolMsgID: "poll-1"}
	incoming := &models.Message{
		ProtocolMsgID: "poll-1",
		Poll:          &models.Poll{Question: "Question"},
		PollEncKey:    key,
	}
	reconcileDuplicateMessage(existing, incoming)
	if string(existing.PollEncKey) != string(key) {
		t.Fatalf("PollEncKey was not copied to existing message: %v", existing.PollEncKey)
	}

	incomingNoKey := &models.Message{ProtocolMsgID: "poll-1", Body: "Updated"}
	reconcileDuplicateMessage(existing, incomingNoKey)
	if string(existing.PollEncKey) != string(key) {
		t.Fatalf("PollEncKey was overwritten: %v", existing.PollEncKey)
	}
}

func TestAcknowledgedPollVoteUpdatesSelectionCacheAndEventWithoutEcho(t *testing.T) {
	provider, database, message := historyReactionProvider(t, false)
	message.Poll = &models.Poll{
		MaxSelections: 2, VoterDetailsAvailable: true, TotalVoters: 1,
		Options: []models.PollOption{
			{ID: "yes", Text: "Yes", Votes: 1, Voters: []models.PollVoter{{UserID: "alice"}}},
			{ID: "no", Text: "No"},
		},
	}
	if err := database.Model(&message).Select("Poll").Updates(&message).Error; err != nil {
		t.Fatal(err)
	}
	provider.conversationMessages[message.ProtocolConvID] = []models.Message{message}

	assertVote := func(selected map[string]struct{}, yes, no, total int) {
		t.Helper()
		if err := provider.applyPollVote(message.ProtocolConvID, message.ProtocolMsgID, selected, "self", "Me", true, true); err != nil {
			t.Fatal(err)
		}
		var stored models.Message
		if err := database.First(&stored, message.ID).Error; err != nil {
			t.Fatal(err)
		}
		for _, poll := range []*models.Poll{stored.Poll, provider.conversationMessages[message.ProtocolConvID][0].Poll} {
			if poll.Options[0].Votes != yes || poll.Options[1].Votes != no || poll.TotalVoters != total {
				t.Fatalf("incorrect aggregate: %+v", poll)
			}
			for _, option := range poll.Options {
				if option.Selected != selectedContains(selected, option.ID) {
					t.Fatalf("selection was not updated: %+v", option)
				}
			}
		}
		select {
		case event := <-provider.eventChan:
			update, ok := event.(core.MessageEvent)
			if !ok || !update.IsUpdate || update.InstanceID != "wa-work" || update.Message.ProtocolConvID != message.ProtocolConvID {
				t.Fatalf("unexpected event: %+v", event)
			}
			if update.Message.Poll.TotalVoters != total {
				t.Fatalf("event contains stale poll: %+v", update.Message.Poll)
			}
		default:
			t.Fatal("acknowledged vote must emit an update without waiting for a remote echo")
		}
	}
	assertVote(map[string]struct{}{"yes": {}}, 2, 0, 2)
	// A later echo is idempotent, not a second vote.
	assertVote(map[string]struct{}{"yes": {}}, 2, 0, 2)
	assertVote(map[string]struct{}{"yes": {}, "no": {}}, 2, 1, 2)
	assertVote(map[string]struct{}{"no": {}}, 1, 1, 2)
	assertVote(map[string]struct{}{}, 1, 0, 1)

	// The fixture also contains another provider's message: it must never be
	// treated as work or emit an update from this instance.
	if err := provider.applyPollVote("wa-home::chat@s.whatsapp.net", "other", nil, "self", "Me", true, true); err == nil {
		t.Fatal("cross-provider poll update was accepted")
	}
	var other models.Message
	if err := database.Where("protocol_msg_id = ?", "other").First(&other).Error; err != nil || other.Poll != nil {
		t.Fatalf("other provider's message changed: %+v err=%v", other, err)
	}
	select {
	case event := <-provider.eventChan:
		t.Fatalf("cross-provider update emitted: %+v", event)
	default:
	}
}
