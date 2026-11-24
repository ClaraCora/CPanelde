package vmess

import "testing"

func TestLegacyUpdatesKeepReplayFilterAndManageTimer(t *testing.T) {
	service := NewService[string](nil)
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	filter := service.replayFilter
	for _, alterIDs := range [][]int{{1}, {0}, {1}} {
		if err := service.UpdateUsers([]string{"member"}, []string{"member-uuid"}, alterIDs); err != nil {
			t.Fatal(err)
		}
		service.usersMu.RLock()
		hasTimer := service.alterIdUpdateTask != nil
		hasKeys := len(service.alterIdMap) > 0
		service.usersMu.RUnlock()
		wantLegacy := alterIDs[0] == 1
		if hasTimer != wantLegacy || hasKeys != wantLegacy || filter != service.replayFilter {
			t.Fatalf("alter ID %d: timer=%t, keys=%t, replay filter retained=%t",
				alterIDs[0], hasTimer, hasKeys, filter == service.replayFilter)
		}
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
}
