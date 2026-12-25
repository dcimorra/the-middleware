package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/chat"
)

// The house as an MCP server (Model Context Protocol, streamable HTTP):
// what lets an AI outside it (Claude on a phone, Claude Code, any agent
// that speaks MCP) look at the network, choose a node, create a site and
// talk to the sites' agents in their conversations, reading each answer
// as it is written.
//
// Every tool is a call to the API itself, made in-process with the
// caller's own credentials (dispatch): what a tool may do is what the
// token may do, the scopes, the delegates' grants and the mesh included,
// and nothing here decides it a second time. A tool for another node goes
// through /nodes/{id}/api/…, as the panel does.
//
// Off until the operator turns it on (settings agents.external): an
// address that answers would say the panel is there.

// mcpProtocol is the newest revision this server speaks; a client asking
// for one of mcpProtocols is answered in its own.
const mcpProtocol = "2025-06-18"

var mcpProtocols = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// mcpWait is how long a tool that talks to an agent follows its turn
// before it answers "still working", counted from the moment the call
// arrived; mcpMaxWait is the most a caller may ask for. Both stay under
// the 60 seconds the Claude apps give one tool call: they used to be 240
// and 540, on the belief that progress notifications kept a call open,
// and the first real start_conversation from claude.ai was cut at 60 s
// with its outcome "unknown" though the turn had started. A turn longer
// than this is followed with wait_for_answer, one short call after
// another. Raising them again breaks every claude.ai and Claude Code user.
var (
	mcpWait    = 45 * time.Second
	mcpMaxWait = 50 * time.Second
)

// mcpPoll is how often a turn being followed is read: the same reading
// works on this node and on another one through the mesh, where this
// node's event bus does not reach.
var mcpPoll = 1500 * time.Millisecond

// externalOn says the operator opened the house to AI tools outside it.
func (s *Server) externalOn() bool { return s.opts.Settings().Agents.External }

// recorder is a ResponseWriter for the in-process calls.
type recorder struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.h }
func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.buf.Write(b)
}
func (r *recorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}
func (r *recorder) Flush() {}

// apiError is an answer of the API above 399, as a tool reports it.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

// dispatch makes one call to this API with the credentials of r, on node
// (empty or this node's id or name: here). path is under /api/v1, with
// or without the prefix, and may carry a query.
func (s *Server) dispatch(r *http.Request, node, method, path string, body any) (int, []byte, error) {
	path = strings.TrimPrefix(path, Prefix)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	id, err := s.nodeID(node)
	if err != nil {
		return 0, nil, err
	}
	if id != "" {
		path = "/nodes/" + url.PathEscape(id) + "/api" + path
	}
	var rd io.Reader
	raw, isRaw := body.([]byte)
	if isRaw {
		rd = bytes.NewReader(raw)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(r.Context(), strings.ToUpper(method), Prefix+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if isRaw {
		req.Header.Set("Content-Type", "application/octet-stream")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a := r.Header.Get("Authorization"); a != "" {
		req.Header.Set("Authorization", a)
	}
	req.RemoteAddr, req.Host = r.RemoteAddr, r.Host
	rec := &recorder{h: http.Header{}}
	s.ServeHTTP(rec, req)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.buf.Bytes(), nil
}

// callJSON is dispatch for a JSON answer: an answer above 399 is an
// *apiError with the API's message, out (when not nil) the decoded body.
func (s *Server) callJSON(r *http.Request, node, method, path string, body, out any) (int, error) {
	code, raw, err := s.dispatch(r, node, method, path, body)
	if err != nil {
		return code, err
	}
	if code >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		return code, &apiError{Status: code, Message: e.Error}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return code, fmt.Errorf("%s %s: %v", method, path, err)
		}
	}
	return code, nil
}

// nodeID is the id of node in the network, or "" for this node (also
// when the house is in no network). A name is taken as well as an id,
// whatever its case: an AI is told the names.
func (s *Server) nodeID(node string) (string, error) {
	node = strings.TrimSpace(node)
	if node == "" || node == "self" || node == "local" {
		return "", nil
	}
	m, err := s.meshOf()
	if err != nil || !m.InNetwork() {
		self := ""
		if err == nil {
			self = m.Self().Name
		}
		if strings.EqualFold(node, self) {
			return "", nil
		}
		return "", fmt.Errorf("this node is in no network: %q is not a node here (leave node out)", node)
	}
	if self := m.Self(); node == self.ID || strings.EqualFold(node, self.Name) {
		return "", nil
	}
	for _, x := range m.Members() {
		if x.ID == node || strings.EqualFold(x.Name, node) {
			return x.ID, nil
		}
	}
	return "", fmt.Errorf("%q is no node of the network; the tool network lists them", node)
}

// rpcMsg is one JSON-RPC 2.0 message.
type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpOut is where a call's notifications go while it runs: an SSE
// stream when the client takes one, nowhere otherwise.
type mcpOut struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	sse    bool
	token  json.RawMessage
	count  int
	broken bool
}

func (o *mcpOut) send(m rpcMsg) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.sse || o.broken {
		return
	}
	b, _ := json.Marshal(m)
	if _, err := fmt.Fprintf(o.w, "event: message\ndata: %s\n\n", b); err != nil {
		o.broken = true
		return
	}
	_ = http.NewResponseController(o.w).Flush()
}

// progress tells the client what the agent is doing: a progress
// notification when it gave a token for one, a log message otherwise.
func (o *mcpOut) progress(msg string) {
	if o == nil || !o.sse {
		return
	}
	o.mu.Lock()
	o.count++
	n := o.count
	o.mu.Unlock()
	if len(o.token) > 0 {
		o.send(rpcMsg{JSONRPC: "2.0", Method: "notifications/progress", Params: mustJSON(map[string]any{"progressToken": o.token, "progress": n, "message": msg})})
		return
	}
	o.send(rpcMsg{JSONRPC: "2.0", Method: "notifications/message", Params: mustJSON(map[string]any{"level": "info", "logger": "middleware", "data": msg})})
}

// ping keeps an idle stream open through a tunnel that drops a quiet
// connection (Cloudflare's, at 100 seconds).
func (o *mcpOut) ping() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.sse || o.broken {
		return
	}
	if _, err := io.WriteString(o.w, ": ping\n\n"); err != nil {
		o.broken = true
		return
	}
	_ = http.NewResponseController(o.w).Flush()
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (s *Server) registerMCP() {
	s.Handle("POST", Prefix+"/mcp", "The house as an MCP server (streamable HTTP, JSON-RPC): the tools an AI outside it uses to see the network, create sites and talk to the sites' agents. Only while settings agents.external is on", s.mcpPost)
	s.Handle("GET", Prefix+"/mcp", "The MCP server's stream of its own messages: none, 405", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if !s.externalOn() {
			return nil, Errorf(http.StatusNotFound, "no such route")
		}
		w.Header().Set("Allow", "POST")
		return nil, Errorf(http.StatusMethodNotAllowed, "this server sends nothing of its own: POST a request")
	})
	s.Handle("DELETE", Prefix+"/mcp", "End an MCP session: the server keeps none → {ok}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if !s.externalOn() {
			return nil, Errorf(http.StatusNotFound, "no such route")
		}
		return OK, nil
	})
}

func (s *Server) mcpPost(w http.ResponseWriter, r *http.Request) (any, error) {
	if !s.externalOn() {
		return nil, Errorf(http.StatusNotFound, "no such route")
	}
	c := auth.FromContext(r.Context())
	if c.Via == auth.ViaCookie {
		// The tools call the API again with the request's credentials,
		// and a cookie is the panel's, behind its own CSRF rules.
		return nil, Errorf(http.StatusForbidden, "the MCP server takes an API token (Authorization: Bearer), not the panel's session")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		return nil, Errorf(http.StatusBadRequest, "body: %v", err)
	}
	raw = bytes.TrimSpace(raw)
	var msgs []rpcMsg
	batch := len(raw) > 0 && raw[0] == '['
	if batch {
		err = json.Unmarshal(raw, &msgs)
	} else {
		var m rpcMsg
		err = json.Unmarshal(raw, &m)
		msgs = []rpcMsg{m}
	}
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, rpcMsg{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: " + err.Error()}})
		return Handled, nil
	}
	var reqs []rpcMsg
	for _, m := range msgs {
		if m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null" {
			reqs = append(reqs, m)
		}
	}
	if len(reqs) == 0 {
		// Notifications and responses only: nothing to answer.
		w.WriteHeader(http.StatusAccepted)
		return Handled, nil
	}
	out := &mcpOut{w: w}
	if !batch && reqs[0].Method == "tools/call" && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		out.sse = true
		var p struct {
			Meta struct {
				ProgressToken json.RawMessage `json:"progressToken"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(reqs[0].Params, &p)
		out.token = p.Meta.ProgressToken
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					out.ping()
				}
			}
		}()
		res := s.mcpHandle(r, reqs[0], out)
		out.send(res)
		return Handled, nil
	}
	var answers []rpcMsg
	for _, m := range reqs {
		answers = append(answers, s.mcpHandle(r, m, out))
	}
	if batch {
		WriteJSON(w, http.StatusOK, answers)
	} else {
		WriteJSON(w, http.StatusOK, answers[0])
	}
	return Handled, nil
}

func (s *Server) mcpHandle(r *http.Request, m rpcMsg, out *mcpOut) rpcMsg {
	ans := rpcMsg{JSONRPC: "2.0", ID: m.ID}
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		v := mcpProtocol
		for _, x := range mcpProtocols {
			if x == p.ProtocolVersion {
				v = x
			}
		}
		ans.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}, "logging": map[string]any{}},
			"serverInfo":      map[string]any{"name": "middleware", "title": "The Middleware", "version": s.opts.Version},
			"instructions":    mcpInstructions,
		}
	case "ping":
		ans.Result = map[string]any{}
	case "logging/setLevel":
		ans.Result = map[string]any{}
	case "tools/list":
		list := make([]map[string]any, 0, len(mcpTools))
		for _, t := range mcpTools {
			list = append(list, map[string]any{"name": t.Name, "title": t.Title, "description": t.Description, "inputSchema": t.Schema, "annotations": t.Annotations})
		}
		ans.Result = map[string]any{"tools": list}
	case "resources/list":
		ans.Result = map[string]any{"resources": []any{}}
	case "prompts/list":
		ans.Result = map[string]any{"prompts": []any{}}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			ans.Error = &rpcError{Code: -32602, Message: err.Error()}
			return ans
		}
		var tool *mcpTool
		for i := range mcpTools {
			if mcpTools[i].Name == p.Name {
				tool = &mcpTools[i]
			}
		}
		if tool == nil {
			ans.Error = &rpcError{Code: -32602, Message: "no such tool: " + p.Name}
			return ans
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		text, err := tool.Run(&mcpCall{s: s, r: r, out: out, args: p.Arguments, at: time.Now()})
		if err != nil {
			ans.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": err.Error()}}, "isError": true}
			return ans
		}
		ans.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
	default:
		ans.Error = &rpcError{Code: -32601, Message: "method not found: " + m.Method}
	}
	return ans
}

const mcpInstructions = `The Middleware runs websites, each in its own process, on one or more nodes (machines) of a network. Every site has conversations with an AI agent that works inside that site's folder: that agent writes the code, deploys and restarts the site.

To do a site's work yourself, where you are, and have the house only put it online: create_site (template static for a plain site), then write_files (or ship_link for a whole folder from a shell), run_command for an install, restart_site for a site with a process. To have the site's own agent do it instead, talk to it: start_conversation (a new one) or send_message (an existing one); both follow the agent's turn and return its answer, streaming progress while it works. Each call follows the turn for under a minute; if the answer is not back when it returns, call wait_for_answer, again and again, until it is: a turn that builds something takes several minutes. list_conversations shows the live conversations of every node; read_conversation reads one.

Before creating a site, call network to see the nodes, their sites and their resources. If the user named a node, use it. If not, choose the one network recommends (online, most headroom) and say which you chose. api_routes and api_call reach everything else the panel can do, on any node.`

// mcpTool is one tool.
type mcpTool struct {
	Name, Title, Description string
	Schema                   map[string]any
	Annotations              map[string]any
	Run                      func(c *mcpCall) (string, error)
}

// mcpCall is one tools/call.
type mcpCall struct {
	s    *Server
	r    *http.Request
	out  *mcpOut
	args map[string]any
	// at is when the call arrived: the wait is counted from it, so the
	// time spent reading and sending before following a turn comes out
	// of it instead of pushing the answer past the client's limit.
	at time.Time
}

func (c *mcpCall) str(k string) string {
	switch v := c.args[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return fmt.Sprint(v)
	}
	return ""
}

func (c *mcpCall) num(k string, def float64) float64 {
	switch v := c.args[k].(type) {
	case float64:
		return v
	case string:
		var f float64
		if _, err := fmt.Sscan(v, &f); err == nil {
			return f
		}
	}
	return def
}

func (c *mcpCall) flag(k string) bool {
	v, _ := c.args[k].(bool)
	return v
}

func (c *mcpCall) strs(k string) []string {
	var out []string
	switch v := c.args[k].(type) {
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case string:
		for _, x := range strings.Split(v, ",") {
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, x)
			}
		}
	}
	return out
}

func (c *mcpCall) need(k string) (string, error) {
	v := c.str(k)
	if v == "" {
		return "", fmt.Errorf("%s is required", k)
	}
	return v, nil
}

func (c *mcpCall) get(node, path string, out any) error {
	_, err := c.s.callJSON(c.r, node, "GET", path, nil, out)
	return err
}

func pretty(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func props(kv ...any) map[string]any {
	p := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i].(string)] = kv[i+1]
	}
	return p
}

func schema(required []string, kv ...any) map[string]any {
	s := map[string]any{"type": "object", "properties": props(kv...)}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

var (
	nodeProp  = strProp("The node (its name or id) the site is on; leave out for the node this panel runs on. list_conversations and network say which node holds what.")
	siteProp  = strProp(`The site's domain (or a project's name); "middleware" is the house's own conversation, about the installation itself.`)
	idProp    = strProp("The conversation's id, as list_conversations gives it; leave out for the site's first conversation.")
	waitProp  = map[string]any{"type": "number", "description": "How many seconds to follow the agent's turn before returning (default 45, at most 50: an AI app cuts a tool call at 60). Whatever is not back by then, call wait_for_answer again to keep following it."}
	readOnly  = map[string]any{"readOnlyHint": true, "openWorldHint": false}
	writes    = map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false}
	maybeBoth = map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false}
)

var mcpTools []mcpTool

func init() {
	mcpTools = []mcpTool{
		{Name: "network", Title: "Nodes, sites and resources",
			Description: "Every node of the network with its sites (how many, serving, stopped, in trouble), its CPU, memory, disk and load now, and how many agent turns are at work, plus the node recommended for a new site (online, with the most headroom). Call it before creating a site when the user did not say where.",
			Schema:      schema(nil), Annotations: readOnly, Run: mcpNetwork},
		{Name: "node_resources", Title: "One node's resources",
			Description: "One node's machine in detail: CPU (and disk wait), memory, swap, disk, load, the recent stretches under strain with who caused them, and the agents' capacity (turns running, of how many).",
			Schema:      schema(nil, "node", nodeProp), Annotations: readOnly, Run: mcpNodeResources},
		{Name: "list_sites", Title: "Sites of a node",
			Description: "The sites of a node: domain, mode, whether it answers, its error if any. details=true adds each manifest.",
			Schema:      schema(nil, "node", nodeProp, "details", map[string]any{"type": "boolean"}), Annotations: readOnly, Run: mcpListSites},
		{Name: "get_site", Title: "One site",
			Description: "One site in full, its manifest included.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp), Annotations: readOnly, Run: mcpGetSite},
		{Name: "create_site", Title: "Create a site",
			Description: `Create a site on a node. The user's choice of node always wins; without one, pass node "auto" to put it on the node network recommends. template is one of static, node, go, docker, fastapi, django, php, astro, project (a project answers no hostname); repository (owner/name) builds it from a GitHub repository when the GitHub module is on. Afterwards either do the work yourself and ship the files (write_files, or ship_link for a whole folder from a shell), or start_conversation on the new site to have its agent build it.`,
			Schema: schema([]string{"domain"}, "node", strProp(`The node (name or id), or "auto" for the one with the most headroom. Leave out for the node this panel runs on.`),
				"domain", strProp("The site's domain (example.com) or a project's name (no dot)."),
				"template", strProp("static, node, go, docker, fastapi, django, php, astro or project."),
				"repository", strProp("A GitHub repository, owner/name, to build the site from."),
				"branch", strProp("The repository's branch."),
				"manifest", map[string]any{"type": "object", "description": "A whole site.json instead of a template."}),
			Annotations: writes, Run: mcpCreateSite},
		{Name: "list_conversations", Title: "Live conversations",
			Description: "Every conversation the panel holds and has not deleted, on every node (or one), the last used first: node, site, id, title, number of messages, whether its agent is at work now or waiting for an answer, and favourites.",
			Schema:      schema(nil, "node", strProp("Only this node (name or id); leave out for every node."), "site", strProp("Only this site's.")), Annotations: readOnly, Run: mcpListConversations},
		{Name: "read_conversation", Title: "Read a conversation",
			Description: "A conversation's last messages (turns, 10 by default), and what its agent has said so far if it is at work.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp, "id", idProp, "turns", map[string]any{"type": "number", "description": "How many of the last messages (default 10, at most 100)."}), Annotations: readOnly, Run: mcpReadConversation},
		{Name: "start_conversation", Title: "Start a conversation",
			Description: "Open a new conversation with a site's agent and send it the first message; follows the agent's turn, streaming what it says and does, and returns its answer and the conversation's id for send_message.",
			Schema: schema([]string{"site", "text"}, "node", nodeProp, "site", siteProp, "text", strProp("The first message."),
				"title", strProp("A title; the first message titles it otherwise."),
				"sites", map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Other sites of the same node the conversation works on too."},
				"provider", strProp("Another agent than the site's (claude, codex…)."), "model", strProp("A model of that agent."), "wait_seconds", waitProp),
			Annotations: writes, Run: mcpStart},
		{Name: "send_message", Title: "Send a message",
			Description: "Send a message in an existing conversation and follow the agent's turn, streaming what it says and does; returns its answer. While a turn runs the message waits in line and goes after it.",
			Schema: schema([]string{"site", "text"}, "node", nodeProp, "site", siteProp, "id", idProp, "text", strProp("The message."),
				"provider", strProp("Another agent for this message."), "model", strProp("A model of that agent."), "wait_seconds", waitProp),
			Annotations: writes, Run: mcpSend},
		{Name: "wait_for_answer", Title: "Wait for the answer",
			Description: "Follow a conversation's turn until its agent answers (or wait_seconds pass) and return the answer; at once when it is not at work.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp, "id", idProp, "wait_seconds", waitProp), Annotations: readOnly, Run: mcpWaitAnswer},
		{Name: "stop_turn", Title: "Stop the agent",
			Description: "Stop the turn a conversation's agent is working on; what it said is kept.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp, "id", idProp), Annotations: maybeBoth, Run: mcpStop},
		{Name: "list_files", Title: "List a site's files",
			Description: "A folder of a site: names, sizes, folders.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp, "path", strProp("The folder, from the site's own (default).")), Annotations: readOnly, Run: mcpListFiles},
		{Name: "read_file", Title: "Read a site's file",
			Description: "A file of a site, as text (base64 when it is not text).",
			Schema:      schema([]string{"site", "path"}, "node", nodeProp, "site", siteProp, "path", strProp("The file, from the site's folder: public/index.html")), Annotations: readOnly, Run: mcpReadFile},
		{Name: "write_files", Title: "Write files into a site",
			Description: "Write files into a site's folder (folders made as needed), each replacing what was there whole, so the site never serves half a file; a static site serves them at once, a site with a process takes them on restart (restart: true, or restart_site). For the work you do yourself: the house only takes the files and puts them online. A big file goes in pieces over several calls (offset = bytes sent before, done false but on the last). The site's site.json is checked as a manifest. For a whole folder on disk, ship_link is one request instead.",
			Schema: schema([]string{"site", "files"}, "node", nodeProp, "site", siteProp,
				"files", map[string]any{"type": "array", "description": "The files.", "items": map[string]any{"type": "object", "required": []string{"path", "content"}, "properties": map[string]any{
					"path":     strProp("Where it goes, from the site's folder: public/index.html"),
					"content":  strProp("The content: text, or base64 with encoding base64."),
					"encoding": strProp("text (default) or base64, for a binary file."),
					"offset":   map[string]any{"type": "number", "description": "For a file in pieces: the bytes of it already sent (0 starts it)."},
					"done":     map[string]any{"type": "boolean", "description": "For a file in pieces: false on every piece but the last (default true)."},
				}}},
				"restart", map[string]any{"type": "boolean", "description": "Restart the site once the files are in."}),
			Annotations: writes, Run: mcpWriteFiles},
		{Name: "delete_files", Title: "Delete files of a site",
			Description: "Delete files or folders (with everything in them) of a site. Never the site's folder or its site.json. Ask the user first for anything you did not write.",
			Schema:      schema([]string{"site", "paths"}, "node", nodeProp, "site", siteProp, "paths", map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Paths from the site's folder."}), Annotations: maybeBoth, Run: mcpDeleteFiles},
		{Name: "ship_link", Title: "Link to ship a folder",
			Description: "A link, good for an hour, that lays a whole folder over the site's in one request, and the shell command that sends it (tar | curl). For an app with the folder on disk and a shell that reaches the panel (Claude Code): far cheaper than write_files for many or big files. What the folder carries replaces the site's files of the same name; the rest stays.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp, "path", strProp("A folder of the site to lay it in; the site's own by default."), "restart", map[string]any{"type": "boolean", "description": "Restart the site after each shipment."}), Annotations: writes, Run: mcpShipLink},
		{Name: "restart_site", Title: "Restart a site",
			Description: "A new generation of the site takes over, with its files and manifest as they are now; the old one keeps answering until the new one does.",
			Schema:      schema([]string{"site"}, "node", nodeProp, "site", siteProp), Annotations: writes, Run: mcpRestartSite},
		{Name: "run_command", Title: "Run a command in a site",
			Description: "Run a shell command where the site runs (its folder, environment, container if it has one): an install, a build, a migration. Under a minute, since the app cuts a tool call at 60 seconds; build anything longer before writing or shipping the files.",
			Schema:      schema([]string{"site", "command"}, "node", nodeProp, "site", siteProp, "command", strProp("The command, run by sh."), "service", strProp("For a site with services, which one.")), Annotations: maybeBoth, Run: mcpRunCommand},
		{Name: "api_routes", Title: "What the panel can do",
			Description: "Every route of the panel's API with what it does (filter by a word: sites, backups, tasks, logs…), for api_call.",
			Schema:      schema(nil, "filter", strProp("Only routes whose path or description has this word.")), Annotations: readOnly, Run: mcpRoutes},
		{Name: "api_call", Title: "Call the panel's API",
			Description: "Any route of the panel's API (api_routes lists them) on any node, with this connection's rights: restart a site, read its logs, deploy, its backups, tasks, settings… Destructive routes (DELETE) do what they say: ask the user first.",
			Schema: schema([]string{"method", "path"}, "node", nodeProp, "method", strProp("GET, POST, PUT or DELETE."),
				"path", strProp("The route's path under /api/v1, with its query: /sites/example.com/logs?lines=100"),
				"body", map[string]any{"type": "object", "description": "The JSON body."}),
			Annotations: maybeBoth, Run: mcpAPICall},
	}
}

// chatPath is where a conversation is in the API.
func chatPath(site, id string) (string, error) {
	site = strings.ToLower(strings.TrimSpace(site))
	if d, i, ok := strings.Cut(site, "#"); ok && id == "" {
		site, id = d, i
	}
	if site == "" {
		return "", errors.New("site is required")
	}
	if d, i, ok := strings.Cut(id, "#"); ok {
		if d != site {
			return "", fmt.Errorf("conversation %s is kept in %s, not %s", id, d, site)
		}
		id = i
	}
	base := "/sites/" + url.PathEscape(site)
	if site == chat.Middleware {
		base = "/chat/middleware"
		if id == "" {
			return base, nil
		}
		return base + "/chats/" + url.PathEscape(id), nil
	}
	if id == "" {
		return base + "/chat", nil
	}
	return base + "/chats/" + url.PathEscape(id), nil
}

// nodeRow is one node as the network tool shows it.
type nodeRow struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Self        bool    `json:"self,omitempty"`
	Online      bool    `json:"online"`
	Error       string  `json:"error,omitempty"`
	Version     string  `json:"version,omitempty"`
	Sites       any     `json:"sites,omitempty"`
	CPU         float64 `json:"cpu_pct"`
	Cores       float64 `json:"cores,omitempty"`
	Load1       float64 `json:"load1"`
	MemPct      float64 `json:"mem_pct"`
	MemFreeGB   float64 `json:"mem_free_gb"`
	DiskPct     float64 `json:"disk_pct"`
	DiskFreeGB  float64 `json:"disk_free_gb"`
	CPU10       float64 `json:"cpu_pct_10min"`
	Strained    bool    `json:"under_strain_now,omitempty"`
	Agents      any     `json:"agents,omitempty"`
	sitesServed float64
	score       float64
}

func num(m map[string]any, keys ...string) float64 {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return 0
		}
		cur = mm[k]
	}
	f, _ := cur.(float64)
	return f
}

func gb(b float64) float64 { return float64(int64(b/1e8)) / 10 }

func rowOf(id, name string, self, ok bool, errText, version string, sm map[string]any) nodeRow {
	row := nodeRow{ID: id, Name: name, Self: self, Online: ok, Error: errText, Version: version}
	if sm == nil {
		return row
	}
	row.Sites = sm["sites"]
	now := map[string]any{}
	if v, okv := sm["vitals"].(map[string]any); okv {
		now, _ = v["now"].(map[string]any)
		if v["open_episode"] != nil {
			row.Strained = true
		}
		if mins, okm := v["minutes"].([]any); okm && len(mins) > 0 {
			from := max(0, len(mins)-10)
			var sum float64
			for _, x := range mins[from:] {
				if p, okp := x.([]any); okp && len(p) == 3 {
					f, _ := p[1].(float64)
					sum += f
				}
			}
			row.CPU10 = round1(sum / float64(len(mins)-from))
		}
	}
	row.CPU, row.Cores, row.Load1 = round1(num(now, "cpu")), num(now, "cores"), num(now, "load1")
	row.MemPct, row.DiskPct = round1(num(now, "mem_pct")), round1(num(now, "disk_pct"))
	row.MemFreeGB = gb(num(now, "mem_total") - num(now, "mem_used"))
	row.DiskFreeGB = gb(num(now, "disk_total") - num(now, "disk_used"))
	row.Agents = sm["chats"]
	row.sitesServed = num(sm, "sites", "serving")
	// Lower is better: the busier of processor and memory over the last
	// minutes, a disk close to full as a heavy weight (a build fills it),
	// a little for every site already there, and a machine struggling now.
	row.score = max(row.CPU10, row.CPU, row.MemPct) + row.sitesServed
	if row.DiskPct > 85 {
		row.score += 100
	}
	if row.Strained {
		row.score += 50
	}
	return row
}

// nodeRows is every node, this one first.
func (c *mcpCall) nodeRows() ([]nodeRow, error) {
	m, err := c.s.meshOf()
	if err == nil && m.InNetwork() {
		var over []struct {
			ID      string         `json:"id"`
			Name    string         `json:"name"`
			Version string         `json:"version"`
			Self    bool           `json:"self"`
			OK      bool           `json:"ok"`
			Error   string         `json:"error"`
			Summary map[string]any `json:"summary"`
		}
		if err := c.get("", "/nodes/overview", &over); err != nil {
			return nil, err
		}
		rows := []nodeRow{}
		for _, o := range over {
			rows = append(rows, rowOf(o.ID, o.Name, o.Self, o.OK, o.Error, o.Version, o.Summary))
		}
		return rows, nil
	}
	var sm map[string]any
	if err := c.get("", "/node/summary", &sm); err != nil {
		return nil, err
	}
	id, _ := sm["id"].(string)
	name, _ := sm["name"].(string)
	v, _ := sm["version"].(string)
	return []nodeRow{rowOf(id, name, true, true, "", v, sm)}, nil
}

func recommend(rows []nodeRow) (nodeRow, bool) {
	var best nodeRow
	found := false
	for _, r := range rows {
		if r.Online && (!found || r.score < best.score) {
			best, found = r, true
		}
	}
	return best, found
}

func mcpNetwork(c *mcpCall) (string, error) {
	rows, err := c.nodeRows()
	if err != nil {
		return "", err
	}
	out := map[string]any{"nodes": rows}
	if best, ok := recommend(rows); ok {
		out["recommended_for_a_new_site"] = map[string]any{"node": best.Name, "id": best.ID, "why": fmt.Sprintf("online, CPU %.0f%% (%.0f%% over 10 min), memory %.0f%%, disk %.0f%% used, %.0f sites serving: the most headroom", best.CPU, best.CPU10, best.MemPct, best.DiskPct, best.sitesServed)}
	}
	return pretty(out), nil
}

func mcpNodeResources(c *mcpCall) (string, error) {
	node := c.str("node")
	var vit, capacity any
	if err := c.get(node, "/system/vitals?history=0", &vit); err != nil {
		return "", err
	}
	_ = c.get(node, "/agents/capacity", &capacity)
	return pretty(map[string]any{"machine": vit, "agents": capacity}), nil
}

func mcpListSites(c *mcpCall) (string, error) {
	var list []map[string]any
	if err := c.get(c.str("node"), "/sites", &list); err != nil {
		return "", err
	}
	if !c.flag("details") {
		for _, s := range list {
			delete(s, "manifest")
		}
	}
	return pretty(list), nil
}

func mcpGetSite(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	var v any
	if err := c.get(c.str("node"), "/sites/"+url.PathEscape(site), &v); err != nil {
		return "", err
	}
	return pretty(v), nil
}

func mcpCreateSite(c *mcpCall) (string, error) {
	domain, err := c.need("domain")
	if err != nil {
		return "", err
	}
	node := c.str("node")
	chosen := ""
	if strings.EqualFold(node, "auto") {
		rows, err := c.nodeRows()
		if err != nil {
			return "", err
		}
		best, ok := recommend(rows)
		if !ok {
			return "", errors.New("no node of the network answers now")
		}
		node, chosen = best.ID, best.Name
		if best.Self {
			node = ""
		}
	}
	body := map[string]any{"domain": domain}
	for _, k := range []string{"template", "repository", "branch"} {
		if v := c.str(k); v != "" {
			body[k] = v
		}
	}
	if mf, ok := c.args["manifest"].(map[string]any); ok {
		body["manifest"] = mf
	}
	var site any
	if _, err := c.s.callJSON(c.r, node, "POST", "/sites", body, &site); err != nil {
		return "", err
	}
	out := map[string]any{"site": site}
	if chosen != "" {
		out["node"] = chosen
	}
	return pretty(out), nil
}

// convRow is a conversation as list_conversations shows it.
type convRow struct {
	Node    string    `json:"node,omitempty"`
	NodeID  string    `json:"node_id,omitempty"`
	Site    string    `json:"site"`
	ID      string    `json:"id,omitempty"`
	Title   string    `json:"title,omitempty"`
	Turns   int       `json:"messages"`
	Running bool      `json:"agent_at_work,omitempty"`
	Asking  bool      `json:"waiting_for_your_answer,omitempty"`
	Pinned  bool      `json:"favourite,omitempty"`
	Updated time.Time `json:"updated"`
}

func mcpListConversations(c *mcpCall) (string, error) {
	type target struct{ id, name string }
	var targets []target
	if n := c.str("node"); n != "" {
		id, err := c.s.nodeID(n)
		if err != nil {
			return "", err
		}
		targets = []target{{id, n}}
	} else if m, err := c.s.meshOf(); err == nil && m.InNetwork() {
		targets = append(targets, target{"", m.Self().Name})
		for _, x := range m.Members() {
			targets = append(targets, target{x.ID, x.Name})
		}
	} else {
		targets = []target{{"", ""}}
	}
	site := strings.ToLower(c.str("site"))
	var mu sync.Mutex
	var wg sync.WaitGroup
	rows := []convRow{}
	var failed []string
	for _, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var list []chat.RecentChat
			ctx, cancel := context.WithTimeout(c.r.Context(), 15*time.Second)
			defer cancel()
			_, err := c.s.callJSON(c.r.WithContext(ctx), t.id, "GET", "/agents/recent?limit=all", nil, &list)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", t.name, err))
				return
			}
			for _, x := range list {
				if site != "" && x.Domain != site {
					continue
				}
				rows = append(rows, convRow{Node: t.name, NodeID: t.id, Site: x.Domain, ID: x.ID, Title: x.Title, Turns: x.Turns, Running: x.Running, Asking: x.Asking, Pinned: x.Pinned, Updated: x.Updated})
			}
		}()
	}
	wg.Wait()
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Updated.After(rows[j].Updated) })
	out := map[string]any{"conversations": rows}
	if len(failed) > 0 {
		sort.Strings(failed)
		out["unreachable"] = failed
	}
	return pretty(out), nil
}

// conv is what the tools read of a conversation.
type conv struct {
	Domain   string        `json:"domain"`
	ID       string        `json:"id"`
	Title    string        `json:"title"`
	Provider string        `json:"provider"`
	Model    string        `json:"model"`
	Running  bool          `json:"running"`
	Turns    []chat.Turn   `json:"turns"`
	Live     []chat.Live   `json:"live"`
	Queued   []chat.Queued `json:"queued"`
}

const mcpTurnText = 12000

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func turnLines(b *strings.Builder, turns []chat.Turn) {
	for _, t := range turns {
		who := "user"
		switch t.Role {
		case "assistant":
			who = "agent"
		case "error":
			who = "error"
		}
		fmt.Fprintf(b, "\n[%s · %s]\n%s\n", who, t.At.UTC().Format(time.RFC3339), clip(strings.TrimSpace(t.Text), mcpTurnText))
		for _, q := range t.Questions {
			fmt.Fprintf(b, "The agent asks: %s", q.Question)
			if len(q.Options) > 0 {
				fmt.Fprintf(b, " (options: %s)", strings.Join(q.Options, " | "))
			}
			b.WriteString("\n")
		}
	}
}

func mcpReadConversation(c *mcpCall) (string, error) {
	p, err := chatPath(c.str("site"), c.str("id"))
	if err != nil {
		return "", err
	}
	var cv conv
	if err := c.get(c.str("node"), p, &cv); err != nil {
		return "", err
	}
	n := int(c.num("turns", 10))
	n = min(max(n, 1), 100)
	var b strings.Builder
	fmt.Fprintf(&b, "Conversation %s of %s", orMain(cv.ID), cv.Domain)
	if cv.Title != "" {
		fmt.Fprintf(&b, ", %q", cv.Title)
	}
	fmt.Fprintf(&b, " · agent %s %s · %d messages", cv.Provider, cv.Model, len(cv.Turns))
	if cv.Running {
		b.WriteString(" · the agent is at work now")
	}
	if len(cv.Queued) > 0 {
		fmt.Fprintf(&b, " · %d message(s) waiting in line", len(cv.Queued))
	}
	b.WriteString("\n")
	from := max(0, len(cv.Turns)-n)
	turnLines(&b, cv.Turns[from:])
	if cv.Running {
		if live := liveText(cv.Live); live != "" {
			fmt.Fprintf(&b, "\n[agent, so far]\n%s\n", clip(live, mcpTurnText))
		}
	}
	return b.String(), nil
}

func orMain(id string) string {
	if id == "" {
		return "(the site's first)"
	}
	return id
}

// liveText is what the running turn has said so far.
func liveText(live []chat.Live) string {
	var parts []string
	for _, l := range live {
		if l.Type == "agent.text" && l.Data["thread"] == nil {
			if t, _ := l.Data["text"].(string); strings.TrimSpace(t) != "" {
				parts = append(parts, strings.TrimSpace(t))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// describe says one progress event in a line, or "" for one not worth it.
func describe(l chat.Live) string {
	switch l.Type {
	case "agent.text":
		t, _ := l.Data["text"].(string)
		if strings.TrimSpace(t) == "" {
			return ""
		}
		if l.Data["thread"] != nil {
			return "subagent: " + clip(strings.TrimSpace(t), 400)
		}
		return clip(strings.TrimSpace(t), 2000)
	case "agent.tool":
		tool, _ := l.Data["tool"].(string)
		line := "→ " + tool
		if in, ok := l.Data["input"].(map[string]any); ok {
			for _, k := range []string{"command", "file_path", "path", "pattern", "url", "description", "query"} {
				if v, ok := in[k].(string); ok && v != "" {
					line += ": " + clip(v, 200)
					break
				}
			}
		}
		return line
	case "agent.question":
		q, _ := l.Data["question"].(string)
		return "the agent asks: " + q
	case "agent.compact":
		return "compacting its context"
	}
	return ""
}

func (c *mcpCall) wait() time.Duration {
	d := time.Duration(c.num("wait_seconds", mcpWait.Seconds()) * float64(time.Second))
	d = min(max(d, 0), mcpMaxWait)
	if !c.at.IsZero() {
		d -= time.Since(c.at)
	}
	return max(d, 0)
}

// follow reads the conversation at p until its agent is no longer at
// work and nothing waits in line, telling the client what it does, and
// returns the answer: every message after the first `from` turns (or,
// with from < 0, after the last of the operator's).
func (c *mcpCall) follow(node, p string, from int, wait time.Duration, ref string) (string, error) {
	deadline := time.Now().Add(wait)
	seen := map[string]int{}
	idle := 0
	for {
		var cv conv
		if err := c.get(node, p, &cv); err != nil {
			return "", err
		}
		for _, l := range cv.Live {
			turn, _ := l.Data["turn_id"].(string)
			if l.Seq <= seen[turn] {
				continue
			}
			seen[turn] = l.Seq
			if line := describe(l); line != "" {
				c.out.progress(line)
			}
		}
		start := from
		if start < 0 {
			start = 0
			for i, t := range cv.Turns {
				if t.Role == "user" {
					start = i + 1
				}
			}
			// Not at work and its last message answered: what it said.
			if start == len(cv.Turns) && start > 0 && !cv.Running {
				start--
				for start > 0 && cv.Turns[start].Role == "user" {
					start--
				}
			}
		}
		start = min(start, len(cv.Turns))
		answered := len(cv.Turns) > start && cv.Turns[len(cv.Turns)-1].Role != "user"
		if !cv.Running && len(cv.Queued) == 0 {
			if answered || from < 0 {
				var b strings.Builder
				fmt.Fprintf(&b, "%s\n", ref)
				var mine []chat.Turn
				for _, t := range cv.Turns[start:] {
					if t.Role != "user" {
						mine = append(mine, t)
					}
				}
				if len(mine) == 0 {
					b.WriteString("\nNo answer yet in this conversation.")
				}
				turnLines(&b, mine)
				return b.String(), nil
			}
			// A message that never started a turn (refused, or the
			// house full) is said by the API; a few readings without
			// one at work and no answer end it.
			if idle++; idle > 6 {
				return ref + "\n\nThe agent is not at work and has not answered: read_conversation shows the conversation.", nil
			}
		} else {
			idle = 0
		}
		if time.Now().After(deadline) {
			var b strings.Builder
			fmt.Fprintf(&b, "%s\n\nThe agent is still at work. Call wait_for_answer with the same node, site and id to keep following it.", ref)
			if live := liveText(cv.Live); live != "" {
				fmt.Fprintf(&b, "\n\n[agent, so far]\n%s", clip(live, mcpTurnText))
			}
			return b.String(), nil
		}
		select {
		case <-c.r.Context().Done():
			return "", c.r.Context().Err()
		case <-time.After(mcpPoll):
		}
	}
}

func ref(node, site, id string) string {
	s := "site: " + site
	if id != "" {
		s += " · id: " + id
	} else {
		s += " · the site's first conversation"
	}
	if node != "" {
		s = "node: " + node + " · " + s
	}
	return s
}

// send posts text to the conversation at p and follows the turn.
func (c *mcpCall) send(node, p, text, refLine string) (string, error) {
	var before conv
	if err := c.get(node, p, &before); err != nil {
		return "", err
	}
	body := map[string]any{"text": text}
	for _, k := range []string{"provider", "model"} {
		if v := c.str(k); v != "" {
			body[k] = v
		}
	}
	if _, err := c.s.callJSON(c.r, node, "POST", p, body, nil); err != nil {
		return "", err
	}
	c.out.progress("sent; the agent is working")
	return c.follow(node, p, len(before.Turns), c.wait(), refLine)
}

func mcpStart(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	text, err := c.need("text")
	if err != nil {
		return "", err
	}
	node := c.str("node")
	site = strings.ToLower(site)
	base := "/sites/" + url.PathEscape(site)
	if site == chat.Middleware {
		base = "/chat/middleware"
	}
	body := map[string]any{}
	if t := c.str("title"); t != "" {
		body["title"] = t
	}
	if s := c.strs("sites"); len(s) > 0 {
		body["sites"] = s
	}
	var made struct {
		ID string `json:"id"`
	}
	if _, err := c.s.callJSON(c.r, node, "POST", base+"/chats", body, &made); err != nil {
		return "", err
	}
	p, err := chatPath(site, made.ID)
	if err != nil {
		return "", err
	}
	return c.send(node, p, text, ref(node, site, made.ID))
}

func mcpSend(c *mcpCall) (string, error) {
	text, err := c.need("text")
	if err != nil {
		return "", err
	}
	p, err := chatPath(c.str("site"), c.str("id"))
	if err != nil {
		return "", err
	}
	return c.send(c.str("node"), p, text, ref(c.str("node"), c.str("site"), c.str("id")))
}

func mcpWaitAnswer(c *mcpCall) (string, error) {
	p, err := chatPath(c.str("site"), c.str("id"))
	if err != nil {
		return "", err
	}
	return c.follow(c.str("node"), p, -1, c.wait(), ref(c.str("node"), c.str("site"), c.str("id")))
}

func mcpStop(c *mcpCall) (string, error) {
	p, err := chatPath(c.str("site"), c.str("id"))
	if err != nil {
		return "", err
	}
	if _, err := c.s.callJSON(c.r, c.str("node"), "POST", p+"/stop", nil, nil); err != nil {
		return "", err
	}
	return "Stopped.", nil
}

func mcpRoutes(c *mcpCall) (string, error) {
	f := strings.ToLower(c.str("filter"))
	var b strings.Builder
	for _, rt := range c.s.Routes() {
		line := rt.Method + " " + strings.TrimPrefix(rt.Path, Prefix) + " — " + rt.Summary
		if f != "" && !strings.Contains(strings.ToLower(line), f) {
			continue
		}
		b.WriteString(line + "\n")
	}
	if b.Len() == 0 {
		return "No route matches.", nil
	}
	return b.String(), nil
}

func mcpAPICall(c *mcpCall) (string, error) {
	method, err := c.need("method")
	if err != nil {
		return "", err
	}
	path, err := c.need("path")
	if err != nil {
		return "", err
	}
	if p := strings.TrimPrefix(path, Prefix); p == "/mcp" || strings.HasPrefix(p, "/mcp?") {
		return "", errors.New("that is this server")
	}
	var body any
	if b, ok := c.args["body"]; ok && b != nil {
		body = b
	}
	code, raw, err := c.s.dispatch(c.r, c.str("node"), method, path, body)
	if err != nil {
		return "", err
	}
	text := clip(string(raw), 200000)
	if code >= 400 {
		return "", &apiError{Status: code, Message: strings.TrimSpace(text)}
	}
	return fmt.Sprintf("%d\n%s", code, text), nil
}
