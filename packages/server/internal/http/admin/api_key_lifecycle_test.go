package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/pallyoung/auth-gate/packages/server/internal/api/dto"
	"github.com/pallyoung/auth-gate/packages/server/internal/proxy"
	"github.com/pallyoung/auth-gate/packages/server/internal/router"
	"github.com/pallyoung/auth-gate/packages/server/internal/store"
)

func TestApiKeyLifecycleAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	open := func() *store.JSONStore {
		db, err := store.NewJSONStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	if err := db.CreateRoute(&store.Route{ID: "app", Enabled: true, PathPrefix: "/", Backend: upstream.URL}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateOrUpdateRouteAuthConfig(&store.RouteAuthConfig{RouteID: "app", ApiKeyEnabled: true}); err != nil {
		t.Fatal(err)
	}
	start := func() *httptest.Server {
		mgr := router.NewManager(db)
		e := gin.New()
		e.POST("/keys/:routeId", createApiKey(db, mgr))
		e.POST("/rotate/:id", rotateApiKey(db, mgr))
		e.POST("/expire/:id", expireApiKey(db, mgr))
		e.GET("/app", proxy.Handler(mgr, nil))
		return httptest.NewServer(e)
	}
	srv := start()
	shutdown := func() {
		srv.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { shutdown() }()
	restart := func() { shutdown(); db = open(); srv = start() }
	post := func(path string, want int) dto.ApiKeyCreateResponse {
		res, err := http.Post(srv.URL+path, "application/json", bytes.NewBufferString("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s status %d", path, res.StatusCode)
		}
		var out dto.ApiKeyCreateResponse
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	check := func(key string, want int) {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+"/app", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("proxy status %d want %d", res.StatusCode, want)
		}
	}
	first := post("/keys/app", 201)
	check(first.Secret, 200)
	restart()
	check(first.Secret, 200)
	second := post("/rotate/"+first.ID, 200)
	check(first.Secret, 401)
	check(second.Secret, 200)
	restart()
	check(first.Secret, 401)
	check(second.Secret, 200)
	post("/expire/"+first.ID, 200)
	check(second.Secret, 401)
	restart()
	check(second.Secret, 401)
	raw, err := os.ReadFile(filepath.Join(dir, "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(first.Secret)) || bytes.Contains(raw, []byte(second.Secret)) {
		t.Fatal("raw API key persisted")
	}
}
