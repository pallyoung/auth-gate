package proxy

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pallyoung/auth-gate/packages/server/internal/auth"
	httpresponse "github.com/pallyoung/auth-gate/packages/server/internal/http/response"
	"github.com/pallyoung/auth-gate/packages/server/internal/metrics"
	"github.com/pallyoung/auth-gate/packages/server/internal/middleware"
	"github.com/pallyoung/auth-gate/packages/server/internal/router"
	"github.com/pallyoung/auth-gate/packages/server/internal/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// accessLogEntry is a structured JSON log entry written to stdout on every proxied request.
type accessLogEntry struct {
	Host             string `json:"host"`
	RequestID        string `json:"request_id"`
	RouteID          string `json:"route_id"`
	RouteName        string `json:"route_name,omitempty"`
	Method           string `json:"method"`
	Path             string `json:"path"`
	BackendURL       string `json:"backend_url"`
	BackendLatencyMs int64  `json:"backend_latency_ms"`
	StatusCode       int    `json:"status_code"`
	ClientIP         string `json:"client_ip"`
	UserAgent        string `json:"user_agent"`
	Username         string `json:"username,omitempty"`
	AuthResult       string `json:"auth_result"`
}

// accessWriter delegates to the current os.Stdout on every Write call,
// so tests can redirect os.Stdout after package init and still capture output.
type accessWriter struct{}

func (accessWriter) Write(p []byte) (int, error) {
	return os.Stdout.Write(p)
}

// accessLogger writes structured JSON access logs to stdout (not stderr).
var accessLogger = log.New(accessWriter{}, "", log.LstdFlags)

// transportKey identifies a reusable base http.Transport by its effective
// timeout and connection-pool settings.
type transportKey struct {
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	MaxIdleConns int
}

// transportCache pools *http.Transport instances so that identical backend
// configurations reuse the same underlying TCP connection pool.
type transportCache struct {
	mu    sync.Mutex
	cache map[transportKey]*http.Transport
}

func newTransportCache() *transportCache {
	return &transportCache{cache: map[transportKey]*http.Transport{}}
}

func (tc *transportCache) get(key transportKey) *http.Transport {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if t, ok := tc.cache[key]; ok {
		return t
	}
	maxIdle := key.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 32
	}
	t := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: key.DialTimeout}).DialContext,
		ResponseHeaderTimeout: key.ReadTimeout,
		MaxIdleConnsPerHost:   maxIdle,
		ExpectContinueTimeout: 1 * time.Second,
	}
	tc.cache[key] = t
	return t
}

var defaultTransportCache = newTransportCache()

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(net.Error); ok {
		return true
	}
	s := err.Error()
	retryable := []string{
		"connection refused",
		"no such host",
		"timeout",
		"i/o timeout",
		"network is unreachable",
		"connection reset",
		"broken pipe",
	}
	for _, p := range retryable {
		if strings.Contains(strings.ToLower(s), p) {
			return true
		}
	}
	return false
}

// writeTimeoutTransport wraps a base RoundTripper and enforces a per-request
// write deadline. This compensates for the fact that http.Transport has no
// WriteTimeout field in Go 1.24.
type writeTimeoutTransport struct {
	base         http.RoundTripper
	writeTimeout time.Duration
}

func newWriteTimeoutTransport(base http.RoundTripper, writeTimeout time.Duration) http.RoundTripper {
	if writeTimeout <= 0 {
		return base
	}
	return &writeTimeoutTransport{base: base, writeTimeout: writeTimeout}
}

func (wt *writeTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Set a write deadline before sending the request.
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wt.writeTimeout)
	if existing, ok := req.Context().Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	ctx, cancel := context.WithDeadline(req.Context(), deadline)
	defer cancel()
	req = req.WithContext(ctx)
	return wt.base.RoundTrip(req)
}

func forwardedProto(req *http.Request) string {
	if req != nil {
		if req.TLS != nil {
			return "https"
		}
		if header := strings.TrimSpace(req.Header.Get("X-Forwarded-Proto")); header != "" {
			if first, _, _ := strings.Cut(header, ","); first != "" {
				switch strings.ToLower(strings.TrimSpace(first)) {
				case "https", "wss":
					return "https"
				case "http", "ws":
					return "http"
				}
			}
		}
		if req.URL != nil {
			switch strings.ToLower(req.URL.Scheme) {
			case "https", "wss":
				return "https"
			}
		}
	}
	return "http"
}

func requestMatchHost(authority string) string {
	authority = strings.TrimSpace(authority)
	if authority == "" {
		return ""
	}
	if strings.HasPrefix(authority, "[") {
		if idx := strings.LastIndex(authority, "]"); idx != -1 {
			return authority[1:idx]
		}
	}
	if host, _, err := net.SplitHostPort(authority); err == nil {
		return host
	}
	return authority
}

// wantsHTML returns true if the request's Accept header indicates a preference
// for HTML over JSON (i.e. the request comes from a browser).
func wantsHTML(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

func Handler(routerMgr *router.Manager, accessLogStore *store.AccessLogStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		startedAt := time.Now()
		incomingHost := store.NormalizeLogHost(c.Request.Host)
		c.Set(accessLogContextKey, requestLogContext{store: accessLogStore, host: incomingHost, startedAt: startedAt})
		host := requestMatchHost(c.Request.Host)
		path := c.Request.URL.Path

		route := routerMgr.Match(host, path, c.Request.Header)
		if route == nil {
			log.Printf("proxy match miss host=%s path=%s", host, path)
			if wantsHTML(c.Request) {
				c.Data(http.StatusNotFound, "text/html; charset=utf-8", []byte(notFoundPageHTML))
			} else {
				c.JSON(http.StatusNotFound, httpresponse.ErrorEnvelope{
					Error: httpresponse.ErrorDetail{
						Code:    "route_not_found",
						Message: "no route found",
					},
				})
			}
			return
		}
		log.Printf("proxy match route_id=%s host=%s path=%s", route.ID, host, path)

		// HTTP -> HTTPS redirect
		if route.HTTPSRedirect && forwardedProto(c.Request) == "http" {
			target := "https://" + c.Request.Host + c.Request.URL.RequestURI()
			c.Redirect(http.StatusMovedPermanently, target)
			c.Abort()
			return
		}

		// 外跳重定向（301/302）
		if route.RedirectCode > 0 && route.RewriteTarget != "" {
			c.Redirect(route.RedirectCode, route.RewriteTarget)
			c.Abort()
			return
		}

		// Handle an allowed CORS preflight before route authentication. Browsers do
		// not attach application credentials to preflight requests, and the
		// preflight itself never reaches the upstream service.
		if route.AuthConfig != nil && route.AuthConfig.CORSAllowedOrigins != "" {
			_, preflightAbort := handleCORS(route, c)
			if preflightAbort {
				return
			}
		}

		// 鉴权
		authenticated := false
		if route.AuthConfig != nil && route.AuthConfig.HasAuth() {
			cfg := route.AuthConfig

			// API Key 认证
			if cfg.ApiKeyEnabled {
				keyValue := c.GetHeader(cfg.ApiKeyHeader)
				if keyValue == "" {
					keyValue = c.Query("api_key")
				}
				if keyValue != "" {
					digest := store.ApiKeyDigest(keyValue)
					for _, key := range route.ApiKeys {
						if key.Status == "active" && subtle.ConstantTimeCompare([]byte(key.SecretHash), []byte(digest)) == 1 {
							// 检查过期
							expired := false
							if key.ExpiresAt != nil {
								if t, err := time.Parse(time.RFC3339, *key.ExpiresAt); err == nil && t.Before(time.Now()) {
									expired = true
								}
							}
							if !expired {
								authenticated = true
								routerMgr.DB().RecordApiKeyUse(key.ID, time.Now())
								break
							}
						}
					}
				}
			}

			// Gateway 登录认证
			if !authenticated && cfg.GatewayEnabled {
				if claims, ok := routeAccessClaims(c, routerMgr.DB()); ok && routeAllowedByClaims(claims, route.ID) {
					c.Set("jwt_username", claims.Username)
					if !pathAllowedByClaims(claims, route.ID, path) {
						recordAuthFailure(c, route, http.StatusForbidden)
						c.JSON(http.StatusForbidden, httpresponse.ErrorEnvelope{
							Error: httpresponse.ErrorDetail{
								Code:    "path_access_denied",
								Message: "access to this path is not allowed",
							},
						})
						c.Abort()
						return
					}
					authenticated = true
				}
			}

			// 未通过
			if !authenticated {
				// Gateway 登录：重定向到登录页
				if cfg.GatewayEnabled {
					recordAuthFailure(c, route, http.StatusFound)
					loginURL := buildAccessLoginURL(route, c.Request.URL.RequestURI())
					c.Redirect(http.StatusFound, loginURL)
					c.Abort()
					return
				}
				recordAuthFailure(c, route, http.StatusUnauthorized)
				c.JSON(http.StatusUnauthorized, httpresponse.ErrorEnvelope{
					Error: httpresponse.ErrorDetail{
						Code:    "unauthorized",
						Message: "unauthorized",
					},
				})
				c.Abort()
				return
			}
		}

		// 速率限制（独立于鉴权，即使无认证方式也可配置限流）
		if route.AuthConfig != nil {
			cfg := route.AuthConfig
			if cfg.RateLimit > 0 || cfg.Burst > 0 {
				allowed, retryAfter := middleware.Check(route.ID, c.ClientIP(), cfg.RateLimit, cfg.Burst, cfg.Whitelist)
				if !allowed {
					metrics.RecordRateLimitExceeded(route.ID)
					authResult := "none"
					if authenticated {
						authResult = "pass"
					}
					recordRejectedRequest(c, route, http.StatusTooManyRequests, authResult)
					c.Header("Retry-After", fmt.Sprintf("%.0f", retryAfter.Seconds()))
					c.AbortWithStatusJSON(http.StatusTooManyRequests, httpresponse.ErrorEnvelope{
						Error: httpresponse.ErrorDetail{
							Code:    "rate_limit_exceeded",
							Message: "too many requests",
						},
					})
					return
				}
			}

		}

		// 静态文件服务：当路由类型为 "static" 时，直接从本地目录提供文件
		if route.Type == "static" {
			serveStaticFile(c, route)
			return
		}

		requestID := uuid.New().String()

		if route.Pool == nil {
			status, message := http.StatusInternalServerError, "invalid backend"
			if len(route.EffectiveBackends()) == 0 && strings.EqualFold(c.GetHeader("Upgrade"), "websocket") && strings.Contains(strings.ToLower(c.GetHeader("Connection")), "upgrade") {
				status, message = http.StatusBadGateway, "WebSocket backend not configured"
			}
			c.JSON(status, httpresponse.ErrorEnvelope{Error: httpresponse.ErrorDetail{Code: "invalid_backend", Message: message}})
			return
		}
		transport := &poolTransport{route: route}
		proxy := &httputil.ReverseProxy{Transport: transport}
		proxy.Director = func(req *http.Request) {
			// 传递原始请求信息
			req.Header.Set("X-Forwarded-Host", c.Request.Host)
			req.Header.Set("X-Forwarded-Proto", forwardedProto(c.Request))
			req.Header.Set("X-Forwarded-For", c.ClientIP())
			req.Header.Set("X-Real-IP", c.ClientIP())

			// 自定义请求头：在转发前设置/删除
			for k, v := range route.SetRequestHeaders {
				req.Header.Set(k, v)
			}
			for _, k := range route.RemoveRequestHeaders {
				req.Header.Del(k)
			}
		}

		// 自定义响应头：在返回客户端前添加/删除
		if len(route.AddResponseHeaders) > 0 || len(route.RemoveResponseHeaders) > 0 {
			proxy.ModifyResponse = func(resp *http.Response) error {
				applyResponseHeaderRules(resp.Header, route)
				return nil
			}
		}

		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy upstream error route_id=%s backend=%s err=%v", route.ID, transport.lastHost, err)
			if errors.Is(err, errNoHealthyBackend) {
				c.JSON(http.StatusServiceUnavailable, httpresponse.ErrorEnvelope{Error: httpresponse.ErrorDetail{Code: "no_healthy_backend", Message: "no healthy backend"}})
				return
			}
			if wantsHTML(r) {
				c.Data(http.StatusBadGateway, "text/html; charset=utf-8", []byte(badGatewayPageHTML))
			} else {
				c.JSON(http.StatusBadGateway, httpresponse.ErrorEnvelope{
					Error: httpresponse.ErrorDetail{
						Code:    "backend_error",
						Message: "upstream request failed",
					},
				})
			}
		}

		proxyWriter := &proxyResponseWriter{ResponseWriter: c.Writer}
		defer func() {
			if transport.cancel != nil {
				transport.cancel()
			}
		}()
		proxy.ServeHTTP(proxyWriter, c.Request)
		finalStatus := c.Writer.Status()
		if transport.upgraded && finalStatus == http.StatusOK {
			finalStatus = http.StatusSwitchingProtocols
		}
		backendHost := transport.lastHost
		latency := time.Since(startedAt)
		metrics.RecordRequest(route.ID, c.Request.Method, statusLabel(finalStatus), float64(latency.Milliseconds()))

		// 结构化访问日志
		username, _ := c.Get("jwt_username")
		authResult := "none"
		if authenticated {
			authResult = "pass"
		}

		accessLog := accessLogEntry{
			Host:             incomingHost,
			RequestID:        requestID,
			RouteID:          route.ID,
			RouteName:        routeDisplayName(route),
			Method:           c.Request.Method,
			Path:             path,
			BackendURL:       backendHost,
			BackendLatencyMs: latency.Milliseconds(),
			StatusCode:       finalStatus,
			ClientIP:         c.ClientIP(),
			UserAgent:        c.Request.UserAgent(),
			Username:         safeString(username),
			AuthResult:       authResult,
		}
		if accessLogBytes, err := json.Marshal(accessLog); err == nil {
			accessLogger.Printf("access %s", string(accessLogBytes))
		}

		// Record to access log store
		if accessLogStore != nil {
			accessLogStore.Record(store.AccessLogEntry{
				Host:             incomingHost,
				RequestID:        accessLog.RequestID,
				RouteID:          accessLog.RouteID,
				RouteName:        accessLog.RouteName,
				Method:           accessLog.Method,
				Path:             accessLog.Path,
				BackendURL:       accessLog.BackendURL,
				BackendLatencyMs: accessLog.BackendLatencyMs,
				StatusCode:       accessLog.StatusCode,
				ClientIP:         accessLog.ClientIP,
				UserAgent:        accessLog.UserAgent,
				Username:         accessLog.Username,
				AuthResult:       accessLog.AuthResult,
				Timestamp:        startedAt,
			})
		}

		c.Abort()
	}
}

// proxyResponseWriter preserves Gin's native status tracking while smoothing
// over optional interfaces that httptest.ResponseRecorder does not implement.
type proxyResponseWriter struct {
	gin.ResponseWriter
}

func (w *proxyResponseWriter) CloseNotify() <-chan bool {
	var result <-chan bool
	func() {
		defer func() { recover() }()
		if cn, ok := w.ResponseWriter.(http.CloseNotifier); ok {
			result = cn.CloseNotify()
		}
	}()
	if result != nil {
		return result
	}
	ch := make(chan bool, 1)
	return ch
}

func (w *proxyResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// statusLabel returns a short label for HTTP status codes for use in metrics.
func safeString(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func statusLabel(code int) string {
	switch {
	case code >= 500:
		return "500"
	case code >= 400:
		return "400"
	case code >= 300:
		return "300"
	case code >= 200:
		return "200"
	default:
		return "other"
	}
}

func routeAllowedByClaims(claims *auth.Claims, routeID string) bool {
	if claims == nil {
		return false
	}
	// Admin users have access to all routes
	if claims.Role == "admin" {
		return true
	}
	for _, id := range claims.RouteIDs {
		if id == routeID {
			return true
		}
	}
	return false
}

func pathAllowedByClaims(claims *auth.Claims, routeID, requestPath string) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	allowedPaths, ok := claims.RoutePaths[routeID]
	if !ok || len(allowedPaths) == 0 {
		return true
	}
	for _, p := range allowedPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == "*" || p == requestPath {
			return true
		}
		if strings.HasSuffix(p, "/*") {
			prefix := strings.TrimSuffix(p, "/*")
			if strings.HasPrefix(requestPath, prefix+"/") || requestPath == prefix {
				return true
			}
		}
	}
	return false
}

const accessLogContextKey = "authgate.request_log"

type requestLogContext struct {
	store     *store.AccessLogStore
	host      string
	startedAt time.Time
}

// routeDisplayName returns a human-readable label for the route.
func routeDisplayName(r *router.Route) string {
	if r.Name != "" {
		return r.Name
	}
	if r.Host != "" {
		return r.Host + r.PathPrefix
	}
	return r.PathPrefix
}

// recordAuthFailure records a failed authentication attempt.
func recordAuthFailure(c *gin.Context, route *router.Route, statusCode int) {
	recordRejectedRequest(c, route, statusCode, "fail")
}

func recordRejectedRequest(c *gin.Context, route *router.Route, statusCode int, authResult string) {
	value, _ := c.Get(accessLogContextKey)
	capture, ok := value.(requestLogContext)
	if !ok || capture.store == nil {
		return
	}
	username, _ := c.Get("jwt_username")
	capture.store.Record(store.AccessLogEntry{
		Host:       capture.host,
		RequestID:  uuid.New().String(),
		RouteID:    route.ID,
		RouteName:  routeDisplayName(route),
		Method:     c.Request.Method,
		Path:       c.Request.URL.Path,
		StatusCode: statusCode,
		ClientIP:   c.ClientIP(),
		UserAgent:  c.Request.UserAgent(),
		Username:   safeString(username),
		AuthResult: authResult,
		Timestamp:  capture.startedAt,
	})
}

func writeUnauthorized(c *gin.Context, route *router.Route) {
	recordAuthFailure(c, route, http.StatusUnauthorized)

	c.JSON(http.StatusUnauthorized, httpresponse.ErrorEnvelope{
		Error: httpresponse.ErrorDetail{
			Code:    "unauthorized",
			Message: "unauthorized",
		},
	})
	c.Abort()
}

// handleCORS applies CORS headers for a route.
// Returns (allowedOrigin, true) if a preflight (OPTIONS) was handled and the request should abort.
// Returns ("", false) if normal request processing should continue.
func handleCORS(route *router.Route, c *gin.Context) (string, bool) {
	cfg := route.AuthConfig
	origin := c.Request.Header.Get("Origin")
	if origin == "" {
		return "", false
	}
	addHeaderToken(c.Writer.Header(), "Vary", "Origin")

	allowedOrigins := cfg.CORSAllowedOrigins
	allowAll := strings.TrimSpace(allowedOrigins) == "*"
	if !validCORSOrigin(origin) || (!allowAll && !originMatches(origin, allowedOrigins)) {
		return "", false
	}

	maxAge := cfg.CORSMaxAge
	if maxAge <= 0 {
		maxAge = 86400
	}
	allowedMethods := cfg.CORSAllowedMethods
	if allowedMethods == "" {
		allowedMethods = "GET,POST,PUT,DELETE,PATCH,OPTIONS"
	}
	allowedHeaders := cfg.CORSAllowedHeaders
	if allowedHeaders == "" {
		allowedHeaders = "Authorization,Content-Type,X-Requested-With"
	}

	c.Header("Access-Control-Allow-Origin", origin)
	if cfg.CORSAllowCredentials {
		c.Header("Access-Control-Allow-Credentials", "true")
	}
	c.Header("Access-Control-Allow-Methods", allowedMethods)
	c.Header("Access-Control-Allow-Headers", allowedHeaders)
	c.Header("Access-Control-Max-Age", fmt.Sprintf("%d", maxAge))

	if c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != "" {
		applyResponseHeaderRules(c.Writer.Header(), route)
		for _, token := range []string{"Origin", "Access-Control-Request-Method", "Access-Control-Request-Headers"} {
			addHeaderToken(c.Writer.Header(), "Vary", token)
		}
		c.AbortWithStatus(http.StatusNoContent)
		return origin, true
	}
	return origin, false
}

func applyResponseHeaderRules(header http.Header, route *router.Route) {
	for k, v := range route.AddResponseHeaders {
		header.Set(k, v)
	}
	for _, k := range route.RemoveResponseHeaders {
		header.Del(k)
	}
}

func addHeaderToken(header http.Header, name, token string) {
	for _, value := range header.Values(name) {
		for _, existing := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header.Add(name, token)
}

// originMatches checks if origin matches any pattern (exact or .domain wildcard).
func originMatches(origin, allowed string) bool {
	parsedOrigin, ok := parseCORSOrigin(origin)
	if !ok {
		return false
	}

	allowedList := strings.Split(allowed, ",")
	for _, pattern := range allowedList {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if pattern[0] == '.' {
			domain := strings.ToLower(pattern[1:])
			hostname := strings.ToLower(parsedOrigin.Hostname())
			if domain != "" && (hostname == domain || strings.HasSuffix(hostname, "."+domain)) {
				return true
			}
		} else if strings.EqualFold(pattern, origin) {
			return true
		}
	}
	return false
}

func validCORSOrigin(origin string) bool {
	_, ok := parseCORSOrigin(origin)
	return ok
}

func parseCORSOrigin(origin string) (*url.URL, bool) {
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, false
	}
	if parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, false
	}
	return parsed, true
}

// spaFileSystem wraps http.FileSystem to serve index.html for missing files (SPA fallback).
type spaFileSystem struct {
	fs http.FileSystem
}

func (s *spaFileSystem) Open(name string) (http.File, error) {
	f, err := s.fs.Open(name)
	if err == nil {
		return f, nil
	}
	// Fallback: serve index.html for SPA routing
	indexFile, indexErr := s.fs.Open("/index.html")
	if indexErr != nil {
		return nil, err // return original error if index.html also missing
	}
	return indexFile, nil
}

// serveStaticFile serves files from the route's StaticRoot directory.
// When StripPrefix is enabled, the route's PathPrefix is removed before
// looking up the file. When StaticSPA is enabled, missing files fall back
// to index.html (SPA routing).
func serveStaticFile(c *gin.Context, route *router.Route) {
	root := route.StaticRoot
	if root == "" {
		log.Printf("static route_id=%s: static_root is empty", route.ID)
		c.JSON(http.StatusInternalServerError, httpresponse.ErrorEnvelope{
			Error: httpresponse.ErrorDetail{
				Code:    "static_root_empty",
				Message: "static root directory not configured",
			},
		})
		return
	}

	// Prevent directory traversal attacks
	cleanRoot := filepath.Clean(root)

	var fs http.FileSystem = http.Dir(cleanRoot)
	if route.StaticSPA {
		fs = &spaFileSystem{fs: fs}
	}

	fileServer := http.FileServer(fs)

	// Strip prefix if configured
	if route.StripPrefix && route.PathPrefix != "" {
		fileServer = http.StripPrefix(route.PathPrefix, fileServer)
	}

	fileServer.ServeHTTP(c.Writer, c.Request)
	c.Abort()
}
