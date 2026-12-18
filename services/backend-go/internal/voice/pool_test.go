package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolCapAndRegister(t *testing.T) {
	m := NewManager(nil, nil)
	if got := m.RegisterAssistantPool(20); got != MaxAssistants {
		t.Fatalf("pool size = %d, want cap %d", got, MaxAssistants)
	}
	if m.RegisterAssistant("assistant-11") {
		t.Fatal("register beyond cap succeeded")
	}
	if m.RegisterAssistant("assistant") {
		t.Fatal("duplicate register succeeded")
	}
	if len(m.HealthyAssistants()) != MaxAssistants {
		t.Fatalf("healthy = %v", m.HealthyAssistants())
	}
}

func TestPoolEvictionExpires(t *testing.T) {
	m := NewManager(nil, nil)
	now := time.Now()
	m.now = func() time.Time { return now }
	m.RegisterAssistantPool(1)
	m.EvictAssistant("assistant", "FLOOD_WAIT_30", time.Minute)
	if got := m.HealthyAssistants(); len(got) != 1 || got[0] != "assistant-2" {
		t.Fatalf("after evict healthy = %v", got)
	}
	now = now.Add(2 * time.Minute)
	if got := m.HealthyAssistants(); len(got) != 2 {
		t.Fatalf("eviction did not expire: %v", got)
	}
}

func TestPoolFailoverTriedSet(t *testing.T) {
	c := newTestClient(t)
	m := NewManager(c, nil)
	m.createCall = func(chatID int64) (string, error) { return "sdp", nil }
	m.RegisterAssistantPool(2) // 3 total
	var tried []string
	m.SetJoinAssistantFunc(func(ctx context.Context, chatID int64, assistantID, localSDP string, video bool) (string, int64, error) {
		tried = append(tried, assistantID)
		return "", 0, errors.New("FLOOD_WAIT_300")
	})
	_, err := m.Join(context.Background(), 777)
	if err == nil {
		t.Fatal("join with all assistants flooding succeeded")
	}
	if len(tried) != 3 {
		t.Fatalf("tried=%v, want all 3 assistants once", tried)
	}
	seen := map[string]bool{}
	for _, id := range tried {
		if seen[id] {
			t.Fatalf("assistant retried in one join: %v", tried)
		}
		seen[id] = true
	}
	if got := m.HealthyAssistants(); len(got) != 0 {
		t.Fatalf("flooding assistants not evicted: %v", got)
	}
	if dropped := m.ClearAssistants(); dropped < 0 {
		t.Fatalf("clearass dropped %d", dropped)
	}
	if got := m.HealthyAssistants(); len(got) != 3 {
		t.Fatalf("clearass did not restore pool: %v", got)
	}
}

func TestJoinCoalesces(t *testing.T) {
	c := newTestClient(t)
	m := NewManager(c, nil)
	m.createCall = func(chatID int64) (string, error) { return "sdp", nil }
	var joins atomic.Int32
	release := make(chan struct{})
	m.SetJoinAssistantFunc(func(ctx context.Context, chatID int64, assistantID, localSDP string, video bool) (string, int64, error) {
		joins.Add(1)
		<-release
		return "", 0, errors.New("GROUPCALL_FORBIDDEN")
	})
	errs := make(chan error, 2)
	go func() { _, err := m.Join(context.Background(), 555); errs <- err }()
	// Ensure leader is inside JoinFunc before second call.
	deadline := time.Now().Add(2 * time.Second)
	for joins.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	go func() { _, err := m.Join(context.Background(), 555); errs <- err }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; err == nil {
			t.Fatal("coalesced join unexpectedly succeeded")
		}
	}
	if joins.Load() != 1 {
		t.Fatalf("handshakes = %d, want 1 coalesced", joins.Load())
	}
}

func TestClassifierTodo1B(t *testing.T) {
	cases := map[string]ErrorClass{
		"GROUPCALL_ADD_PARTICIPANTS_FAILED": ClassRetryable,
		"GROUPCALL_JOIN_MISSING":            ClassRetryable,
		"FLOOD_PREMIUM_WAIT_10":             ClassRotate,
		"FLOOD_WAIT_5":                      ClassRetryable,
		"FLOOD_WAIT_10":                     ClassRetryable,
		"FLOOD_WAIT_30":                     ClassRotate,
		"CHANNEL_PRIVATE":                   ClassFatal,
		"INVITE_HASH_EXPIRED":               ClassFatal,
		"CHANNELS_TOO_MUCH":                 ClassRotate,
		"FROZEN_METHOD_INVALID":             ClassRotate,
	}
	for msg, want := range cases {
		if got := Classify(errors.New(msg)); got != want {
			t.Errorf("%s: got %v want %v", msg, got, want)
		}
	}
	if ttl := evictTTLFor(errors.New("FLOOD_WAIT_300")); ttl != 5*time.Minute {
		t.Errorf("flood evict ttl = %v", ttl)
	}
}

func TestAudioCacheKeyQuality(t *testing.T) {
	a := audioCachePath("https://cdn.example.com/v?itag=251&expire=111&sig=x")
	b := audioCachePath("https://cdn.example.com/v?itag=140&expire=222&sig=y")
	c := audioCachePath("https://cdn.example.com/v?itag=251&expire=999&sig=z")
	if a == "" || a == b {
		t.Fatalf("quality variants collide: %q %q", a, b)
	}
	if a != c {
		t.Fatalf("signature change changed key: %q %q", a, c)
	}
	if !strings.Contains(fmt.Sprint(a), "/") {
		t.Fatal("path malformed")
	}
}
