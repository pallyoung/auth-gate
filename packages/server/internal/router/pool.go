package router

import (
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pallyoung/auth-gate/packages/server/internal/metrics"
	"github.com/pallyoung/auth-gate/packages/server/internal/store"
)

const recoveryWindow = 30 * time.Second
const failureThreshold = 5

type endpointHealth struct {
	failures   int
	retryAt    time.Time
	probing    bool
	generation uint64
}

type endpoint struct {
	config store.Backend
	target *url.URL
	health *endpointHealth
}

// BackendPool lives as long as its compiled upstream configuration.
type BackendPool struct {
	mu         sync.Mutex
	nodes      []endpoint
	next, used int
}

func newBackendPool(configs []store.Backend) *BackendPool {
	if len(configs) == 0 {
		return nil
	}
	p := &BackendPool{}
	health := make(map[string]*endpointHealth)
	for _, cfg := range configs {
		u, err := url.Parse(strings.TrimSpace(cfg.URL))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || (len(configs) > 1 && cfg.Weight <= 0) {
			return nil
		}
		if cfg.Weight <= 0 {
			cfg.Weight = 1
		}
		cfg.URL = u.String()
		if health[cfg.URL] == nil {
			health[cfg.URL] = &endpointHealth{}
		}
		p.nodes = append(p.nodes, endpoint{cfg, u, health[cfg.URL]})
	}
	return p
}

type BackendAttempt struct {
	Config     store.Backend
	Target     *url.URL
	pool       *BackendPool
	health     *endpointHealth
	generation uint64
}

// Pick skips entire weight blocks when a node is unavailable or already tried.
func (p *BackendPool) Pick(tried map[string]bool) (BackendAttempt, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for range p.nodes {
		n := &p.nodes[p.next]
		h := n.health
		if !tried[n.config.URL] && !h.probing && (h.retryAt.IsZero() || !time.Now().Before(h.retryAt)) {
			if !h.retryAt.IsZero() {
				h.probing = true
				metrics.RecordCircuitState(n.target.Host, 2)
			}
			p.used++
			if p.used == n.config.Weight {
				p.advance()
			}
			return BackendAttempt{n.config, n.target, p, h, h.generation}, true
		}
		p.advance()
	}
	return BackendAttempt{}, false
}

func (p *BackendPool) advance() {
	p.next = (p.next + 1) % len(p.nodes)
	p.used = 0
}

// Finish ignores stale completions from before the breaker opened.
// Abandoned probes may be retried without penalizing the upstream.
func (a BackendAttempt) Finish(failed, ignored bool) {
	a.pool.mu.Lock()
	defer a.pool.mu.Unlock()
	h := a.health
	if a.generation != h.generation {
		return
	}
	wasProbe := h.probing
	h.probing = false
	if ignored {
		if wasProbe {
			// Keep the expired retryAt so the next request can take the probe.
			metrics.RecordCircuitState(a.Target.Host, 1)
		}
		return
	}
	if failed {
		h.failures++
	}
	if failed && h.failures >= failureThreshold {
		h.generation++
		h.retryAt = time.Now().Add(recoveryWindow)
		metrics.RecordCircuitState(a.Target.Host, 1)
	} else if !failed {
		h.failures = 0
		h.retryAt = time.Time{}
		if wasProbe {
			metrics.RecordCircuitState(a.Target.Host, 0)
		}
	}
}
