package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pallyoung/auth-gate/packages/server/internal/router"
	"github.com/pallyoung/auth-gate/packages/server/internal/store"
)

func poolGateway(t *testing.T, backends []store.Backend) (*httptest.Server, *router.Manager, *store.Route) {
	t.Helper()
	db := newProxyTestDB(t)
	r := &store.Route{ID: "pool", PathPrefix: "/", Enabled: true, Backends: backends}
	if err := db.CreateRoute(r); err != nil {
		t.Fatal(err)
	}
	mgr := router.NewManager(db)
	engine := gin.New()
	engine.Any("/*path", Handler(mgr, nil))
	server := httptest.NewServer(engine)
	server.Client().Timeout = 5 * time.Second
	t.Cleanup(server.Close)
	return server, mgr, r
}

func checkPoolRequest(t *testing.T, g *httptest.Server, method string, want int) {
	t.Helper()
	req, err := http.NewRequest(method, g.URL+"/resource?client=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := g.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s got %d, %s (%v), want %d", method, resp.StatusCode, body, err, want)
	}
}

func TestHTTPPoolWeightsAndReload(t *testing.T) {
	var hits [2]atomic.Int32
	var nodes []store.Backend
	for i := range hits {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits[i].Add(1) }))
		defer s.Close()
		nodes = append(nodes, store.Backend{URL: s.URL, Weight: 1})
	}
	g, mgr, r := poolGateway(t, nodes)
	for _, weight := range []int{1, 3} {
		r.Backends[0].Weight = weight
		if err := mgr.DB().UpdateRoute(r); err != nil {
			t.Fatal(err)
		}
		mgr.Reload()
		for range (weight + 1) * 10 {
			checkPoolRequest(t, g, "GET", 200)
		}
		a, b := hits[0].Swap(0), hits[1].Swap(0)
		if int(a) != weight*10 || b != 10 {
			t.Fatalf("weight %d:1 got %d:%d", weight, a, b)
		}
	}
}

func TestHTTPPoolSwitchAndRecover(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the real 30-second circuit recovery window")
	}
	var down, hold atomic.Bool
	var aHits, bHits atomic.Int32
	probing := make(chan struct{}, 1)
	release := make(chan struct{})
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		if hold.Load() {
			probing <- struct{}{}
			<-release
		}
		fmt.Fprint(w, "a")
	}))
	defer a.Close()
	var bDown atomic.Bool
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		if bDown.Load() {
			panic(http.ErrAbortHandler)
		}
		if r.URL.Path != "/b/resource" || r.URL.Query().Get("up") != "b" || r.URL.Query().Get("client") != "1" {
			t.Errorf("retry target: %s", r.URL)
		}
		fmt.Fprint(w, "b")
	}))
	defer b.Close()
	g, mgr, _ := poolGateway(t, []store.Backend{{URL: a.URL + "/a?up=a", Weight: 100}, {URL: b.URL + "/b?up=b", Weight: 1}})
	down.Store(true)
	checkPoolRequest(t, g, "POST", 502)
	if bHits.Load() != 0 {
		t.Fatal("write was replayed")
	}
	for range 4 {
		checkPoolRequest(t, g, "GET", 200)
	}
	if aHits.Load() != 5 || bHits.Load() != 4 {
		t.Fatalf("before ejection A/B=%d/%d", aHits.Load(), bHits.Load())
	}
	mgr.Reload()
	for range 8 {
		checkPoolRequest(t, g, "GET", 200)
	}
	if aHits.Load() != 5 {
		t.Fatal("open endpoint received traffic")
	}
	bDown.Store(true)
	for range 5 {
		checkPoolRequest(t, g, "GET", 502)
	}
	checkPoolRequest(t, g, "GET", 503)
	down.Store(false)
	bDown.Store(false)
	time.Sleep(30 * time.Second)
	hold.Store(true)
	defer func() { hold.Store(false); close(release) }()
	// The previous scan may leave either endpoint first. Drive enough requests
	// to reach A, then keep its half-open probe in flight.
	done := make(chan error, 1)
	go func() {
		for range 2 {
			resp, err := g.Client().Get(g.URL + "/resource?client=1")
			if err != nil {
				done <- err
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				done <- fmt.Errorf("probe status %d", resp.StatusCode)
				return
			}
		}
		done <- nil
	}()
	select {
	case <-probing:
	case <-time.After(3 * time.Second):
		t.Fatal("no recovery probe")
	}
	initial := aHits.Load()
	checkPoolRequest(t, g, "GET", 200)
	if aHits.Load() != initial {
		t.Fatal("second simultaneous probe admitted")
	}
	hold.Store(false)
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		checkPoolRequest(t, g, "GET", 200)
	}
	if aHits.Load() == initial {
		t.Fatal("recovered endpoint received no normal traffic")
	}
}

// A real upgrade must keep the upstream socket writable after RoundTrip returns.
func TestHTTPPoolWebSocketTunnel(t *testing.T) {
	var nodes []store.Backend
	for _, id := range []string{"a", "b"} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			if err := rw.Flush(); err != nil {
				return
			}
			var payload [1]byte
			if _, err := io.ReadFull(rw, payload[:]); err == nil {
				fmt.Fprintf(conn, "%s%s", id, payload)
			}
		}))
		defer s.Close()
		nodes = append(nodes, store.Backend{URL: s.URL, Weight: 1})
	}
	g, _, _ := poolGateway(t, nodes)
	g.Client().Timeout = 0 // Client.Timeout wraps the 101 response body as read-only.
	for _, id := range []string{"a", "b"} {
		req, _ := http.NewRequest("GET", g.URL, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
		defer cancel()
		resp, err := g.Client().Do(req.WithContext(ctx))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		tunnel, ok := resp.Body.(io.ReadWriteCloser)
		if !ok || resp.StatusCode != 101 {
			t.Fatalf("upgrade got %d", resp.StatusCode)
		}
		if _, err = tunnel.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 2)
		if _, err = io.ReadFull(tunnel, buf); err != nil || string(buf) != id+"x" {
			t.Fatalf("tunnel got %q, %v", buf, err)
		}
		tunnel.Close()
	}
}
