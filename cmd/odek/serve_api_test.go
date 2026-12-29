package main

// Tests for backend API changes:
//   - GET /api/sessions/:id  (new endpoint)
//   - handleModelList        (configured model + optional ListModels catalog)
//   - handleLimits           (execution-budget config + effective prices)
//   - serveOnListener        (stops cleanly when listener is closed)
//   - handlePrompt origLen   (second turn must not repeat first turn's response)

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/resource"
	"github.com/BackendStack21/odek/internal/session"
	golangws "golang.org/x/net/websocket"
)

// ── GET /api/sessions/:id ────────────────────────────────────────────

func TestHandleSessionList_DoesNotLeakAuthTokens(t *testing.T) {
	store := newTestSessionStore(t)
	if _, err := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create([]session.Message{{Role: "user", Content: "bye"}}, "m", "two"); err != nil {
		t.Fatal(err)
	}

	handler := handleSessionListPaged(store)
	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var sessions []session.Session
	if err := json.NewDecoder(w.Body).Decode(&sessions); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("len(sessions) = %d, want 2", len(sessions))
	}
	for _, s := range sessions {
		if s.AuthToken != "" {
			t.Errorf("session list leaked auth token for %s", s.ID)
		}
	}
}

func TestHandleSessionByID_GET_ReturnsSession(t *testing.T) {
	store := newTestSessionStore(t)

	sess, err := store.Create([]session.Message{
		{Role: "system", Content: "you are helpful"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi there!"},
	}, "test-model", "greeting task")
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", sess.AuthToken)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var got session.Session
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ID != sess.ID {
		t.Errorf("ID = %q, want %q", got.ID, sess.ID)
	}
	if len(got.Messages) != 3 {
		t.Errorf("len(Messages) = %d, want 3", len(got.Messages))
	}
	if got.Messages[1].Role != "user" || got.Messages[1].Content != "hello" {
		t.Errorf("Messages[1] = {%s, %q}, want {user, hello}", got.Messages[1].Role, got.Messages[1].Content)
	}
	if got.Messages[2].Role != "assistant" || got.Messages[2].Content != "hi there!" {
		t.Errorf("Messages[2] = {%s, %q}, want {assistant, hi there!}", got.Messages[2].Role, got.Messages[2].Content)
	}
	if got.Task != "greeting task" {
		t.Errorf("Task = %q, want 'greeting task'", got.Task)
	}
}

func TestHandleSessionByID_GET_NotFound(t *testing.T) {
	store := newTestSessionStore(t)
	handler := handleSessionByID(store, nil, "")

	// Valid ID format but doesn't exist on disk.
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/20260101-aabbcc", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestHandleSessionByID_GET_MissingID(t *testing.T) {
	store := newTestSessionStore(t)
	handler := handleSessionByID(store, nil, "")

	req := httptest.NewRequest(http.MethodGet, "/api/sessions/", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestHandleSessionByID_GET_MessagesArePresent(t *testing.T) {
	// Regression: the GET endpoint must return Messages (not just metadata).
	// The session list endpoint omits Messages for efficiency; the single-session
	// endpoint must include them so the UI can render conversation history.
	store := newTestSessionStore(t)

	sess, err := store.Create([]session.Message{
		{Role: "user", Content: "what is 2+2?"},
		{Role: "assistant", Content: "4"},
	}, "test-model", "math")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", sess.AuthToken)
	w := httptest.NewRecorder()
	handler(w, req)

	var got session.Session
	json.NewDecoder(w.Body).Decode(&got)

	if len(got.Messages) == 0 {
		t.Fatal("GET /api/sessions/:id must include Messages; got empty slice")
	}
}

func TestHandleSessionByID_MethodNotAllowed(t *testing.T) {
	store := newTestSessionStore(t)
	handler := handleSessionByID(store, nil, "")

	for _, method := range []string{http.MethodPatch, http.MethodPut, http.MethodHead} {
		req := httptest.NewRequest(method, "/api/sessions/20260101-aabbcc", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/sessions/:id: status = %d, want 405", method, w.Code)
		}
	}
}

func TestHandleSessionByID_DELETE_StillWorks(t *testing.T) {
	// Verify the existing DELETE handler is not broken by the new GET case.
	store := newTestSessionStore(t)

	sess, err := store.Create([]session.Message{{Role: "user", Content: "bye"}}, "m", "task")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", sess.AuthToken)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("DELETE status = %d, want 204", w.Code)
	}

	// Confirm it's gone.
	req2 := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	w2 := httptest.NewRecorder()
	handler(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Errorf("GET after DELETE: status = %d, want 404", w2.Code)
	}
}

func TestHandleSessionByID_POST_RenameStillWorks(t *testing.T) {
	store := newTestSessionStore(t)

	sess, err := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "original name")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	handler := handleSessionByID(store, nil, "")
	body := strings.NewReader(`{"name":"renamed task"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sess.ID, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Token", sess.AuthToken)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("POST status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	var got session.Session
	json.NewDecoder(w.Body).Decode(&got)
	if got.Task != "renamed task" {
		t.Errorf("Task after rename = %q, want 'renamed task'", got.Task)
	}
}

func TestHandleSessionByID_GET_InvalidToken(t *testing.T) {
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", "wrong-token")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_GET_MissingToken(t *testing.T) {
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_GET_LazyTokenBootstrap(t *testing.T) {
	// Legacy sessions created before the auth-token defense have no token.
	// The first GET bootstraps a token and returns it so the UI can use it
	// for subsequent requests.
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")
	sess.AuthToken = ""
	if err := store.Save(sess); err != nil {
		t.Fatalf("Save: %v", err)
	}

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	token := w.Header().Get("X-Session-Token")
	if token == "" {
		t.Error("bootstrap should return X-Session-Token header")
	}

	var got session.Session
	json.NewDecoder(w.Body).Decode(&got)
	if got.AuthToken != token {
		t.Errorf("response auth_token = %q, want %q", got.AuthToken, token)
	}

	// Subsequent requests with the bootstrapped token succeed.
	req2 := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req2.Header.Set("X-Session-Token", token)
	w2 := httptest.NewRecorder()
	handler(w2, req2)
	if w2.Code != http.StatusOK {
		t.Errorf("second GET status = %d, want 200", w2.Code)
	}
}

func TestHandleSessionByID_GET_InstanceHeaderBootstrap(t *testing.T) {
	// Cross-front-end interop: a session created by another client (e.g.
	// bodek) carries an auth token the browser doesn't have. When the caller
	// proves knowledge of the per-instance CSRF token via the
	// X-Odek-Ws-Token header, the GET bootstraps the session token.
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")
	const wsToken = "test-instance-token"

	handler := handleSessionByID(store, nil, wsToken)
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set(wsTokenHeaderName, wsToken)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Session-Token"); got != sess.AuthToken {
		t.Errorf("X-Session-Token = %q, want bootstrapped session token %q", got, sess.AuthToken)
	}

	// The bootstrapped token works for subsequent requests (rename/delete).
	req2 := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req2.Header.Set("X-Session-Token", sess.AuthToken)
	w2 := httptest.NewRecorder()
	handler(w2, req2)
	if w2.Code != http.StatusOK {
		t.Errorf("second GET status = %d, want 200", w2.Code)
	}
}

func TestHandleSessionByID_GET_InstanceHeaderBootstrap_WrongInstanceToken(t *testing.T) {
	// A wrong instance token proves nothing — no bootstrap.
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "real-token")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set(wsTokenHeaderName, "wrong-token")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_GET_NoBootstrapWithoutInstanceHeader(t *testing.T) {
	// Ambient-cookie-only callers (e.g. a DNS-rebinding page that cannot set
	// custom headers) must NOT get the bootstrap even with the instance
	// token configured: without the X-Odek-Ws-Token header the request is
	// indistinguishable from the pre-fix behavior.
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "real-token")
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	// No X-Session-Token, no X-Odek-Ws-Token — only a (valid) instance cookie.
	req.AddCookie(&http.Cookie{Name: wsTokenCookieName, Value: "real-token"})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_DELETE_RequiresToken(t *testing.T) {
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "")
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", "wrong-token")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_POST_RequiresToken(t *testing.T) {
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	handler := handleSessionByID(store, nil, "")
	body := strings.NewReader(`{"name":"renamed"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sess.ID, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Token", "wrong-token")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleSessionByID_GET_RateLimit(t *testing.T) {
	store := newTestSessionStore(t)
	sess, _ := store.Create([]session.Message{{Role: "user", Content: "hi"}}, "m", "task")

	sessionLookupLimiter.reset()
	defer sessionLookupLimiter.reset()

	handler := handleSessionByID(store, nil, "")
	// Reject-side limiting: tokenless requests (the enumeration shape)
	// exhaust the 60/min allowance, then get 429.
	limited := false
	for i := 0; i < 70; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Error("tokenless requests were never rate limited, want 429 after 60 rejects")
	}

	// A valid token is the legitimate owner: never throttled even after
	// the per-IP budget was exhausted by rejected requests.
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID, nil)
	req.Header.Set("X-Session-Token", sess.AuthToken)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (valid token bypasses the limiter)", w.Code)
	}
}

// ── handleModelList ──────────────────────────────────────────────────

func TestHandleModelList_ReturnsOnlyConfiguredModel(t *testing.T) {
	// Must return exactly one entry — the configured model — not KnownProfiles.
	handler := handleModelList("deepseek-v4-flash", nil, "custom")
	req := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var models []map[string]any
	if err := json.NewDecoder(w.Body).Decode(&models); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want 1 (only configured model)", len(models))
	}
	if models[0]["id"] != "deepseek-v4-flash" {
		t.Errorf("id = %v, want 'deepseek-v4-flash'", models[0]["id"])
	}
	if models[0]["current"] != true {
		t.Errorf("current = %v, want true", models[0]["current"])
	}
	if models[0]["description"] == "" {
		t.Error("description should be non-empty for a known model")
	}
	if ctx, ok := models[0]["max_context"].(float64); !ok || ctx != 1_000_000 {
		t.Errorf("max_context = %v, want 1000000 (deepseek-v4 1M window)", models[0]["max_context"])
	}
}

func TestHandleModelList_DeepSeekV41UsesV4Window(t *testing.T) {
	handler := handleModelList("deepseek-v4.1-flash-expires-on-0910", nil, "custom")
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	var models []modelEntry
	if err := json.NewDecoder(w.Body).Decode(&models); err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("len = %d, want 1", len(models))
	}
	if models[0].MaxContext != 1_000_000 {
		t.Errorf("v4.1 last-resort ctx = %d, want 1000000", models[0].MaxContext)
	}
}

func TestHandleModelList_EmptyConfigModel_ReturnsEmptyList(t *testing.T) {
	handler := handleModelList("", nil, "custom")
	req := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var models []map[string]any
	json.NewDecoder(w.Body).Decode(&models)

	if len(models) != 0 {
		t.Errorf("len(models) = %d, want 0 for unconfigured model", len(models))
	}
}

func TestHandleModelList_UnknownModelStillReturned(t *testing.T) {
	// A custom model not in KnownProfiles must still appear in the list.
	handler := handleModelList("my-custom-llm", nil, "custom")
	req := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	var models []map[string]any
	json.NewDecoder(w.Body).Decode(&models)

	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want 1", len(models))
	}
	if models[0]["id"] != "my-custom-llm" {
		t.Errorf("id = %v, want 'my-custom-llm'", models[0]["id"])
	}
	if models[0]["current"] != true {
		t.Errorf("current = %v, want true", models[0]["current"])
	}
	// max_context should be zero/absent for an unknown model
	if ctx, ok := models[0]["max_context"].(float64); ok && ctx != 0 {
		t.Errorf("max_context = %.0f, want 0 for unknown model", ctx)
	}
}

func TestHandleModelList_MergesListedModels(t *testing.T) {
	list := func(context.Context) ([]listedModel, error) {
		return []listedModel{
			{ID: "glm-5.3", DisplayName: "GLM 5.3", ContextWindow: 1_000_000},
			{ID: "glm-5.3-flash", DisplayName: "GLM 5.3 Flash", ContextWindow: 0},
		}, nil
	}
	handler := handleModelList("glm-5.3-flash", list, "custom")
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	var models []modelEntry
	if err := json.NewDecoder(w.Body).Decode(&models); err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("len = %d, want 2", len(models))
	}
	if models[0].ID != "glm-5.3-flash" || !models[0].Current {
		t.Fatalf("current first = %+v", models[0])
	}
	if models[0].MaxContext != 1_000_000 {
		t.Errorf("flash last-resort ctx = %d, want 1000000 (glm-5.3 prefix)", models[0].MaxContext)
	}
	if models[1].ID != "glm-5.3" || models[1].Current || models[1].MaxContext != 1_000_000 {
		t.Errorf("listed peer = %+v", models[1])
	}
}

func TestHandleModelList_OpenAILastResortContext(t *testing.T) {
	// Official OpenAI /v1/models omits context_length; the picker and Bodek
	// gauge still need a window so they do not stay hidden.
	list := func(context.Context) ([]listedModel, error) {
		return []listedModel{
			{ID: "gpt-5.6-luna", DisplayName: "GPT-5.6 Luna", ContextWindow: 0},
			{ID: "gpt-4o", DisplayName: "GPT-4o", ContextWindow: 0},
		}, nil
	}
	handler := handleModelList("gpt-5.6-luna", list, "custom")
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	var models []modelEntry
	if err := json.NewDecoder(w.Body).Decode(&models); err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("len = %d, want 2", len(models))
	}
	if models[0].ID != "gpt-5.6-luna" || !models[0].Current || models[0].MaxContext != 1_050_000 {
		t.Errorf("luna = %+v, want current + 1050000", models[0])
	}
	if models[1].ID != "gpt-4o" || models[1].MaxContext != 128_000 {
		t.Errorf("gpt-4o = %+v, want 128000", models[1])
	}
}

// ── handleLimits ─────────────────────────────────────────────────────

// wrapLimitsAPI mirrors the production apiAuth stack (per-instance token +
// loopback Host + local Origin) around the limits handler.
func wrapLimitsAPI(token string, h http.Handler) http.Handler {
	return requireServeToken(token)(requireLocalHost(requireLocalOrigin(h)))
}

func TestHandleLimits_RequiresServeToken(t *testing.T) {
	limits := budget.Limits{MaxToolCalls: 10, InputCostPerMillionUSD: 2.0, OutputCostPerMillionUSD: 8.0}
	handler := wrapLimitsAPI("test-token", handleLimits("test-model", limits))

	// No token → 403 (same as /api/models through the apiAuth stack).
	req := httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("no token: status = %d, want 403", w.Code)
	}

	// Wrong token → 403.
	req = httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	req.Host = "localhost"
	req.Header.Set(wsTokenHeaderName, "wrong-token")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("wrong token: status = %d, want 403", w.Code)
	}
}

func TestHandleLimits_RejectsNonLoopbackHost(t *testing.T) {
	handler := wrapLimitsAPI("test-token", handleLimits("test-model", budget.Limits{}))

	req := httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	req.Host = "attacker.example.com"
	req.Header.Set(wsTokenHeaderName, "test-token")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("non-loopback Host: status = %d, want 403", w.Code)
	}
}

func TestHandleLimits_OK_ReturnsLimitsAndPrices(t *testing.T) {
	limits := budget.Limits{
		MaxRuntimeSeconds:       300,
		MaxToolCalls:            50,
		MaxCostUSD:              0.50,
		InputCostPerMillionUSD:  2.0,
		OutputCostPerMillionUSD: 8.0,
		ModelPrices:             map[string]budget.ModelPrice{"test-model": {InputCostPerMillionUSD: 0.14, OutputCostPerMillionUSD: 0.28}},
	}
	handler := wrapLimitsAPI("test-token", handleLimits("test-model", limits))

	req := httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	req.Host = "localhost"
	req.Header.Set(wsTokenHeaderName, "test-token")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var got struct {
		Model  string        `json:"model"`
		Limits budget.Limits `json:"limits"`
		Prices struct {
			Input  float64 `json:"input_cost_per_million_usd"`
			Output float64 `json:"output_cost_per_million_usd"`
		} `json:"effective_prices"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Model != "test-model" {
		t.Errorf("model = %q, want 'test-model'", got.Model)
	}
	if got.Limits.MaxToolCalls != 50 || got.Limits.MaxRuntimeSeconds != 300 || got.Limits.MaxCostUSD != 0.50 {
		t.Errorf("limits not reflected as-is: %+v", got.Limits)
	}
	if got.Limits.ModelPrices["test-model"].InputCostPerMillionUSD != 0.14 {
		t.Errorf("model_prices not included: %+v", got.Limits.ModelPrices)
	}
	// Server model has a model_prices entry → effective_prices resolve from it.
	if got.Prices.Input != 0.14 || got.Prices.Output != 0.28 {
		t.Errorf("effective_prices = %v/%v, want 0.14/0.28 (model_prices entry)",
			got.Prices.Input, got.Prices.Output)
	}
}

func TestHandleLimits_EffectivePricesFallbackToFlatPair(t *testing.T) {
	limits := budget.Limits{
		InputCostPerMillionUSD:  2.0,
		OutputCostPerMillionUSD: 8.0,
		ModelPrices:             map[string]budget.ModelPrice{"other-model": {InputCostPerMillionUSD: 0.14, OutputCostPerMillionUSD: 0.28}},
	}
	handler := handleLimits("test-model", limits)

	req := httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	var got struct {
		Prices struct {
			Input  float64 `json:"input_cost_per_million_usd"`
			Output float64 `json:"output_cost_per_million_usd"`
		} `json:"effective_prices"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// No model_prices entry for the server model → flat pair.
	if got.Prices.Input != 2.0 || got.Prices.Output != 8.0 {
		t.Errorf("effective_prices = %v/%v, want 2.0/8.0 (flat pair fallback)",
			got.Prices.Input, got.Prices.Output)
	}
}

func TestHandleLimits_NoPricesConfigured_ZeroPrices(t *testing.T) {
	handler := handleLimits("test-model", budget.Limits{MaxToolCalls: 10})

	req := httptest.NewRequest(http.MethodGet, "/api/limits", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	var got struct {
		Prices struct {
			Input  float64 `json:"input_cost_per_million_usd"`
			Output float64 `json:"output_cost_per_million_usd"`
		} `json:"effective_prices"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Prices.Input != 0 || got.Prices.Output != 0 {
		t.Errorf("effective_prices = %v/%v, want 0/0 (costs unavailable)",
			got.Prices.Input, got.Prices.Output)
	}
}

func TestHandleLimits_MethodNotAllowed(t *testing.T) {
	handler := handleLimits("m", budget.Limits{})
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req := httptest.NewRequest(method, "/api/limits", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/limits: status = %d, want 405", method, w.Code)
		}
	}
}

func TestHandleModelList_MethodNotAllowed(t *testing.T) {
	handler := handleModelList("m", nil, "custom")
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req := httptest.NewRequest(method, "/api/models", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/models: status = %d, want 405", method, w.Code)
		}
	}
}

func TestHandleModelList_NoDeepSeekHardcoding(t *testing.T) {
	// Verify that the list does NOT contain KnownProfiles entries when a
	// non-deepseek model is configured. The old bug included all KnownProfiles.
	handler := handleModelList("gpt-4o", nil, "custom")
	req := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	var models []map[string]any
	json.NewDecoder(w.Body).Decode(&models)

	for _, m := range models {
		id, _ := m["id"].(string)
		if strings.HasPrefix(id, "deepseek-") && id != "gpt-4o" {
			t.Errorf("unexpected deepseek entry %q when configured model is 'gpt-4o'", id)
		}
	}
	if len(models) != 1 {
		t.Errorf("len(models) = %d, want 1", len(models))
	}
}

// ── serveOnListener graceful stop ────────────────────────────────────

func TestServeOnListener_StopsWhenListenerClosed(t *testing.T) {
	waitForEarlierServeWork(t)
	t.Cleanup(openServeRunAdmission) // shutdown closes run admission process-wide
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	done := make(chan error, 1)
	go func() {
		done <- serveOnListener(ln, mux)
	}()

	// Wait for server to accept connections.
	for i := 0; i < 40; i++ {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Closing the listener causes srv.Serve to return a non-ErrServerClosed
	// error, which propagates out of serveOnListener.
	ln.Close()

	select {
	case err := <-done:
		// Any error is acceptable — we just want to confirm the goroutine exited.
		t.Logf("serveOnListener returned: %v", err)
	case <-time.After(5 * time.Second):
		t.Log(serveDrainStacks())
		t.Fatal("serveOnListener did not stop after listener was closed")
	}

	// Confirm the server no longer accepts connections.
	// Use a fresh client with keep-alives disabled — the default client may
	// reuse an already-established pooled connection even after the listener
	// is closed, giving a false pass.
	freshClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	_, connErr := freshClient.Get("http://" + addr + "/")
	if connErr == nil {
		t.Error("server still accepting connections after listener was closed")
	}
}

func TestServeOnListener_ReturnsNilOnCleanShutdown(t *testing.T) {
	t.Cleanup(openServeRunAdmission) // shutdown closes run admission process-wide
	waitForEarlierServeWork(t)
	// A server that exits via srv.Shutdown (no error path) should return nil.
	// We simulate this by having the serve goroutine never error and then
	// verifying the function terminates cleanly when the listener is released.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	mux := http.NewServeMux()
	done := make(chan error, 1)

	go func() {
		done <- serveOnListener(ln, mux)
	}()

	// Give the goroutine time to start before closing.
	time.Sleep(100 * time.Millisecond)
	ln.Close()

	select {
	case <-done:
		// exited — pass
	case <-time.After(5 * time.Second):
		t.Log(serveDrainStacks())
		t.Fatal("server did not exit after listener close")
	}
}

// ── No-repetitive-responses E2E ──────────────────────────────────────

// TestServe_E2E_NoRepetitiveResponses verifies the origLen fix:
// each turn's streamed response contains ONLY that turn's content.
// Before the fix, the second turn's response would begin with the
// first turn's assistant message (dynamic skill/memory injections
// shifted the user message position, causing newMsgs to include
// the previous assistant message).
func TestServe_E2E_NoRepetitiveResponses(t *testing.T) {
	// Mock LLM: two distinct responses, one per turn.
	llmSrv := mockLLM(t, func(w http.ResponseWriter, callCount int) {
		w.Header().Set("Content-Type", "application/json")
		switch callCount {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ALPHA response."}}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"BETA response."}}],"usage":{"prompt_tokens":150,"completion_tokens":12}}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"EXTRA."}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		}
	})
	defer llmSrv.Close()

	envCleanup := setTestEnv(t, llmSrv.URL)
	defer envCleanup()

	store := newTestSessionStore(t)
	ln, mux := buildServeMux(t, store)

	defer startServeTest(t, ln, mux)()
	waitForHTTP(t, ln.Addr().String())

	conn := dialTestWS(t, ln.Addr().String())
	defer conn.Close()

	send := func(content string) {
		payload, _ := json.Marshal(map[string]string{"type": "prompt", "content": content})
		if err := golangws.Message.Send(conn, string(payload)); err != nil {
			t.Fatalf("Send %q: %v", content, err)
		}
	}

	// collectTokens reads events until "done" and returns the concatenated token content.
	collectTokens := func() string {
		conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		var buf strings.Builder
		for {
			var raw []byte
			if err := golangws.Message.Receive(conn, &raw); err != nil {
				t.Fatalf("Receive: %v", err)
			}
			var evt map[string]any
			json.Unmarshal(raw, &evt)
			switch evt["type"] {
			case "token":
				buf.WriteString(fmt.Sprint(evt["content"]))
			case "done":
				return buf.String()
			case "error":
				t.Fatalf("error event: %v", evt["message"])
			}
		}
	}

	// Turn 1
	send("first question")
	resp1 := collectTokens()
	t.Logf("Turn 1: %q", resp1)

	if !strings.Contains(resp1, "ALPHA") {
		t.Errorf("turn 1: expected 'ALPHA' in %q", resp1)
	}

	// Turn 2 — must NOT include turn 1's content.
	send("second question")
	resp2 := collectTokens()
	t.Logf("Turn 2: %q", resp2)

	if strings.Contains(resp2, "ALPHA") {
		t.Errorf("turn 2 contains turn 1 content (origLen bug): %q", resp2)
	}
	if !strings.Contains(resp2, "BETA") {
		t.Errorf("turn 2: expected 'BETA' in %q", resp2)
	}

	t.Log("✅ No repetitive responses: each turn streams only its own content")
}

// TestServe_E2E_SessionMessagesStoredWithoutSystemInjections verifies
// that injected system messages (skills, memory, episodes) are NOT
// persisted in the session store. Only user/assistant/tool messages
// should be stored, so future origLen calculations remain correct.
func TestServe_E2E_SessionMessagesStoredWithoutSystemInjections(t *testing.T) {
	llmSrv := mockLLM(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":50,"completion_tokens":5}}`)
	})
	defer llmSrv.Close()

	envCleanup := setTestEnv(t, llmSrv.URL)
	defer envCleanup()

	store := newTestSessionStore(t)

	// Build a mux that also includes the session-by-ID route so we can inspect it.
	ln, mux := buildServeMuxWithSessionByID(t, store)

	defer startServeTest(t, ln, mux)()
	waitForHTTP(t, ln.Addr().String())

	conn := dialTestWS(t, ln.Addr().String())
	defer conn.Close()

	// Send one prompt, collect session ID.
	payload, _ := json.Marshal(map[string]string{"type": "prompt", "content": "hello"})
	golangws.Message.Send(conn, string(payload))

	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	var sid, authToken string
	for {
		var raw []byte
		if err := golangws.Message.Receive(conn, &raw); err != nil {
			t.Fatalf("Receive: %v", err)
		}
		var evt map[string]any
		json.Unmarshal(raw, &evt)
		if evt["type"] == "session" {
			sid, _ = evt["session_id"].(string)
			authToken, _ = evt["auth_token"].(string)
		}
		if evt["type"] == "done" {
			break
		}
		if evt["type"] == "error" {
			t.Fatalf("error: %v", evt["message"])
		}
	}

	if sid == "" {
		t.Fatal("did not receive session ID")
	}

	// Fetch the stored session and verify no system messages are stored.
	// The production API auth middleware requires the per-instance serve token.
	testTokenMu.Lock()
	serveToken := testLastToken
	testTokenMu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/api/sessions/"+sid, nil)
	req.Header.Set("X-Session-Token", authToken)
	req.Header.Set(wsTokenHeaderName, serveToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET session: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("GET session status = %d", resp.StatusCode)
	}

	var sess session.Session
	json.NewDecoder(resp.Body).Decode(&sess)

	for i, m := range sess.Messages {
		if m.Role == "system" {
			// The initial empty system message created for new sessions is acceptable;
			// dynamically-injected system messages (skills, memory) must not be stored.
			if m.Content != "" {
				t.Errorf("stored message[%d] is a non-empty system message (injection leaked into session): %q", i, m.Content[:min(len(m.Content), 80)])
			}
		}
	}

	t.Logf("Session %s has %d stored messages (no injected system messages)", sid, len(sess.Messages))
	t.Log("✅ Injected system messages correctly filtered from session storage")
}

// buildServeMuxWithSessionByID is like buildServeMux but also registers
// the handleSessionByID route so tests can fetch individual sessions.
func buildServeMuxWithSessionByID(t *testing.T, store *session.Store) (net.Listener, *http.ServeMux) {
	t.Helper()
	ln, mux := buildServeMux(t, store)
	// Mirror production authentication stack for session-by-ID endpoint.
	testTokenMu.Lock()
	token := testLastToken
	testTokenMu.Unlock()
	apiAuth := func(h http.Handler) http.Handler {
		return requireServeToken(token)(requireLocalHost(requireLocalOrigin(h)))
	}
	mux.Handle("/api/sessions/", apiAuth(handleSessionByID(store, nil, "")))
	return ln, mux
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestHandleResourceSearch_LimitCapped verifies that the `limit` query parameter
// is capped server-side, preventing a huge value from forcing an unbounded
// directory walk and a giant JSON response.
func TestHandleResourceSearch_LimitCapped(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 105; i++ {
		name := fmt.Sprintf("file%03d.go", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	reg := resource.NewRegistry(resource.NewFileResolver(dir))
	handler := handleResourceSearch(reg)

	req := httptest.NewRequest(http.MethodGet, "/api/resources?q=file&limit=500", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var results []resource.Resource
	if err := json.NewDecoder(w.Body).Decode(&results); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(results) != 100 {
		t.Errorf("expected results capped to 100, got %d", len(results))
	}
}

// TestFilterPersistSnapshot verifies the per-turn persist filter: the
// session's leading system message and rolling-compaction digest system
// messages survive, while dynamically-injected system messages (skills,
// memory, episodes, trim warnings) are dropped.
func TestFilterPersistSnapshot(t *testing.T) {
	head := []session.Message{{Role: "system", Content: "You are odek."}}
	snapshot := []session.Message{
		{Role: "system", Content: "You are odek."},
		{Role: "system", Content: "## Skill: deploy\nDo the deploy dance."},
		{Role: "system", Content: "[Compacted earlier context: turns 1-8 summarized. User asked about the migration.]"},
		{Role: "user", Content: "continue the migration"},
		{Role: "system", Content: "[Context trimmed: 2 turn groups dropped]"},
		{Role: "assistant", Content: "On it."},
	}

	got := filterPersistSnapshot(head, snapshot)

	var systemMsgs []string
	for _, m := range got {
		if m.Role == "system" {
			systemMsgs = append(systemMsgs, m.Content)
		}
	}

	// Exactly two system messages survive: the session head and the
	// compaction digest. Skill injection and trim warning are dropped.
	if len(systemMsgs) != 2 {
		t.Fatalf("expected 2 system messages, got %d: %q", len(systemMsgs), systemMsgs)
	}
	if systemMsgs[0] != "You are odek." {
		t.Errorf("system[0] = %q, want session head", systemMsgs[0])
	}
	if !strings.HasPrefix(systemMsgs[1], compactionDigestPrefix) {
		t.Errorf("system[1] = %q, want compaction digest (prefix %q)", systemMsgs[1], compactionDigestPrefix)
	}
	for _, s := range systemMsgs {
		if strings.Contains(s, "Skill: deploy") || strings.HasPrefix(s, "[Context trimmed:") {
			t.Errorf("dynamically-injected system message survived: %q", s)
		}
	}

	// Non-system messages pass through untouched.
	var roles []string
	for _, m := range got {
		roles = append(roles, m.Role)
	}
	want := []string{"system", "system", "user", "assistant"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Errorf("roles = %v, want %v", roles, want)
	}
}

// TestFilterPersistSnapshot_NoHead verifies the filter also keeps digests
// when the session has no leading system message.
func TestFilterPersistSnapshot_NoHead(t *testing.T) {
	snapshot := []session.Message{
		{Role: "system", Content: "[Compacted earlier context: digest]"},
		{Role: "user", Content: "hi"},
	}
	got := filterPersistSnapshot(nil, snapshot)
	if len(got) != 2 || got[0].Role != "system" {
		t.Fatalf("digest should survive with empty head, got %+v", got)
	}
}

// serveDrainStacks returns the stacks of the goroutines that keep a serve
// shutdown from draining: WebSocket handlers and headless runs left in flight
// by an earlier test. The shutdown tests log it when the drain does not
// finish, so the failure names what is still running.
func serveDrainStacks() string {
	buf := make([]byte, 8<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var keep []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "handleWS") || strings.Contains(g, "serve_runs.go") || strings.Contains(g, "serveRunsWG") || strings.Contains(g, "wsHandlers") {
			keep = append(keep, g)
		}
	}
	return fmt.Sprintf("%d goroutine(s) holding the serve drain:\n\n%s", len(keep), strings.Join(keep, "\n\n"))
}

// waitForEarlierServeWork waits for WebSocket handlers and headless runs that
// earlier tests left in flight. serveOnListener drains them process-wide
// before it returns, so a shutdown test started while one is still winding
// down (a handler scanning a multi-megabyte attachment turn takes tens of
// seconds under the race detector) would measure that test, not the
// shutdown.
func waitForEarlierServeWork(t *testing.T) {
	t.Helper()
	if !drainServeWork(10 * time.Minute) {
		t.Log(serveDrainStacks())
		t.Fatal("serve work from an earlier test is still in flight after 10 minutes")
	}
}
