package webui_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/store"
	"github.com/rishab/taskify/internal/webui"
)

func setupTestDaemon(t *testing.T) (*store.Store, *daemon.Client) {
	t.Helper()
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})

	st := store.New(database, root)
	srv := daemon.NewServer(root, st, 30*time.Second)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- srv.ServeUnix(paths.Socket, paths.PID)
	}()

	client := daemon.NewClient(paths.Socket)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := client.Health(ctx)
		cancel()
		if err == nil {
			t.Cleanup(func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer stopCancel()
				_ = srv.Shutdown(stopCtx)
				select {
				case <-doneCh:
				case <-time.After(2 * time.Second):
				}
			})
			return st, client
		}
		select {
		case serveErr := <-errCh:
			t.Fatalf("ServeUnix exited early: %v", serveErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
	t.Fatalf("daemon did not become healthy in time")
	return nil, nil
}

func TestWebUIServesEmbeddedAssets(t *testing.T) {
	_, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "Taskify") {
		t.Fatalf("GET / body missing Taskify")
	}

	reqJS := httptest.NewRequest(http.MethodGet, "/static/app.js", nil)
	reqJS.Host = "localhost"
	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, reqJS)

	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js status = %d, want 200", recJS.Code)
	}
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("GET /static/app.js Content-Type = %q, want javascript", ct)
	}
	if recJS.Body.Len() == 0 {
		t.Fatalf("GET /static/app.js body is empty")
	}

	reqCSS := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
	reqCSS.Host = "localhost"
	recCSS := httptest.NewRecorder()
	h.ServeHTTP(recCSS, reqCSS)

	if recCSS.Code != http.StatusOK {
		t.Fatalf("GET /static/style.css status = %d, want 200", recCSS.Code)
	}
	if ct := recCSS.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Fatalf("GET /static/style.css Content-Type = %q, want text/css", ct)
	}
}

func TestWebUIInteractiveMutationsTagHostWeb(t *testing.T) {
	st, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	// Create a plan via Web UI proxy
	planBody, _ := json.Marshal(map[string]any{
		"title":       "Web UI Plan",
		"description": "Created from browser",
		"status":      "active",
		"priority":    "high",
	})
	planReq := httptest.NewRequest(http.MethodPost, "/api/v1/plans", bytes.NewReader(planBody))
	planReq.Host = "localhost"
	planReq.Header.Set("Content-Type", "application/json")
	planRec := httptest.NewRecorder()
	h.ServeHTTP(planRec, planReq)
	if planRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/plans status = %d, want 201; body=%s", planRec.Code, planRec.Body.String())
	}
	var createdPlan store.Plan
	if err := json.Unmarshal(planRec.Body.Bytes(), &createdPlan); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}

	// Create a todo via Web UI proxy
	todoBody, _ := json.Marshal(map[string]any{
		"plan_id":  createdPlan.ID,
		"title":    "Web UI Todo",
		"priority": "medium",
	})
	todoReq := httptest.NewRequest(http.MethodPost, "/api/v1/todos", bytes.NewReader(todoBody))
	todoReq.Host = "localhost"
	todoReq.Header.Set("Content-Type", "application/json")
	todoRec := httptest.NewRecorder()
	h.ServeHTTP(todoRec, todoReq)
	if todoRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/todos status = %d, want 201; body=%s", todoRec.Code, todoRec.Body.String())
	}
	var createdTodo store.Todo
	if err := json.Unmarshal(todoRec.Body.Bytes(), &createdTodo); err != nil {
		t.Fatalf("unmarshal todo: %v", err)
	}

	// Create/upsert a rule via Web UI proxy
	ruleBody, _ := json.Marshal(map[string]any{
		"name":    "Always verify",
		"content": "Run tests before reporting completion.",
		"scope":   "project",
		"enabled": true,
	})
	ruleReq := httptest.NewRequest(http.MethodPost, "/api/v1/rules", bytes.NewReader(ruleBody))
	ruleReq.Host = "localhost"
	ruleReq.Header.Set("Content-Type", "application/json")
	ruleRec := httptest.NewRecorder()
	h.ServeHTTP(ruleRec, ruleReq)
	if ruleRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/rules status = %d, want 200; body=%s", ruleRec.Code, ruleRec.Body.String())
	}
	var createdRule store.AgentRule
	if err := json.Unmarshal(ruleRec.Body.Bytes(), &createdRule); err != nil {
		t.Fatalf("unmarshal rule: %v", err)
	}

	ctx := context.Background()

	// Verify persisted entities
	plans, err := st.ListPlans(ctx, store.PlanFilter{})
	if err != nil || len(plans) != 1 || plans[0].ID != createdPlan.ID {
		t.Fatalf("persisted plans = %+v, err=%v", plans, err)
	}
	todos, err := st.ListTodos(ctx, store.TodoFilter{PlanID: createdPlan.ID})
	if err != nil || len(todos) != 1 || todos[0].ID != createdTodo.ID {
		t.Fatalf("persisted todos = %+v, err=%v", todos, err)
	}
	rules, err := st.GetRules(ctx, store.RuleFilter{})
	if err != nil || len(rules) != 1 || rules[0].ID != createdRule.ID {
		t.Fatalf("persisted rules = %+v, err=%v", rules, err)
	}

	// Verify a single cached host="web" session was created and used in activity_logs
	sessions, err := st.ListSessions(ctx, store.SessionFilter{Host: "web"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 host=web session, got %d (%+v)", len(sessions), sessions)
	}
	webSessionID := sessions[0].ID

	logs, err := st.ListActivity(ctx, store.ActivityFilter{SessionID: webSessionID})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	seenEntities := map[string]bool{}
	for _, l := range logs {
		if l.SessionID != webSessionID {
			t.Fatalf("activity log %s session_id = %q, want %q", l.ID, l.SessionID, webSessionID)
		}
		seenEntities[l.EntityType+":"+l.EntityID] = true
	}
	for _, want := range []string{
		"plan:" + createdPlan.ID,
		"todo:" + createdTodo.ID,
		"rule:" + createdRule.ID,
	} {
		if !seenEntities[want] {
			t.Fatalf("missing activity log for %s under web session %s; logs=%+v", want, webSessionID, logs)
		}
	}
}

func TestWebUISQLExplorerEndpoint(t *testing.T) {
	_, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	// Read-only SELECT succeeds
	selectBody, _ := json.Marshal(map[string]any{
		"query":     "SELECT 1 AS num, 'ok' AS status",
		"read_only": true,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sql", bytes.NewReader(selectBody))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/sql SELECT status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var sqlRes store.SQLResult
	if err := json.Unmarshal(rec.Body.Bytes(), &sqlRes); err != nil {
		t.Fatalf("unmarshal SQLResult: %v", err)
	}
	if len(sqlRes.Columns) != 2 || sqlRes.Columns[0] != "num" || sqlRes.Columns[1] != "status" || sqlRes.RowCount != 1 {
		t.Fatalf("unexpected SQLResult: %+v", sqlRes)
	}

	// Destructive DROP TABLE plans fails with 400
	dropBody, _ := json.Marshal(map[string]any{
		"query": "DROP TABLE plans",
	})
	dropReq := httptest.NewRequest(http.MethodPost, "/api/v1/sql", bytes.NewReader(dropBody))
	dropReq.Host = "localhost"
	dropReq.Header.Set("Content-Type", "application/json")
	dropRec := httptest.NewRecorder()
	h.ServeHTTP(dropRec, dropReq)

	if dropRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/sql DROP status = %d, want 400; body=%s", dropRec.Code, dropRec.Body.String())
	}
}

func TestWebUIServeGracefulShutdown(t *testing.T) {
	_, client := setupTestDaemon(t)

	// Reserve a free port briefly so Serve can bind to it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- webui.Serve(ctx, addr, client)
	}()

	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = http.Get("http://" + addr + "/")
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET http://%s/ failed: %v", addr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("Serve returned error on shutdown: %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Serve did not shut down within 3s")
	}
}

func TestWebUICSRFProtectionRejectsCrossOrigin(t *testing.T) {
	st, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	body, _ := json.Marshal(map[string]any{"title": "CSRF test"})

	cases := []struct {
		name         string
		method       string
		host         string
		origin       string
		secFetchSite string
		wantStatus   int
	}{
		{
			name:         "cross-site Sec-Fetch-Site rejected",
			method:       http.MethodPost,
			host:         "127.0.0.1:8080",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "same-site Sec-Fetch-Site rejected",
			method:       http.MethodPost,
			host:         "127.0.0.1:8080",
			secFetchSite: "same-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "mismatched Origin rejected",
			method:     http.MethodPost,
			host:       "127.0.0.1:8080",
			origin:     "http://evil.example",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "null Origin rejected",
			method:     http.MethodPost,
			host:       "127.0.0.1:8080",
			origin:     "null",
			wantStatus: http.StatusForbidden,
		},
		{
			name:         "same-origin Origin and Sec-Fetch-Site allowed",
			method:       http.MethodPost,
			host:         "127.0.0.1:8080",
			origin:       "http://127.0.0.1:8080",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusCreated,
		},
		{
			name:       "GET ignores cross-origin Origin",
			method:     http.MethodGet,
			host:       "127.0.0.1:8080",
			origin:     "http://evil.example",
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			if tc.method == http.MethodGet {
				req = httptest.NewRequest(tc.method, "/api/v1/plans", nil)
			} else {
				req = httptest.NewRequest(tc.method, "/api/v1/plans", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
			}
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	// Only the single same-origin POST should have persisted a plan.
	plans, err := st.ListPlans(context.Background(), store.PlanFilter{})
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("expected 1 persisted plan, got %d", len(plans))
	}
}

func TestWebUIBlocksDaemonShutdown(t *testing.T) {
	_, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/shutdown", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/shutdown status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	if err := client.Health(context.Background()); err != nil {
		t.Fatalf("daemon health failed after blocked shutdown: %v", err)
	}
}

func TestWebUISQLEnforcesReadOnlyProxy(t *testing.T) {
	_, client := setupTestDaemon(t)
	h := webui.NewHandler(client)

	// Explicitly pass read_only: false; proxy must override to read_only: true.
	dropBody, _ := json.Marshal(map[string]any{
		"query":     "DROP TABLE plans",
		"read_only": false,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sql", bytes.NewReader(dropBody))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/sql with read_only:false status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestWebUIStaleWebSessionRecovery(t *testing.T) {
	st, client := setupTestDaemon(t)
	h := webui.NewHandler(client)
	ctx := context.Background()

	createPlan := func(title string) store.Plan {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"title": title})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plans", bytes.NewReader(b))
		req.Host = "localhost"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /api/v1/plans(%q) status = %d, want 201; body=%s", title, rec.Code, rec.Body.String())
		}
		var p store.Plan
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("unmarshal plan: %v", err)
		}
		return p
	}

	// 1. First mutation creates web session s1.
	createPlan("Plan 1")
	sessions, err := st.ListSessions(ctx, store.SessionFilter{Host: "web", Status: "active"})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected 1 active web session, got %+v (err=%v)", sessions, err)
	}
	s1 := sessions[0]

	// 2. Active session reuse refreshes last_seen_at via TouchSession.
	time.Sleep(10 * time.Millisecond)
	createPlan("Plan 2")
	sessionsAfterTouch, err := st.ListSessions(ctx, store.SessionFilter{Host: "web", Status: "active"})
	if err != nil || len(sessionsAfterTouch) != 1 || sessionsAfterTouch[0].ID != s1.ID {
		t.Fatalf("expected reused active session %s, got %+v (err=%v)", s1.ID, sessionsAfterTouch, err)
	}
	if !sessionsAfterTouch[0].LastSeenAt.After(s1.LastSeenAt) {
		t.Fatalf("expected last_seen_at to advance: before=%v after=%v", s1.LastSeenAt, sessionsAfterTouch[0].LastSeenAt)
	}

	// 3. End s1; next mutation must recover by creating a fresh active web session s2.
	if err := st.EndSession(ctx, s1.ID); err != nil {
		t.Fatalf("EndSession(%s): %v", s1.ID, err)
	}
	p3 := createPlan("Plan 3")
	activeAfterEnd, err := st.ListSessions(ctx, store.SessionFilter{Host: "web", Status: "active"})
	if err != nil || len(activeAfterEnd) != 1 {
		t.Fatalf("expected 1 fresh active web session after EndSession, got %+v (err=%v)", activeAfterEnd, err)
	}
	s2 := activeAfterEnd[0]
	if s2.ID == s1.ID {
		t.Fatalf("expected fresh session ID different from ended %s", s1.ID)
	}
	logsP3, err := st.ListActivity(ctx, store.ActivityFilter{EntityType: "plan", EntityID: p3.ID})
	if err != nil || len(logsP3) != 1 || logsP3[0].SessionID != s2.ID {
		t.Fatalf("expected plan 3 activity logged under %s, got %+v (err=%v)", s2.ID, logsP3, err)
	}

	// 4. Delete s2 directly (simulating DB reset); next mutation must recover with s3.
	if _, err := st.QuerySQL(ctx, "DELETE FROM sessions WHERE id = '"+s2.ID+"'", false); err != nil {
		t.Fatalf("delete session %s: %v", s2.ID, err)
	}
	p4 := createPlan("Plan 4")
	activeAfterDelete, err := st.ListSessions(ctx, store.SessionFilter{Host: "web", Status: "active"})
	if err != nil || len(activeAfterDelete) != 1 {
		t.Fatalf("expected 1 fresh active web session after delete, got %+v (err=%v)", activeAfterDelete, err)
	}
	s3 := activeAfterDelete[0]
	if s3.ID == s2.ID {
		t.Fatalf("expected fresh session ID different from deleted %s", s2.ID)
	}
	logsP4, err := st.ListActivity(ctx, store.ActivityFilter{EntityType: "plan", EntityID: p4.ID})
	if err != nil || len(logsP4) != 1 || logsP4[0].SessionID != s3.ID {
		t.Fatalf("expected plan 4 activity logged under %s, got %+v (err=%v)", s3.ID, logsP4, err)
	}
}

func TestWebUIRejectsForeignHost(t *testing.T) {
	_, client := setupTestDaemon(t)

	cases := []struct {
		bindHost, host string
		allowed        bool
	}{
		{"127.0.0.1", "localhost:7420", true},
		{"127.0.0.1", "LOCALHOST", true},
		{"127.0.0.1", "127.0.0.1:7420", true},
		{"127.0.0.1", "[::1]:7420", true},
		{"127.0.0.1", "evil.example:7420", false},
		{"127.0.0.1", "localhost.evil.example", false},
		{"127.0.0.1", "127.0.0.1.evil.example", false},
		{"127.0.0.1", "192.168.1.5:7420", false},
		{"127.0.0.1", "", false},
		{"0.0.0.0", "192.168.1.5:7420", true},
		{"0.0.0.0", "localhost:7420", true},
		{"0.0.0.0", "evil.example", false},
		{"devbox.local", "devbox.local:7420", true},
		{"devbox.local", "evil.example", false},
	}
	routes := []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/static/app.js"},
		{http.MethodGet, "/api/v1/plans"},
		{http.MethodPost, "/api/v1/sql"},
	}

	for _, tc := range cases {
		h := webui.NewHandlerForHost(client, tc.bindHost)
		for _, rt := range routes {
			name := tc.bindHost + "/" + tc.host + "/" + rt.method + rt.path
			t.Run(name, func(t *testing.T) {
				var req *http.Request
				if rt.method == http.MethodPost {
					req = httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{"query":"SELECT 1"}`))
					req.Header.Set("Content-Type", "application/json")
					if !tc.allowed {
						req.Header.Set("Origin", "http://"+tc.host)
						req.Header.Set("Sec-Fetch-Site", "same-origin")
					}
				} else {
					req = httptest.NewRequest(rt.method, rt.path, nil)
				}
				req.Host = tc.host
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if tc.allowed {
					if rec.Code == http.StatusForbidden {
						t.Fatalf("status = 403, want allowed; body=%s", rec.Body.String())
					}
					return
				}
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "forbidden_host") {
					t.Fatalf("status = %d body=%s, want 403 forbidden_host", rec.Code, rec.Body.String())
				}
			})
		}
	}
}
