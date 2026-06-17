package manager

import (
	"testing"
	"time"
)

func TestGateConcurrencyCap(t *testing.T) {
	g := newGate(2)
	if !g.acquire() {
		t.Fatal("first acquire should succeed")
	}
	if !g.acquire() {
		t.Fatal("second acquire should succeed")
	}
	if g.acquire() {
		t.Fatal("third acquire should fail: cap is 2")
	}
	g.release()
	if !g.acquire() {
		t.Fatal("acquire should succeed after a release")
	}
}

func TestGateUnlimited(t *testing.T) {
	g := newGate(0)
	for i := range 100 {
		if !g.acquire() {
			t.Fatalf("unlimited gate rejected acquire %d", i)
		}
	}
}

func TestGatePause(t *testing.T) {
	g := newGate(0)
	g.pause(time.Now().Add(time.Hour))

	if g.acquire() {
		t.Fatal("paused gate must not acquire")
	}
	if _, paused := g.paused(); !paused {
		t.Fatal("gate should report paused")
	}
}

func TestGateExpiredPauseClears(t *testing.T) {
	g := newGate(0)
	g.pause(time.Now().Add(-time.Second)) // already elapsed
	if _, paused := g.paused(); paused {
		t.Fatal("elapsed pause should not report paused")
	}
	if !g.acquire() {
		t.Fatal("acquire should succeed once the pause has elapsed")
	}
}

func TestGatePauseExtendsNotShrinks(t *testing.T) {
	g := newGate(0)
	later := time.Now().Add(time.Hour)
	g.pause(later)
	g.pause(time.Now().Add(time.Minute)) // earlier: ignored
	if until, _ := g.paused(); !until.Equal(later) {
		t.Fatalf("pause should keep the later reset: got %v want %v", until, later)
	}
}

// TestGatesIndependentPerAgent: pausing one agent's gate doesn't affect another.
func TestGatesIndependentPerAgent(t *testing.T) {
	m, _ := newTestManager(t, &fakeProvider{})
	m.gateFor("claude").pause(time.Now().Add(time.Hour))

	if _, paused := m.gateFor("claude").paused(); !paused {
		t.Fatal("claude gate should be paused")
	}
	if _, paused := m.gateFor("codex").paused(); paused {
		t.Fatal("codex gate must be unaffected by claude's pause")
	}
	if !m.gateFor("codex").acquire() {
		t.Fatal("codex should acquire while claude is paused")
	}
}
