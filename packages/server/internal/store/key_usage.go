package store

import (
	"log"
	"time"
)

const keyUsageFlushInterval = 5 * time.Second

// RecordApiKeyUse updates the live key immediately. All pending keys share one
// timer and one store snapshot, regardless of how many requests touched them.
func (s *JSONStore) RecordApiKeyUse(id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, ok := s.data.ApiKeys[id]
	if s.closed || !ok || (key.LastUsedAt != nil && !at.After(*key.LastUsedAt)) {
		return
	}
	key.LastUsedAt = &at
	if at.After(key.UpdatedAt) {
		key.UpdatedAt = at
	}
	s.data.ApiKeys[id] = key
	if s.pendingKeyUsage == nil {
		s.pendingKeyUsage = make(map[string]struct{})
	}
	s.pendingKeyUsage[id] = struct{}{}
	if s.usageTimer == nil {
		s.usageTimer = time.AfterFunc(keyUsageFlushInterval, s.flushKeyUsage)
	}
}

func (s *JSONStore) flushKeyUsage() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageTimer = nil
	if s.closed || len(s.pendingKeyUsage) == 0 {
		return
	}
	if err := s.save(); err != nil {
		log.Printf("Failed to flush API key usage: %v", err)
		s.usageTimer = time.AfterFunc(keyUsageFlushInterval, s.flushKeyUsage)
	}
}
