package whatsapp

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"gorm.io/gorm"
)

func TestLoggedOutRequestsReauthentication(t *testing.T) {
	provider := NewWhatsAppProvider()
	provider.config["_instance_id"] = "whatsapp-2"
	provider.scheduleSyncFallback()
	defer provider.cancelSyncFallback()

	provider.eventHandler(&events.LoggedOut{})

	select {
	case raw := <-provider.eventChan:
		event, ok := raw.(core.SyncStatusEvent)
		if !ok || event.InstanceID != "whatsapp-2" || event.Status != core.SyncStatusNeedsReauth {
			t.Fatalf("unexpected logout event: %#v", raw)
		}
	default:
		t.Fatal("logout did not request reauthentication")
	}
	provider.syncFallbackMu.Lock()
	defer provider.syncFallbackMu.Unlock()
	if provider.syncFallbackTimer != nil {
		t.Fatal("logout left a completion fallback scheduled")
	}
}

func TestFinishHistoryLookbackEmitsTerminalStatus(t *testing.T) {
	previousDB := db.DB
	db.DB = nil
	t.Cleanup(func() { db.DB = previousDB })

	provider := NewWhatsAppProvider()
	provider.config["_instance_id"] = "whatsapp-2"
	provider.finishHistoryLookback()

	select {
	case raw := <-provider.eventChan:
		event, ok := raw.(core.SyncStatusEvent)
		if !ok || event.InstanceID != "whatsapp-2" || event.Status != core.SyncStatusCompleted || event.Progress != 100 {
			t.Fatalf("unexpected terminal event: %#v", raw)
		}
	default:
		t.Fatal("history lookback did not emit a terminal status")
	}
}

func TestLoadHistoryAnchorsScopesProviderAndUsesRecentTip(t *testing.T) {
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(&models.Message{}); err != nil {
		t.Fatal(err)
	}
	previousDB := db.DB
	db.DB = database
	t.Cleanup(func() { db.DB = previousDB })

	cutoff := time.Unix(100, 0)
	messages := []models.Message{
		{ProtocolConvID: "whatsapp-2::recent@s.whatsapp.net", ProtocolMsgID: "older", Timestamp: cutoff.Add(time.Minute)},
		{ProtocolConvID: "whatsapp-2::recent@s.whatsapp.net", ProtocolMsgID: "tip", Timestamp: cutoff.Add(2 * time.Minute)},
		{ProtocolConvID: "whatsapp-2::old@s.whatsapp.net", ProtocolMsgID: "old", Timestamp: cutoff.Add(-time.Minute)},
		{ProtocolConvID: "whatsapp-2::self@s.whatsapp.net", ProtocolMsgID: "self", Timestamp: cutoff.Add(3 * time.Minute)},
		{ProtocolConvID: "whatsapp-3::other@s.whatsapp.net", ProtocolMsgID: "other-provider", Timestamp: cutoff.Add(4 * time.Minute)},
	}
	if err := database.Create(&messages).Error; err != nil {
		t.Fatal(err)
	}

	provider := NewWhatsAppProvider()
	provider.config["_instance_id"] = "whatsapp-2"
	anchors, err := provider.loadHistoryAnchors(cutoff, "whatsapp-2::self@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	if len(anchors) != 1 || anchors[0].ProtocolMsgID != "tip" {
		t.Fatalf("history anchors = %#v, want only recent provider tip", anchors)
	}
}

func TestSplitHistoryMessagesByUnreadCount(t *testing.T) {
	messages := []models.Message{{ProtocolMsgID: "read-1"}, {ProtocolMsgID: "read-2"}, {ProtocolMsgID: "unread"}}
	read, unread := splitHistoryMessagesByUnreadCount(messages, 1, false, false)
	if len(read) != 2 || len(unread) != 1 || unread[0].ProtocolMsgID != "unread" {
		t.Fatalf("split = read:%v unread:%v", read, unread)
	}

	read, unread = splitHistoryMessagesByUnreadCount(messages, 0, false, false)
	if len(read) != len(messages) || len(unread) != 0 {
		t.Fatalf("zero unread split = read:%d unread:%d", len(read), len(unread))
	}

	read, unread = splitHistoryMessagesByUnreadCount(messages, 0, true, true)
	if len(read) != 0 || len(unread) != len(messages) {
		t.Fatalf("incremental on-demand split = read:%d unread:%d", len(read), len(unread))
	}

	read, unread = splitHistoryMessagesByUnreadCount(messages, 1, true, false)
	if len(read) != 2 || len(unread) != 1 || unread[0].ProtocolMsgID != "unread" {
		t.Fatalf("fresh-import on-demand split = read:%v unread:%v", read, unread)
	}
}

func TestHistoryMessagesReadThroughOwnMessage(t *testing.T) {
	messages := []models.Message{
		{ProtocolMsgID: "incoming-before"},
		{ProtocolMsgID: "own", IsFromMe: true},
		{ProtocolMsgID: "incoming-after"},
	}

	read := historyMessagesReadThroughOwnMessage(messages)
	if len(read) != 2 || read[0].ProtocolMsgID != "incoming-before" || read[1].ProtocolMsgID != "own" {
		t.Fatalf("read-through prefix = %#v", read)
	}
	if got := historyMessagesReadThroughOwnMessage([]models.Message{{ProtocolMsgID: "incoming"}}); got != nil {
		t.Fatalf("prefix without own message = %#v, want nil", got)
	}
}

func TestHistoryMessagesReadThroughOwnReaction(t *testing.T) {
	base := time.Unix(100, 0).UTC()
	messages := []models.Message{
		{ProtocolMsgID: "reacted", Timestamp: base, Reactions: []models.Reaction{{UserID: "33600000000@s.whatsapp.net", Emoji: "👍", CreatedAt: base.Add(2 * time.Minute)}}},
		{ProtocolMsgID: "incoming-before-reaction", Timestamp: base.Add(time.Minute)},
		{ProtocolMsgID: "incoming-after-reaction", Timestamp: base.Add(3 * time.Minute)},
	}

	read := historyMessagesReadThroughOwnActivity(messages, "33600000000@s.whatsapp.net")
	if len(read) != 2 || read[1].ProtocolMsgID != "incoming-before-reaction" {
		t.Fatalf("read-through reaction prefix = %#v", read)
	}
}

func TestReclassifyNewIncomingWhatsAppMessages(t *testing.T) {
	read := []models.Message{
		{ProtocolMsgID: "existing", Timestamp: time.Unix(1, 0)},
		{ProtocolMsgID: "new-incoming", Timestamp: time.Unix(2, 0)},
		{ProtocolMsgID: "new-own", IsFromMe: true, Timestamp: time.Unix(3, 0)},
		{ProtocolMsgID: "forced", Timestamp: time.Unix(4, 0)},
	}
	newIDs := map[string]struct{}{"new-incoming": {}, "new-own": {}, "forced": {}}
	forcedIDs := map[string]struct{}{"forced": {}}

	read, unread := reclassifyNewIncomingWhatsAppMessages(read, nil, newIDs, forcedIDs, false)
	if len(read) != 3 {
		t.Fatalf("read messages = %#v", read)
	}
	if len(unread) != 1 || unread[0].ProtocolMsgID != "new-incoming" {
		t.Fatalf("unread messages = %#v", unread)
	}
}

func TestReclassifyOnDemandWhatsAppHistoryKeepsExistingMessagesRead(t *testing.T) {
	unread := []models.Message{
		{ProtocolMsgID: "existing", Timestamp: time.Unix(1, 0)},
		{ProtocolMsgID: "new-incoming", Timestamp: time.Unix(2, 0)},
		{ProtocolMsgID: "new-own", IsFromMe: true, Timestamp: time.Unix(3, 0)},
		{ProtocolMsgID: "forced", Timestamp: time.Unix(4, 0)},
	}
	newIDs := map[string]struct{}{"new-incoming": {}, "new-own": {}, "forced": {}}
	forcedIDs := map[string]struct{}{"forced": {}}

	read, unread := reclassifyNewIncomingWhatsAppMessages(nil, unread, newIDs, forcedIDs, true)
	if len(read) != 3 {
		t.Fatalf("read messages = %#v", read)
	}
	if len(unread) != 1 || unread[0].ProtocolMsgID != "new-incoming" {
		t.Fatalf("unread messages = %#v", unread)
	}
}

func TestReclassifyWhatsAppHistoryKeepsEmptyArtifactsRead(t *testing.T) {
	unread := []models.Message{
		{ProtocolMsgID: "visible", Body: "hello", Timestamp: time.Unix(1, 0)},
		{ProtocolMsgID: "empty-control", Timestamp: time.Unix(2, 0)},
	}
	forcedIDs := map[string]struct{}{"empty-control": {}}

	read, unread := reclassifyNewIncomingWhatsAppMessages(nil, unread, nil, forcedIDs, false)
	if len(read) != 1 || read[0].ProtocolMsgID != "empty-control" {
		t.Fatalf("read messages = %#v", read)
	}
	if len(unread) != 1 || unread[0].ProtocolMsgID != "visible" {
		t.Fatalf("unread messages = %#v", unread)
	}
}

func TestEmptyWhatsAppSelfHistoryArtifact(t *testing.T) {
	selfConversationID := "whatsapp-2::33677815440@s.whatsapp.net"
	artifact := models.Message{
		ProtocolConvID: selfConversationID,
		ProtocolMsgID:  "AC8A66142FC9881F8E60BB0A21211499",
		IsFromMe:       true,
	}
	if !isEmptyWhatsAppSelfHistoryArtifact(artifact, selfConversationID) {
		t.Fatal("empty outgoing self-chat history envelope should be classified as an artifact")
	}

	visible := artifact
	visible.Body = "note to self"
	if isEmptyWhatsAppSelfHistoryArtifact(visible, selfConversationID) {
		t.Fatal("visible self-chat message must be preserved")
	}

	remoteConversation := artifact
	remoteConversation.ProtocolConvID = "whatsapp-2::33600000000@s.whatsapp.net"
	if isEmptyWhatsAppSelfHistoryArtifact(remoteConversation, selfConversationID) {
		t.Fatal("empty rows in another conversation must not be classified as self-chat artifacts")
	}

	incoming := artifact
	incoming.IsFromMe = false
	if isEmptyWhatsAppSelfHistoryArtifact(incoming, selfConversationID) {
		t.Fatal("incoming self-chat row must be preserved")
	}
}

func TestCacheJoinedGroupMakesGroupImmediatelyDiscoverable(t *testing.T) {
	provider := NewWhatsAppProvider()
	provider.config["_instance_id"] = "whatsapp-1"
	oldCacheTime := time.Now().Add(-time.Minute)
	provider.groupsCacheTimestamp = &oldCacheTime
	jid := types.NewJID("120363000000000000", types.GroupServer)

	provider.cacheJoinedGroup(jid, "Club Med Bodrum")

	group, ok := provider.conversations[jid.String()]
	if !ok || group.Username != "Club Med Bodrum" || !group.IsGroup {
		t.Fatalf("cached conversation = %#v, found=%v", group, ok)
	}
	if provider.knownGroups[jid.String()] != "Club Med Bodrum" {
		t.Fatalf("known group name = %q", provider.knownGroups[jid.String()])
	}
	if len(provider.groupsCache) != 1 || provider.groupsCache[0].ProviderInstanceID != "whatsapp-1" {
		t.Fatalf("groups cache = %#v", provider.groupsCache)
	}
	provider.conversationMessages["whatsapp-1::existing@s.whatsapp.net"] = []models.Message{{ProtocolMsgID: "existing"}}
	filtered := provider.filterAccountsWithHistory([]models.LinkedAccount{group})
	if len(filtered) != 1 || filtered[0].UserID != jid.String() {
		t.Fatalf("new group without messages was filtered out: %#v", filtered)
	}
}
