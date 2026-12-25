package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/settings"
)

func openExternal(f *fixture) {
	f.srv.opts.Settings = func() settings.Settings {
		st := settings.Defaults()
		st.Agents.External = true
		return st
	}
}

// mcpCall posts one JSON-RPC request to the fixture's MCP server and
// returns what the stream said before the answer and the answer itself.
func mcpRPC(t *testing.T, f *fixture, token, method string, params any) (progress []string, result map[string]any, rpcErr map[string]any, status int) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", f.http.URL+"/api/v1/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var msgs []map[string]any
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				if err := json.Unmarshal([]byte(d), &m); err != nil {
					t.Fatalf("event %q: %v", d, err)
				}
				msgs = append(msgs, m)
			}
		}
	} else {
		raw, _ := io.ReadAll(res.Body)
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			msgs = append(msgs, m)
		}
	}
	for _, m := range msgs {
		if m["method"] != nil {
			p, _ := m["params"].(map[string]any)
			if s, ok := p["message"].(string); ok {
				progress = append(progress, s)
			}
			continue
		}
		result, _ = m["result"].(map[string]any)
		rpcErr, _ = m["error"].(map[string]any)
	}
	return progress, result, rpcErr, res.StatusCode
}

func toolText(t *testing.T, result map[string]any) (string, bool) {
	t.Helper()
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content: %v", result)
	}
	first, _ := content[0].(map[string]any)
	s, _ := first["text"].(string)
	isErr, _ := result["isError"].(bool)
	return s, isErr
}

// The MCP server as an AI app uses it: closed until the operator opens
// it, a 401 that says where to sign in, then a conversation started on a
// site, followed to its answer with the progress streamed first, found
// again in the list of live conversations and continued.
func TestAnAIOutsideTheHouseTalksToASitesAgentThroughMCP(t *testing.T) {
	f := newFixture(t).withToken()
	echoChat(t, f, "a.test")

	if _, _, _, st := mcpRPC(t, f, f.token, "initialize", map[string]any{}); st != http.StatusNotFound {
		t.Fatalf("closed: %d, want 404", st)
	}
	openExternal(f)
	req, _ := http.NewRequest("POST", f.http.URL+"/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), `resource_metadata="http://`) || !strings.Contains(res.Header.Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/api/v1/mcp") {
		t.Fatalf("without a token: %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}

	_, init, _, st := mcpRPC(t, f, f.token, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	if st != 200 || init["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize: %d %v", st, init)
	}
	_, list, _, _ := mcpRPC(t, f, f.token, "tools/list", nil)
	if b, _ := json.Marshal(list); !strings.Contains(string(b), `"start_conversation"`) || !strings.Contains(string(b), `"create_site"`) {
		t.Fatalf("tools: %s", b)
	}

	progress, out, _, _ := mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "start_conversation", "arguments": map[string]any{"site": "a.test", "text": "add a contact form"}, "_meta": map[string]any{"progressToken": "p1"}})
	answer, isErr := toolText(t, out)
	if isErr || !strings.Contains(answer, "done on this node: ") || !strings.Contains(answer, "add a contact form") {
		t.Fatalf("start: %v %q", isErr, answer)
	}
	if len(progress) == 0 {
		t.Fatal("no progress came before the answer")
	}
	id := ""
	for _, part := range strings.Split(strings.SplitN(answer, "\n", 2)[0], " · ") {
		if v, ok := strings.CutPrefix(part, "id: "); ok {
			id = v
		}
	}
	if id == "" {
		t.Fatalf("no id in %q", answer)
	}

	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "list_conversations", "arguments": map[string]any{}})
	if s, _ := toolText(t, out); !strings.Contains(s, `"id": "`+id+`"`) || !strings.Contains(s, `"site": "a.test"`) {
		t.Fatalf("list: %s", s)
	}
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "send_message", "arguments": map[string]any{"site": "a.test", "id": id, "text": "now in blue"}})
	if s, isErr := toolText(t, out); isErr || !strings.Contains(s, "now in blue") || strings.Contains(s, "add a contact form") {
		t.Fatalf("send: %v %q", isErr, s)
	}
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "read_conversation", "arguments": map[string]any{"site": "a.test", "id": id}})
	if s, _ := toolText(t, out); !strings.Contains(s, "add a contact form") || !strings.Contains(s, "now in blue") {
		t.Fatalf("read: %q", s)
	}
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "wait_for_answer", "arguments": map[string]any{"site": "a.test", "id": id}})
	if s, _ := toolText(t, out); !strings.Contains(s, "now in blue") {
		t.Fatalf("wait: %q", s)
	}
	// What the token may not do, the tool may not either.
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "send_message", "arguments": map[string]any{"site": "nope.test", "text": "x"}})
	if s, isErr := toolText(t, out); !isErr || !strings.Contains(s, "404") {
		t.Fatalf("unknown site: %v %q", isErr, s)
	}
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "api_call", "arguments": map[string]any{"method": "GET", "path": "/sites/a.test"}})
	if s, isErr := toolText(t, out); isErr || !strings.HasPrefix(s, "200\n") || !strings.Contains(s, `"domain": "a.test"`) {
		t.Fatalf("api_call: %v %q", isErr, s)
	}
	// The panel's cookie is not a way in: a tool calls the API again with
	// the request's credentials.
	if _, _, _, st := mcpRPC(t, f, "", "initialize", nil); st != 401 {
		t.Fatalf("nothing: %d", st)
	}
}

// From one node's MCP server, the network: every node with its numbers,
// a site created on the other one by name, and a conversation there,
// through the mesh.
func TestAnAIOutsideTheHouseWorksOnEveryNodeFromOne(t *testing.T) {
	port := meshPort(t)
	a, am := nodeFixture(t, "alpha", port)
	b, bm := nodeFixture(t, "beta", port)
	_, inv := a.call("POST", "/api/v1/nodes/invite", map[string]string{"endpoint": "198.51.100.1:51821"})
	if res, out := b.call("POST", "/api/v1/nodes/join", map[string]string{"code": inv["code"].(string)}); res.StatusCode != 200 {
		t.Fatalf("join: %d %s", res.StatusCode, text(out))
	}
	am.Gossip(context.Background())
	bm.Gossip(context.Background())
	echoChat(t, a, "a.test")
	echoChat(t, b, "b.test")
	openExternal(a)

	_, out, _, _ := mcpRPC(t, a, a.token, "tools/call", map[string]any{"name": "network", "arguments": map[string]any{}})
	s, isErr := toolText(t, out)
	if isErr || !strings.Contains(s, `"name": "alpha"`) || !strings.Contains(s, `"name": "beta"`) || !strings.Contains(s, "recommended_for_a_new_site") {
		t.Fatalf("network: %v %s", isErr, s)
	}
	_, out, _, _ = mcpRPC(t, a, a.token, "tools/call", map[string]any{"name": "create_site", "arguments": map[string]any{"node": "Beta", "domain": "new.test", "template": "static"}})
	if s, isErr := toolText(t, out); isErr {
		t.Fatalf("create on beta: %s", s)
	}
	if res, _ := b.call("GET", "/api/v1/sites/new.test", nil); res.StatusCode != 200 {
		t.Fatalf("the site is not on beta: %d", res.StatusCode)
	}
	if res, _ := a.call("GET", "/api/v1/sites/new.test", nil); res.StatusCode != 404 {
		t.Fatalf("the site is on alpha too: %d", res.StatusCode)
	}
	_, out, _, _ = mcpRPC(t, a, a.token, "tools/call", map[string]any{"name": "start_conversation", "arguments": map[string]any{"node": "beta", "site": "b.test", "text": "hello beta"}})
	if s, isErr := toolText(t, out); isErr || !strings.Contains(s, "done on this node: ") || !strings.Contains(s, "node: beta") {
		t.Fatalf("on beta: %v %q", isErr, s)
	}
	_, out, _, _ = mcpRPC(t, a, a.token, "tools/call", map[string]any{"name": "list_conversations", "arguments": map[string]any{}})
	if s, _ := toolText(t, out); !strings.Contains(s, `"node": "beta"`) || !strings.Contains(s, `"site": "b.test"`) {
		t.Fatalf("list across nodes: %s", s)
	}
	_, out, _, _ = mcpRPC(t, a, a.token, "tools/call", map[string]any{"name": "list_sites", "arguments": map[string]any{"node": "nowhere"}})
	if s, isErr := toolText(t, out); !isErr || !strings.Contains(s, "no node") {
		t.Fatalf("unknown node: %v %q", isErr, s)
	}
}

// The connector's sign-in, done as Claude's does it: discovery from the
// 401, registration, the operator's approval in the panel's own page, and
// the code exchanged with its PKCE verifier for a token that opens the
// MCP server. A code is good once, with its verifier, for its app.
func TestAnAIAppSignsInWithTheOperatorsApproval(t *testing.T) {
	f := newFixture(t).withToken()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, cookie *http.Cookie) (*http.Response, string) {
		req, _ := http.NewRequest("GET", f.http.URL+path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		res, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b)
	}
	if res, body := get("/.well-known/oauth-authorization-server", nil); strings.Contains(body, "issuer") {
		t.Fatalf("closed, the discovery answered: %d %s", res.StatusCode, body)
	}
	openExternal(f)
	_, meta := get("/.well-known/oauth-protected-resource/api/v1/mcp", nil)
	if !strings.Contains(meta, `"authorization_servers"`) || !strings.Contains(meta, f.http.URL) {
		t.Fatalf("resource metadata: %s", meta)
	}
	_, as := get("/.well-known/oauth-authorization-server", nil)
	if !strings.Contains(as, `"S256"`) || !strings.Contains(as, f.http.URL+"/oauth/token") {
		t.Fatalf("server metadata: %s", as)
	}
	// Through the panel's key in the path (the edge took it out and said
	// where it was), every address keeps it.
	res, keyed := f.call("GET", "/.well-known/oauth-authorization-server", nil, "X-Middleware-Base: /k/abc")
	if res.StatusCode != 200 || !strings.Contains(text(keyed), f.http.URL+"/k/abc/oauth/authorize") || !strings.Contains(text(keyed), `"issuer": "`+f.http.URL+`/k/abc"`) {
		t.Fatalf("keyed metadata: %s", text(keyed))
	}
	res, reg := f.call("POST", "/oauth/register", map[string]any{"client_name": "Claude", "redirect_uris": []string{"https://claude.ai/api/mcp/auth_callback"}})
	if res.StatusCode != 201 {
		t.Fatalf("register: %d %s", res.StatusCode, text(reg))
	}
	if res, _ := f.call("POST", "/oauth/register", map[string]any{"redirect_uris": []string{"http://evil.example/cb"}}); res.StatusCode != 400 {
		t.Fatalf("plain http elsewhere registered: %d", res.StatusCode)
	}
	client := reg["client_id"].(string)
	verifier := "a-long-random-verifier-of-the-client-0123456789abcdef"
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {client}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}, "response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "state": {"xyz"}}

	if _, body := get("/oauth/authorize?"+q.Encode(), nil); !strings.Contains(body, "Continue") || strings.Contains(body, `value="allow"`) {
		t.Fatalf("without a session: %s", body)
	}
	bad := url.Values{}
	for k, v := range q {
		bad[k] = v
	}
	bad.Set("redirect_uri", "https://evil.example/cb")
	if res, _ := get("/oauth/authorize?"+bad.Encode(), nil); res.StatusCode != 400 {
		t.Fatalf("a redirect it did not register: %d", res.StatusCode)
	}

	login, _ := json.Marshal(map[string]string{"password": "password-1"})
	lr, err := http.Post(f.http.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(login))
	if err != nil {
		t.Fatal(err)
	}
	lr.Body.Close()
	var session *http.Cookie
	for _, c := range lr.Cookies() {
		if c.Name == "mw_session" {
			session = c
		}
	}
	if session == nil {
		t.Fatalf("login: %d", lr.StatusCode)
	}
	if _, body := get("/oauth/authorize?"+q.Encode(), session); !strings.Contains(body, `value="allow"`) || !strings.Contains(body, "claude.ai") {
		t.Fatalf("consent: %s", body)
	}
	approve := func(decision, originHdr string) *http.Response {
		form := url.Values{}
		for k, v := range q {
			form[k] = v
		}
		form.Set("decision", decision)
		req, _ := http.NewRequest("POST", f.http.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", originHdr)
		req.AddCookie(session)
		res, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if res := approve("allow", "https://evil.example"); res.StatusCode != 403 {
		t.Fatalf("approval from another site: %d", res.StatusCode)
	}
	if res := approve("deny", f.http.URL); !strings.Contains(res.Header.Get("Location"), "error=access_denied") {
		t.Fatalf("deny: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	res = approve("allow", f.http.URL)
	loc, _ := url.Parse(res.Header.Get("Location"))
	code := loc.Query().Get("code")
	if res.StatusCode != 302 || code == "" || loc.Query().Get("state") != "xyz" || !strings.HasPrefix(loc.String(), "https://claude.ai/api/mcp/auth_callback?") {
		t.Fatalf("allow: %d %q", res.StatusCode, loc)
	}
	exchange := func(code, verifier string) (int, map[string]any) {
		form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}, "code_verifier": {verifier}}
		res, err := http.PostForm(f.http.URL+"/oauth/token", form)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	if st, out := exchange(code, "wrong-verifier"); st != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %v", st, out)
	}
	// The code went with that attempt: a new approval for the right one.
	res = approve("allow", f.http.URL)
	loc, _ = url.Parse(res.Header.Get("Location"))
	code = loc.Query().Get("code")
	st, tok := exchange(code, verifier)
	token, _ := tok["access_token"].(string)
	if st != 200 || token == "" || tok["token_type"] != "Bearer" {
		t.Fatalf("token: %d %v", st, tok)
	}
	if st, _ := exchange(code, verifier); st != 400 {
		t.Fatalf("a code used twice: %d", st)
	}
	if _, init, _, st := mcpRPC(t, f, token, "initialize", map[string]any{}); st != 200 || init["serverInfo"] == nil {
		t.Fatalf("the token on the MCP server: %d %v", st, init)
	}
	if res, list := f.call("GET", "/api/v1/auth/tokens", nil); res.StatusCode != 200 || !strings.Contains(text(list), `"AI: Claude"`) {
		t.Fatalf("the token is not listed: %s", text(list))
	}
}

// A Claude app cuts a tool call at 60 seconds and calls its outcome
// unknown, whatever progress arrived: the first start_conversation from
// claude.ai, asked to wait 540, was cut so while its turn ran. A call
// that follows a turn returns "still at work" before that, however long
// it was asked to wait, counting the time spent before the turn began,
// and wait_for_answer then picks the answer up.
func TestAToolThatFollowsATurnReturnsBeforeTheAppCutsIt(t *testing.T) {
	if mcpWait >= 60*time.Second || mcpMaxWait >= 60*time.Second {
		t.Fatalf("waits %v / %v reach the 60 s an AI app gives one tool call", mcpWait, mcpMaxWait)
	}
	late := &mcpCall{args: map[string]any{"wait_seconds": 540.0}, at: time.Now().Add(-10 * time.Second)}
	if d := late.wait(); d > mcpMaxWait-10*time.Second || d < mcpMaxWait-11*time.Second {
		t.Fatalf("a call 10 s old asked for 540 follows %v, want %v less those 10 s", d, mcpMaxWait)
	}
	if d := (&mcpCall{args: map[string]any{}, at: time.Now().Add(-time.Minute)}).wait(); d != 0 {
		t.Fatalf("a call past its time follows %v more", d)
	}

	// The same through the server, with the limit shrunk to keep the test short.
	defer func(w, m time.Duration) { mcpWait, mcpMaxWait = w, m }(mcpWait, mcpMaxWait)
	mcpWait, mcpMaxWait = time.Second, 2*time.Second
	f := newFixture(t).withToken()
	openExternal(f)
	release := make(chan struct{})
	reg := agent.NewRegistry()
	reg.Register(holdingProvider{key: "claude", release: release})
	os.MkdirAll(filepath.Join(f.root, "sites", "a.test"), 0o755)
	m := chat.New(chat.Options{Root: f.root, Bus: f.bus, Registry: reg, Limits: settings.Agents{MaxConcurrent: 4, DefaultProvider: "claude"}})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && m.Running("a.test"); time.Sleep(20 * time.Millisecond) {
		}
	})
	f.srv.RegisterAgents(AgentsOptions{Registry: reg, Chat: m})

	began := time.Now()
	_, out, _, _ := mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "start_conversation", "arguments": map[string]any{"site": "a.test", "text": "build a game", "wait_seconds": 540}})
	took := time.Since(began)
	answer, isErr := toolText(t, out)
	if isErr || !strings.Contains(answer, "still at work") || !strings.Contains(answer, "wait_for_answer") {
		t.Fatalf("start: %v %q", isErr, answer)
	}
	if took > mcpMaxWait+mcpPoll+time.Second {
		t.Fatalf("start took %v asked for 540 s with a limit of %v", took, mcpMaxWait)
	}
	id := ""
	for _, part := range strings.Split(strings.SplitN(answer, "\n", 2)[0], " · ") {
		if v, ok := strings.CutPrefix(part, "id: "); ok {
			id = v
		}
	}
	if id == "" {
		t.Fatalf("no id in %q", answer)
	}
	close(release)
	released = true
	_, out, _, _ = mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "wait_for_answer", "arguments": map[string]any{"site": "a.test", "id": id, "wait_seconds": 540}})
	if s, isErr := toolText(t, out); isErr || !strings.Contains(s, "ok") || strings.Contains(s, "still at work") {
		t.Fatalf("wait: %v %q", isErr, s)
	}
}
