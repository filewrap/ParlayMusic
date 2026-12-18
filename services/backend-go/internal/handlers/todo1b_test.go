package handlers

import (
	"context"
	"testing"

	"parlay/backend-go/internal/uds"
	"parlay/backend-go/internal/voice"
)

// /clearass + /leaveall backend halves answer with pool state.
func TestClearAssLeaveAllActions(t *testing.T) {
	e := newTestEnv(t)
	e.voiceMgr.RegisterAssistantPool(2)
	e.voiceMgr.EvictAssistant("assistant", "FLOOD_WAIT_300")
	out, err := e.h.vcClearAss(context.Background(), uds.Request{})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if _, ok := m["cleared_assignments"]; !ok {
		t.Fatalf("clearass out = %v", m)
	}
	if got := e.voiceMgr.HealthyAssistants(); len(got) != 3 {
		t.Fatalf("pool not restored by clearass: %v", got)
	}
	out, err = e.h.vcLeaveAll(context.Background(), uds.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["calls_stopped"] != 0 {
		t.Fatalf("leaveall out = %v", out)
	}
}

// Transport drop with no way back: reconnect attempts run, then
// the session ends honestly (queue cleared) instead of standing
// Playing with no call. The success path needs a real Telegram
// group call and is not covered offline.
func TestReconnectFailureEndsSession(t *testing.T) {
	e := newTestEnv(t)
	if _, err := e.h.rooms.Play(testChatID, trackA, 7); err != nil {
		t.Fatal(err)
	}
	if err := e.h.rooms.Enqueue(testChatID, trackB, 7); err != nil {
		t.Fatal(err)
	}
	// Simulate the failed call record a connection drop leaves.
	e.voiceMgr.MarkCallConnectionFailed(testChatID)
	e.h.reconnectPreservingQueue(testChatID)
	if e.h.rooms.HasRoom(testChatID) {
		snap, _ := e.h.rooms.Snapshot(testChatID)
		if snap.Track != nil {
			t.Fatalf("room still playing after failed reconnect: %+v", snap.Track)
		}
	}
	_ = voice.ConnectionFailed
}
