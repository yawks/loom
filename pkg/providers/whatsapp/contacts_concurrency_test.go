package whatsapp

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// Run with -race: history imports must use the same lock as directory lookups
// and live group events, including when reading the conversation map's size.
func TestHistoryGroupCacheConcurrentAccess(t *testing.T) {
	provider := NewWhatsAppProvider()
	now := time.Now()
	provider.lastSyncTimestamp = &now // Avoid unrelated background avatar requests.
	group := types.NewJID("120363000000001", types.GroupServer)
	const groupName = "History group"
	history := &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{
			{ID: proto.String(group.String()), Name: proto.String(groupName)},
		},
	}

	var workers sync.WaitGroup
	start := make(chan struct{})
	for worker := 0; worker < 4; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for i := 0; i < 100; i++ {
				provider.cacheConversationsFromHistory(history)
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-start
		for i := 0; i < 400; i++ {
			if name := provider.lookupDisplayName(group, groupName); name != groupName {
				t.Errorf("display name = %q, want %q", name, groupName)
				return
			}
			// New groups grow both maps while history imports snapshot them.
			provider.cacheJoinedGroup(types.NewJID(fmt.Sprintf("120363%09d", i+2), types.GroupServer), "Live group")
			provider.mu.RLock()
			for _, name := range provider.knownGroups {
				if name == "" {
					t.Error("empty cached group name")
				}
			}
			provider.mu.RUnlock()
		}
	}()
	close(start)
	workers.Wait()

	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if name := provider.knownGroups[group.String()]; name != groupName {
		t.Errorf("cached group name = %q, want %q", name, groupName)
	}
	if account := provider.conversations[group.String()]; account.Username != groupName || !account.IsGroup {
		t.Errorf("cached conversation = %+v", account)
	}
}
