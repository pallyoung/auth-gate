package proxy

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"strings"
	"syscall"
	"time"

	"github.com/pallyoung/auth-gate/packages/server/internal/metrics"
	"github.com/pallyoung/auth-gate/packages/server/internal/router"
)

var errNoHealthyBackend = errors.New("no healthy backend")

type poolTransport struct {
	route    *router.Route
	lastHost string
	upgraded bool
	cancel   context.CancelFunc
}

func (pt *poolTransport) RoundTrip(original *http.Request) (*http.Response, error) {
	attempt, ok := pt.route.Pool.Pick(nil)
	if !ok {
		if original.Body != nil {
			original.Body.Close()
		}
		return nil, errNoHealthyBackend
	}
	retries := max(1, pt.route.RetryAttempts)
	canRetry := (original.Method == "GET" || original.Method == "HEAD" || original.Method == "OPTIONS") && (original.Body == nil || original.Body == http.NoBody || original.GetBody != nil)
	var tried map[string]bool
	ctx, cancel := context.WithCancel(original.Context())
	// Bound connection establishment and all attempts together; a successful
	// streaming response keeps its context until ReverseProxy finishes copying it.
	pt.cancel = cancel
	var timer *time.Timer
	for i := 0; ; i++ {
		req := original.Clone(ctx)
		if i > 0 && original.Body != nil && original.Body != http.NoBody {
			body, err := original.GetBody()
			if err != nil {
				attempt.Finish(false, true)
				return nil, err
			}
			req.Body = body
		}
		pt.lastHost = attempt.Target.Host
		targetRequest := httputil.ProxyRequest{Out: req}
		targetRequest.SetURL(attempt.Target)
		req.Host = pt.lastHost
		// 去掉前缀
		if pt.route.StripPrefix {
			req.URL.Path = strings.TrimPrefix(req.URL.Path, pt.route.PathPrefix)
			if !strings.HasPrefix(req.URL.Path, "/") {
				req.URL.Path = "/" + req.URL.Path
			}
		}

		// 正则 rewrite
		if pt.route.RewriteTarget != "" && (pt.route.PathMatchMode == "regex" || pt.route.PathMatchMode == "regex_i") && pt.route.PathRegex != nil {
			newPath := pt.route.PathRegex.ReplaceAllString(req.URL.Path, pt.route.RewriteTarget)
			if newPath != req.URL.Path {
				log.Printf("rewrite route_id=%s: %s -> %s", pt.route.ID, req.URL.Path, newPath)
				req.URL.Path = newPath
			}
		}

		dial := timeout(attempt.Config.DialTimeoutMs, pt.route.TimeoutMs, 5*time.Second)
		read := timeout(attempt.Config.ReadTimeoutMs, pt.route.TimeoutMs, 30*time.Second)
		if timer == nil && canRetry {
			budget := timeout(pt.route.TimeoutMs, 0, dial+read)
			timer = time.AfterFunc(budget, cancel)
			defer timer.Stop()
		}
		base := defaultTransportCache.get(transportKey{DialTimeout: dial, ReadTimeout: read, MaxIdleConns: attempt.Config.MaxIdleConns})
		resp, err := base.RoundTrip(req)
		// Local socket exhaustion and client cancellation say nothing about the upstream.
		ignored := original.Context().Err() != nil || errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOBUFS)
		failed := err != nil || resp.StatusCode >= 500
		attempt.Finish(failed, ignored)
		if !ignored {
			metrics.RecordBackendHealth(pt.route.ID, pt.lastHost, !failed)
		}
		if err == nil {
			pt.upgraded = resp.StatusCode == http.StatusSwitchingProtocols
			return resp, nil
		}
		if ignored || !canRetry || i >= retries || ctx.Err() != nil || !(isRetryableError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, err
		}
		if len(pt.route.EffectiveBackends()) > 1 {
			if tried == nil {
				tried = make(map[string]bool)
			}
			tried[attempt.Config.URL] = true
		}
		attempt, ok = pt.route.Pool.Pick(tried)
		if !ok {
			return nil, err
		}
	}
}

func timeout(node, route int, fallback time.Duration) time.Duration {
	if node > 0 {
		return time.Duration(node) * time.Millisecond
	}
	if route > 0 {
		return time.Duration(route) * time.Millisecond
	}
	return fallback
}
