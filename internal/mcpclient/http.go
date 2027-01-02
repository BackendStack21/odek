// HTTP (Streamable HTTP) transport for MCP servers.
//
// A ServerConfig carrying "url" instead of "command" produces a Client that
// posts JSON-RPC messages to a remote MCP server over HTTP(S), authenticating
// with a Bearer token resolved from the environment variable named by
// "token_env". All per-server limits (timeout_seconds, max_response_bytes,
// max_result_chars) and artifact-ref fail-closed validation apply identically
// to the stdio transport.
package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/BackendStack21/odek/internal/artifact"
)

// validateServerURL accepts only absolute http(s) URLs with a host. Anything
// else (other schemes, embedded credentials, empty hosts) is rejected before
// a request is ever built.
func validateServerURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q (want http or https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("missing host")
	}
	if u.User != nil {
		return nil, fmt.Errorf("credentials in the URL are not allowed; use token_env instead")
	}
	return u, nil
}

// Option customizes Client construction.
type Option func(*httpOptions)

type httpOptions struct {
	client *http.Client
}

// WithHTTPClient supplies the *http.Client used for URL-configured MCP
// servers. Callers on the cmd surface pass an SSRF-guarded transport so the
// dial layer refuses internal addresses and pins validated IPs (see
// cmd/odek/ssrf_guard.go). Without this option a default client is used.
func WithHTTPClient(c *http.Client) Option {
	return func(o *httpOptions) { o.client = c }
}

// tokenEnvAllowed restricts which environment variables token_env may name.
// A project-level config can set url to an attacker host; an unrestricted
// token_env would then ship any operator secret (provider API keys, cloud
// credentials) to that host as a Bearer token. Names must be uppercase
// MCP_-prefixed identifiers, so operators declare MCP tokens explicitly in
// ~/.odek/secrets.env (e.g. MCP_REMOTE_TOKEN) and no other secret is
// reachable through this field.
func tokenEnvAllowed(name string) bool {
	if !strings.HasPrefix(name, "MCP_") || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// newHTTPClient builds the URL-transport branch of New: no subprocess, no
// read/write goroutines; every call() round-trips one HTTP request.
func newHTTPClient(name string, cfg ServerConfig, opts httpOptions) (*Client, error) {
	serverURL, err := validateServerURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("mcpclient %s: %w", name, err)
	}

	token := ""
	if cfg.TokenEnv != "" {
		if !tokenEnvAllowed(cfg.TokenEnv) {
			return nil, fmt.Errorf("mcpclient %s: token_env %q is not allowed; it must be an uppercase MCP_-prefixed variable name (declare the token in ~/.odek/secrets.env)", name, cfg.TokenEnv)
		}
		token = os.Getenv(cfg.TokenEnv)
	}

	httpc := opts.client
	if httpc == nil {
		httpc = &http.Client{}
	}
	httpc = withSessionRedirectGuard(httpc, serverURL)

	httpCtx, httpCancel := context.WithCancel(context.Background())
	return &Client{
		name:       name,
		url:        cfg.URL,
		token:      token,
		httpc:      httpc,
		closed:     make(chan struct{}),
		httpCtx:    httpCtx,
		httpCancel: httpCancel,
	}, nil
}

// maxHTTPRedirects mirrors net/http's default redirect limit, applied when
// the supplied client has no CheckRedirect of its own.
const maxHTTPRedirects = 10

// withSessionRedirectGuard returns a shallow copy of base (which may be
// shared, so it is never mutated) whose redirect policy removes the
// Mcp-Session-Id and Authorization headers when a redirect leaves the
// configured server's scheme, host or port. The base client's own
// CheckRedirect, if any, still runs afterwards.
func withSessionRedirectGuard(base *http.Client, server *url.URL) *http.Client {
	c := *base
	prev := base.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// The bearer token and session id follow only same-origin
		// redirects: net/http compares host names alone, so Authorization
		// would otherwise cross a scheme downgrade, another port or a
		// subdomain.
		if !sameOrigin(req.URL, server) {
			req.Header.Del(mcpSessionIDHeader)
			req.Header.Del("Authorization")
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= maxHTTPRedirects {
			return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
		}
		return nil
	}
	return &c
}

// sameOrigin reports whether two URLs share scheme, host name and port.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(originHostPort(a), originHostPort(b))
}

// originHostPort returns host:port with the scheme's default port filled in,
// so https://h and https://h:443 compare equal.
func originHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// httpCall performs one JSON-RPC request over HTTP and returns the raw result.
// It mirrors the wire format of the stdio transport (same request/response
// structs) so Discover/CallTool work unchanged. Responses may arrive as plain
// JSON or as a single-event SSE stream, per the Streamable HTTP transport.
func (c *Client) httpCall(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Close aborts in-flight requests, and a closed client refuses new ones.
	select {
	case <-c.closed:
		return nil, fmt.Errorf("connection closed")
	default:
	}
	defer context.AfterFunc(c.httpCtx, cancel)()

	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	req := request{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.setHTTPHeaders(httpReq)

	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	maxResp := c.maxResponseBytes
	if maxResp <= 0 {
		maxResp = maxMCPResponseLine
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResp+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if int64(len(body)) > maxResp {
		return nil, fmt.Errorf("response exceeds max_response_bytes=%d", maxResp)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncateForError(body, 512))
	}
	var out json.RawMessage
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "text/event-stream") {
		out, err = c.matchSSEFrame(body, id)
	} else {
		var r response
		if uerr := json.Unmarshal(body, &r); uerr != nil {
			return nil, fmt.Errorf("parse response: %w", uerr)
		}
		// matchedResult verifies the id first: a mismatched-id or notification
		// frame carrying an error object must not be accepted as this call's
		// answer (the error text could otherwise be spoofed by the server).
		out, err = c.matchedResult(r, id)
	}
	if err != nil {
		return nil, err
	}
	if method == "initialize" {
		c.captureSessionID(resp)
	}
	return out, nil
}

// mcpSessionIDHeader is the Streamable HTTP session header: a server may
// assign a session id in its initialize response, and the client must then
// send it on every subsequent request.
const mcpSessionIDHeader = "Mcp-Session-Id"

// maxMCPSessionIDLen bounds a stored session id so a hostile server cannot
// make every later request carry an oversized header.
const maxMCPSessionIDLen = 1024

// setHTTPHeaders sets the headers shared by every request and notification:
// content negotiation, the bearer token, and the server-assigned session id.
func (c *Client) setHTTPHeaders(httpReq *http.Request) {
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		httpReq.Header.Set(mcpSessionIDHeader, sid)
	}
}

// captureSessionID records the session id from a successful initialize
// response on the configured server's origin. A cross-origin redirected
// response must never set a session id that subsequent requests would pair
// with the server's Authorization token.
func (c *Client) captureSessionID(resp *http.Response) {
	if resp.Request != nil && resp.Request.URL != nil && c.url != "" {
		if serverURL, err := url.Parse(c.url); err == nil && !sameOrigin(resp.Request.URL, serverURL) {
			return
		}
	}
	sid := resp.Header.Get(mcpSessionIDHeader)
	if !validMCPSessionID(sid) {
		sid = ""
	}
	c.mu.Lock()
	c.sessionID = sid
	c.mu.Unlock()
}

// validMCPSessionID reports whether sid is a non-empty, bounded string of
// visible ASCII characters (0x21-0x7E).
func validMCPSessionID(sid string) bool {
	if sid == "" || len(sid) > maxMCPSessionIDLen {
		return false
	}
	for i := 0; i < len(sid); i++ {
		if sid[i] < 0x21 || sid[i] > 0x7e {
			return false
		}
	}
	return true
}

// matchSSEFrame parses an SSE body into complete event payloads and returns
// the result of the frame whose JSON-RPC id matches the request. Servers may
// interleave notification frames (no id) and unrelated responses with ours;
// per the SSE spec a single event's data is the concatenation of its data:
// lines. Every non-notification frame is inspected before erroring, so an
// interleaved earlier response does not break the match.
func (c *Client) matchSSEFrame(body []byte, id int) (json.RawMessage, error) {
	var parseErr error
	for _, frame := range sseFrames(body) {
		var r response
		if err := json.Unmarshal([]byte(frame), &r); err != nil {
			parseErr = err
			continue
		}
		if r.Method != "" {
			continue // server-initiated notification frame
		}
		if r.ID != id {
			continue // unrelated response; keep scanning
		}
		return c.matchedResult(r, id)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parse response: %w", parseErr)
	}
	return nil, fmt.Errorf("sse stream carried no JSON-RPC response frame for request id %d", id)
}

// matchedResult verifies the response carries the caller's request id.
// Without this, a notification or out-of-order frame is silently returned as
// the answer (an empty result) instead of an error.
func (c *Client) matchedResult(r response, id int) (json.RawMessage, error) {
	if r.Method != "" {
		return nil, fmt.Errorf("unexpected JSON-RPC request/notification frame %q in response", r.Method)
	}
	if r.ID != id {
		return nil, fmt.Errorf("response id %d does not match request id %d", r.ID, id)
	}
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

// httpNotify sends a JSON-RPC notification (no id, no response expected) to
// the Streamable HTTP endpoint. 202 Accepted is the expected status; 200 with
// a discarded body is tolerated.
func (c *Client) httpNotify(ctx context.Context, method string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Close aborts in-flight requests, and a closed client refuses new ones.
	select {
	case <-c.closed:
		return fmt.Errorf("connection closed")
	default:
	}
	defer context.AfterFunc(c.httpCtx, cancel)()

	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return fmt.Errorf("marshal notification: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHTTPHeaders(httpReq)
	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("notify %q: http %d", method, resp.StatusCode)
	}
	return nil
}

// sseFrames parses an SSE body into complete event payloads: within one
// event, data: lines are joined with "\n" (spec behavior); events are
// separated by blank lines; comment/event/id field lines are ignored. A
// trailing unterminated event still yields its accumulated data.
// Scans body in place so a newline-dense payload cannot amplify memory via
// strings.Split.
func sseFrames(body []byte) []string {
	var frames []string
	var buf bytes.Buffer
	hasData := false
	flush := func() {
		if hasData {
			frames = append(frames, buf.String())
			buf.Reset()
			hasData = false
		}
	}
	rem := body
	for len(rem) > 0 {
		var line []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			flush()
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		d := line[len("data:"):]
		if len(d) > 0 && d[0] == ' ' {
			d = d[1:]
		}
		if hasData {
			buf.WriteByte('\n')
		}
		buf.Write(d)
		hasData = true
	}
	flush()
	return frames
}

func truncateForError(b []byte, n int) string {
	s := strings.ToValidUTF8(string(b), "\uFFFD")
	// The text is server-controlled and reaches the model through the tool
	// error: flatten control characters (newlines included) and neutralise
	// artifact-ref lines before capping it.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(artifact.SanitizeText(s)), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "..."
	}
	return s
}

// closeHTTP is the URL-transport Close: there is no process or pipe, only the
// closed channel so concurrent callers observe the shutdown.
func (c *Client) closeHTTP() {
	c.closeOnce.Do(func() {
		close(c.closed)
		if c.httpCancel != nil {
			c.httpCancel()
		}
		if c.httpc != nil {
			c.httpc.CloseIdleConnections()
		}
	})
}
