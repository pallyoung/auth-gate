package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func usageStore(t *testing.T) *JSONStore {
	t.Helper()
	db, err := NewJSONStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := db.CreateRoute(&Route{ID: "route"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := db.CreateApiKey(&ApiKey{ID: id, RouteID: "route"}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func expectUsage(t *testing.T, db *JSONStore, id string, at time.Time) {
	t.Helper()
	k, err := db.GetApiKey(id)
	if err != nil {
		t.Fatal(err)
	}
	if at.IsZero() && k.LastUsedAt == nil {
		return
	}
	if k.LastUsedAt == nil || !k.LastUsedAt.Equal(at) {
		t.Fatalf("%s LastUsedAt=%v want %v", id, k.LastUsedAt, at)
	}
}

func readUsageSnapshot(t *testing.T, db *JSONStore) *JSONStore {
	t.Helper()
	snapshot, err := NewJSONStore(db.dir)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestKeyUsageCoalescesConcurrentRequestsAndRetriesFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := usageStore(t)
		at := time.Now()
		var wg sync.WaitGroup
		for i := range 100 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, id := range []string{"a", "b"} {
					db.RecordApiKeyUse(id, at.Add(time.Duration(i)))
				}
			}()
		}
		wg.Wait()
		latest := at.Add(99 * time.Nanosecond)
		for _, id := range []string{"a", "b"} {
			expectUsage(t, db, id, latest)
		}
		if len(db.pendingKeyUsage) != 2 {
			t.Fatalf("pending keys=%d", len(db.pendingKeyUsage))
		}
		blocked := filepath.Join(db.dir, "store.json.tmp")
		if err := os.Mkdir(blocked, 0755); err != nil {
			t.Fatal(err)
		}
		time.Sleep(keyUsageFlushInterval)
		synctest.Wait()
		expectUsage(t, readUsageSnapshot(t, db), "a", time.Time{})
		if len(db.pendingKeyUsage) != 2 {
			t.Fatal("failed flush discarded pending usage")
		}
		if err := os.Remove(blocked); err != nil {
			t.Fatal(err)
		}
		db.RecordApiKeyUse("a", time.Now())
		expectedA := time.Now()
		time.Sleep(keyUsageFlushInterval)
		synctest.Wait()
		disk := readUsageSnapshot(t, db)
		expectUsage(t, disk, "a", expectedA)
		expectUsage(t, disk, "b", latest)
		if len(db.pendingKeyUsage) != 0 {
			t.Fatal("successful flush left pending usage")
		}
	})
}

func TestKeyUsageSurvivesStaleAdminEditsAndShutdown(t *testing.T) {
	db := usageStore(t)
	stale, err := db.GetApiKey("a")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	db.RecordApiKeyUse("a", at)
	stale.Status = "revoked"
	if err := db.UpdateApiKey(stale); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, readUsageSnapshot(t, db), "a", at)
	db.RecordApiKeyUse("b", at)
	if err := db.DeleteApiKey("b"); err != nil {
		t.Fatal(err)
	}
	db.RecordApiKeyUse("b", at)
	latest := at.Add(time.Second)
	db.RecordApiKeyUse("a", latest)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	disk := readUsageSnapshot(t, db)
	expectUsage(t, disk, "a", latest)
	key, _ := disk.GetApiKey("a")
	if key.Status != "revoked" {
		t.Fatal("usage overwrote revocation")
	}
	if _, err := disk.GetApiKey("b"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted key: %v", err)
	}
}
