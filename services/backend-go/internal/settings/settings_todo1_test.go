package settings

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"parlay/backend-go/internal/uds"
)

// Concurrent sets of different keys must not clobber each other.
func TestConcurrentSetsDoNotClobber(t *testing.T) {
	svc := testService(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key, val := "clean_delay_min", fmt.Sprintf("%d", i+1)
			if i%2 == 1 {
				key, val = "auto_delete_min", fmt.Sprintf("%d", 2+i%6)
			}
			payload := fmt.Sprintf(`{"chat_id":-100,"key":%q,"value":%s}`, key, val)
			if _, err := svc.handleSettings(t.Context(), uds.Request{Payload: json.RawMessage(payload)}); err != nil {
				t.Errorf("set %s: %v", key, err)
			}
		}(i)
	}
	wg.Wait()
	m := call(t, svc, `{"chat_id":-100}`)
	st := m["settings"].(map[string]any)
	if st["clean_delay_min"] == 0 {
		t.Fatalf("concurrent set clobbered: %v", st)
	}
}

// Autoplay off on an idle chat lands in the room Manager, so the
// next play cannot resurrect the default-on preference.
func TestAutoplayWriteThroughIdleRoom(t *testing.T) {
	svc := testService(t)
	call(t, svc, `{"chat_id":-200,"key":"autoplay","value":false}`)
	snap, ok := svc.room.Snapshot(-200)
	if !ok {
		t.Fatal("autoplay write-through created no room")
	}
	if snap.Autoplay {
		t.Fatal("room autoplay still on after settings off")
	}
	// And the reverse seam: vc.autoplay's helper writes settings.
	if err := SetAutoplayPreference(svc.store, svc.room, -200, true); err != nil {
		t.Fatalf("SetAutoplayPreference: %v", err)
	}
	m := call(t, svc, `{"chat_id":-200,"key":"autoplay"}`)
	if m["settings"].(map[string]any)["autoplay"] != true {
		t.Fatalf("settings autoplay not synced: %v", m)
	}
}

func TestAutoplayLangMoodValidation(t *testing.T) {
	svc := testService(t)
	m := call(t, svc, `{"chat_id":-300,"key":"autoplay_lang","value":"Hindi"}`)
	if m["settings"].(map[string]any)["autoplay_lang"] != "hindi" {
		t.Fatalf("lang not normalized: %v", m)
	}
	if _, err := svc.handleSettings(t.Context(), uds.Request{
		Payload: json.RawMessage(`{"chat_id":-300,"key":"autoplay_mood","value":"angry"}`),
	}); err == nil {
		t.Fatal("invalid mood accepted")
	}
}
