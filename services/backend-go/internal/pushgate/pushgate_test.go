package pushgate

import (
	"testing"
	"time"
)

func TestSharedCooldownAcrossSurfaces(t *testing.T) {
	g := New(45 * time.Minute)
	now := time.Unix(1_700_000_000, 0)
	g.now = func() time.Time { return now }
	if !g.TryPush(7, "compass") {
		t.Fatal("first push must claim the window")
	}
	now = now.Add(10 * time.Minute) // ML RecReady at :10
	if g.TryPush(7, "ml") {
		t.Fatal("second surface inside cooldown must be suppressed")
	}
	if !g.TryPush(8, "ml") {
		t.Fatal("another user is unaffected")
	}
	now = now.Add(36 * time.Minute) // 46 min after compass
	if !g.TryPush(7, "ml") {
		t.Fatal("push after cooldown must pass")
	}
	if surface, _, ok := g.LastSurface(7); !ok || surface != "ml" {
		t.Fatalf("last surface = %q %v", surface, ok)
	}
}

func TestGateDisabled(t *testing.T) {
	g := New(0)
	if !g.TryPush(7, "compass") || !g.TryPush(7, "ml") {
		t.Fatal("zero cooldown disables the gate")
	}
	var nilGate *Gate
	if !nilGate.TryPush(7, "ml") {
		t.Fatal("nil gate must pass")
	}
}
