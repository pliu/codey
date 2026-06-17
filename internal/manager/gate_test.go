package manager

import (
	"testing"
	"time"
)

func TestGateConcurrencyCap(t *testing.T) {
	g := newGate(2)
	if !g.acquire("claude") || !g.acquire("codex") {
		t.Fatal("first two acquires should succeed")
	}
	if g.acquire("claude") {
		t.Fatal("third acquire should fail: cap is 2")
	}
	g.release()
	if !g.acquire("claude") {
		t.Fatal("acquire should succeed after a release")
	}
}

func TestGateUnlimited(t *testing.T) {
	g := newGate(0)
	for i := range 100 {
		if !g.acquire("claude") {
			t.Fatalf("unlimited gate rejected acquire %d", i)
		}
	}
}

func TestGatePausePerAgent(t *testing.T) {
	g := newGate(0)
	g.pause("claude", time.Now().Add(time.Hour))

	if g.acquire("claude") {
		t.Fatal("paused agent must not acquire")
	}
	if _, paused := g.pausedUntil("claude"); !paused {
		t.Fatal("claude should report paused")
	}
	// A different agent is unaffected by claude's pause.
	if !g.acquire("codex") {
		t.Fatal("other agent should acquire while claude is paused")
	}
}

func TestGateExpiredPauseClears(t *testing.T) {
	g := newGate(0)
	g.pause("claude", time.Now().Add(-time.Second)) // already elapsed
	if _, paused := g.pausedUntil("claude"); paused {
		t.Fatal("elapsed pause should not report paused")
	}
	if !g.acquire("claude") {
		t.Fatal("acquire should succeed once the pause has elapsed")
	}
}

func TestGatePauseExtendsNotShrinks(t *testing.T) {
	g := newGate(0)
	later := time.Now().Add(time.Hour)
	g.pause("claude", later)
	g.pause("claude", time.Now().Add(time.Minute)) // earlier: ignored
	if until, _ := g.pausedUntil("claude"); !until.Equal(later) {
		t.Fatalf("pause should keep the later reset: got %v want %v", until, later)
	}
}
