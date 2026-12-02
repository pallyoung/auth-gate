package router

import (
	"testing"
	"time"

	"github.com/pallyoung/auth-gate/packages/server/internal/store"
)

func TestPoolIgnoresLocalErrorsAndStaleAttempts(t *testing.T) {
	p := newBackendPool([]store.Backend{{URL: "http://backend"}})
	stale, _ := p.Pick(nil)
	for range failureThreshold {
		a, ok := p.Pick(nil)
		if !ok {
			t.Fatal("local failures opened circuit")
		}
		a.Finish(true, true)
	}
	for range failureThreshold {
		a, ok := p.Pick(nil)
		if !ok {
			t.Fatal("opened early")
		}
		a.Finish(true, false)
	}
	stale.Finish(false, false)
	if _, ok := p.Pick(nil); ok {
		t.Fatal("stale success closed circuit")
	}
	p.nodes[0].health.retryAt = time.Now().Add(-time.Second)
	probe, ok := p.Pick(nil)
	if !ok {
		t.Fatal("no probe")
	}
	probe.Finish(true, true)
	probe, ok = p.Pick(nil)
	if !ok {
		t.Fatal("abandoned probe blocked recovery")
	}
	probe.Finish(false, false)
	if _, ok = p.Pick(nil); !ok {
		t.Fatal("successful probe failed to close circuit")
	}
}
