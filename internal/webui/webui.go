package webui

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/store"
)

//go:embed static/*
var embeddedStatic embed.FS

const sessionHeader = "X-Taskify-Session-ID"

type handler struct {
	client    *daemon.Client
	bindHost  string
	indexHTML []byte
	staticFS  http.Handler

	sessionMu    sync.Mutex
	webSessionID string
}

// NewHandler returns an http.Handler that serves the embedded Taskify web SPA
// and proxies /api/v1/* requests to the daemon client while tagging requests
// with a lazily created host="web" session ID.
func NewHandler(client *daemon.Client) http.Handler {
	return NewHandlerForHost(client, "127.0.0.1")
}

// NewHandlerForHost is NewHandler for a server bound to bindHost. Requests
// whose Host header is not loopback, bindHost, or (for wildcard binds) an IP
// literal are rejected to defeat DNS rebinding.
func NewHandlerForHost(client *daemon.Client, bindHost string) http.Handler {
	indexBytes, err := embeddedStatic.ReadFile("static/index.html")
	if err != nil {
		panic("webui: missing embedded static/index.html: " + err.Error())
	}
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		panic("webui: static sub-fs: " + err.Error())
	}

	h := &handler{
		client:    client,
		bindHost:  bindHost,
		indexHTML: indexBytes,
		staticFS:  http.StripPrefix("/static/", http.FileServer(http.FS(sub))),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.handleIndex)
	mux.Handle("GET /static/", h.staticFS)
	mux.HandleFunc("/api/v1/", h.handleAPIProxy)
	return h.requireAllowedHost(mux)
}

// Serve starts an HTTP server on addr using NewHandler(client) and shuts it
// down gracefully when ctx is canceled.
func Serve(ctx context.Context, addr string, client *daemon.Client) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	bindHost, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		bindHost = addr
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           NewHandlerForHost(client, bindHost),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return <-errCh
	}
}

func (h *handler) requireAllowedHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.hostAllowed(r.Host) {
			writeProxyError(w, http.StatusForbidden, "forbidden_host", "request host not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func stripHostPort(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}

func (h *handler) hostAllowed(hostport string) bool {
	host := stripHostPort(strings.TrimSpace(hostport))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return true
	}
	bind := stripHostPort(strings.TrimSpace(h.bindHost))
	if strings.EqualFold(host, bind) {
		return true
	}
	bindIP := net.ParseIP(bind)
	return ip != nil && (bind == "" || (bindIP != nil && bindIP.IsUnspecified()))
}

func (h *handler) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(h.indexHTML)
}

func (h *handler) handleAPIProxy(w http.ResponseWriter, r *http.Request) {
	if h.client == nil {
		writeProxyError(w, http.StatusServiceUnavailable, "unavailable", "daemon client is not configured")
		return
	}

	isMutating := isMutatingMethod(r.Method)
	if isMutating && !validateSameOrigin(r) {
		writeProxyError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
		return
	}

	normalizedPath := strings.TrimSuffix(r.URL.Path, "/")
	if normalizedPath == "/api/v1/shutdown" {
		writeProxyError(w, http.StatusForbidden, "forbidden", "daemon shutdown is disabled via web UI")
		return
	}

	var bodyReader io.Reader = r.Body
	contentLength := r.ContentLength
	if r.Method == http.MethodPost && normalizedPath == "/api/v1/sql" {
		rewritten, err := forceReadOnlySQLBody(r.Body)
		if err != nil {
			writeProxyError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		bodyReader = bytes.NewReader(rewritten)
		contentLength = int64(len(rewritten))
	}

	sessionID := strings.TrimSpace(r.Header.Get(sessionHeader))
	if sessionID == "" {
		var err error
		sessionID, err = h.ensureWebSession(r.Context(), isMutating)
		if err != nil {
			writeProxyError(w, http.StatusBadGateway, "bad_gateway", "create web session: "+err.Error())
			return
		}
	}

	target := &url.URL{
		Path:     r.URL.Path,
		RawPath:  r.URL.RawPath,
		RawQuery: r.URL.RawQuery,
	}

	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bodyReader)
	if err != nil {
		writeProxyError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	proxyReq.ContentLength = contentLength
	copyHeaders(proxyReq.Header, r.Header)
	if r.Method == http.MethodPost && normalizedPath == "/api/v1/sql" {
		proxyReq.Header.Del("Content-Length")
	}
	if sessionID != "" {
		proxyReq.Header.Set(sessionHeader, sessionID)
	}

	resp, err := h.client.DoRaw(proxyReq)
	if err != nil {
		writeProxyError(w, http.StatusBadGateway, "bad_gateway", err.Error())
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (h *handler) ensureWebSession(ctx context.Context, verifyActive bool) (string, error) {
	h.sessionMu.Lock()
	defer h.sessionMu.Unlock()

	if h.webSessionID != "" {
		if !verifyActive {
			return h.webSessionID, nil
		}
		if h.isWebSessionActive(ctx, h.webSessionID) && h.client.TouchSession(ctx, h.webSessionID) == nil {
			return h.webSessionID, nil
		}
		h.webSessionID = ""
	}

	ses, err := h.client.CreateSession(ctx, store.CreateSessionInput{
		Host:      "web",
		AgentRole: "web-ui",
	})
	if err != nil {
		return "", err
	}
	h.webSessionID = ses.ID
	return h.webSessionID, nil
}

func (h *handler) isWebSessionActive(ctx context.Context, sessionID string) bool {
	sessions, err := h.client.ListSessions(ctx, store.SessionFilter{
		Host:   "web",
		Status: "active",
	})
	if err != nil {
		return false
	}
	for _, s := range sessions {
		if s.ID == sessionID {
			return true
		}
	}
	return false
}

func isMutatingMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

func validateSameOrigin(r *http.Request) bool {
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func forceReadOnlySQLBody(body io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return nil, errors.New("read SQL request body: " + err.Error())
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil, errors.New("invalid JSON body")
	}
	payload["read_only"] = true
	return json.Marshal(payload)
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailers":            true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Host":                true,
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		if hopByHopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func writeProxyError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    code,
		"message": msg,
	})
}
