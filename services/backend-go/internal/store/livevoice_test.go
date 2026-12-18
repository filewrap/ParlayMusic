package store

import (
	"testing"

	"parlay/backend-go/internal/model"
)

// Live-voice persona/transport picks persist per chat
// (unification step 3; Parlay kept the pick in memory only).
func TestLiveVoicePrefsRoundTrip(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, ok, err := st.GetLiveVoicePrefs(-1001); err != nil || ok {
		t.Fatalf("empty prefs: ok=%v err=%v", ok, err)
	}
	want := model.LiveVoicePrefs{ChatID: -1001, TemplateIndex: 7, Persona: "custom", Transport: "token"}
	if err := st.PutLiveVoicePrefs(want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.GetLiveVoicePrefs(-1001)
	if err != nil || !ok || got != want {
		t.Fatalf("prefs = %+v ok=%v err=%v, want %+v", got, ok, err, want)
	}
}
