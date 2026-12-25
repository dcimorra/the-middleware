package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/settings"
)

// echoProvider answers every turn with what it was asked, and keeps the
// requests it was given.
type echoProvider struct {
	mu   *sync.Mutex
	reqs *[]agent.Request
}

func (p echoProvider) Key() string               { return "claude" }
func (p echoProvider) Available() (bool, string) { return true, "fake" }
func (p echoProvider) Models() []string          { return []string{"m1"} }
func (p echoProvider) Start(ctx context.Context, req agent.Request) (agent.Run, error) {
	p.mu.Lock()
	*p.reqs = append(*p.reqs, req)
	p.mu.Unlock()
	r := &holdingRun{ch: make(chan agent.Event, 2), stop: make(chan struct{})}
	r.ch <- agent.Event{Kind: agent.KindResult, Text: "done on this node: " + req.Prompt}
	close(r.ch)
	return r, nil
}

func echoChat(t *testing.T, f *fixture, sites ...string) (*chat.Manager, func() []agent.Request) {
	t.Helper()
	var mu sync.Mutex
	var reqs []agent.Request
	reg := agent.NewRegistry()
	reg.Register(echoProvider{mu: &mu, reqs: &reqs})
	for _, d := range sites {
		os.MkdirAll(filepath.Join(f.root, "sites", d), 0o755)
	}
	m := chat.New(chat.Options{Root: f.root, Bus: f.bus, Registry: reg, Limits: settings.Agents{MaxConcurrent: 4, DefaultProvider: "claude"}})
	f.srv.RegisterAgents(AgentsOptions{Registry: reg, Chat: m})
	return m, func() []agent.Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]agent.Request(nil), reqs...)
	}
}

// A conversation of alpha that also works on two sites of beta: beta gets
// a companion of those sites made through the mesh, alpha's agent is told
// how to reach them, and a request handed over runs as a turn on beta,
// whose answer comes back to alpha. Only that conversation's own turn may
// hand work over; the sites change there when the operator edits them.
func TestAConversationWorksOnSitesOfAnotherNodeThroughItsCompanion(t *testing.T) {
	port := meshPort(t)
	a, am := nodeFixture(t, "alpha", port)
	b, bm := nodeFixture(t, "beta", port)
	_, inv := a.call("POST", "/api/v1/nodes/invite", map[string]string{"endpoint": "198.51.100.1:51821"})
	if res, out := b.call("POST", "/api/v1/nodes/join", map[string]string{"code": inv["code"].(string)}); res.StatusCode != 200 {
		t.Fatalf("join: %d %s", res.StatusCode, text(out))
	}
	am.Gossip(context.Background())
	bm.Gossip(context.Background())
	am2, aReqs := echoChat(t, a, "a.test")
	bchat, bReqs := echoChat(t, b, "b.test", "c.test", "d.test")
	beta := bm.Self().ID

	res, made := a.call("POST", "/api/v1/sites/a.test/chats", map[string]any{"title": "Group", "remote": []map[string]any{{"node": beta, "sites": []string{"b.test", "c.test"}}}})
	if res.StatusCode != 201 {
		t.Fatalf("create: %d %s", res.StatusCode, text(made))
	}
	name := made["name"].(string)
	id := made["id"].(string)
	groups := am2.Remote(name)
	if len(groups) != 1 || groups[0].NodeName != "beta" || groups[0].Peer == "" || !strings.HasPrefix(groups[0].Peer, "b.test#") {
		t.Fatalf("remote: %+v", groups)
	}
	peer := groups[0].Peer
	pc, err := bchat.Conversation(peer)
	if err != nil || pc.Partner == nil || pc.Partner.Name != name || pc.Partner.NodeName != "alpha" || len(pc.Sites) != 1 || pc.Sites[0] != "c.test" {
		t.Fatalf("companion on beta: %+v %v", pc, err)
	}

	// Alpha's turn is told about beta's sites and how to reach them.
	if res, out := a.call("POST", "/api/v1/sites/a.test/chats/"+id, map[string]string{"text": "hello"}); res.StatusCode != 200 {
		t.Fatalf("send: %d %s", res.StatusCode, text(out))
	}
	waitIdle(t, am2, name)
	if rs := aReqs(); len(rs) != 1 || !strings.Contains(rs[0].System, "node beta: b.test, c.test") || !strings.Contains(rs[0].System, "middleware chat ask") {
		t.Fatalf("alpha's preamble: %+v", rs)
	}

	// The operator (or the conversation's turn) hands work to beta.
	res, ans := a.call("POST", "/api/v1/sites/a.test/chats/"+id+"/remote/c.test?wait=10", map[string]string{"text": "change the footer"})
	if res.StatusCode != 200 || ans["running"] == true || !strings.Contains(text(ans), "done on this node: change the footer") || ans["node"] != "beta" {
		t.Fatalf("ask: %d %s", res.StatusCode, text(ans))
	}
	rs := bReqs()
	if len(rs) != 1 || !strings.Contains(rs[0].System, "companion, on this node, of a conversation on node alpha") || !strings.Contains(rs[0].System, "c.test: its folder") {
		t.Fatalf("beta's turn: %+v", rs)
	}
	res, ans = a.call("GET", "/api/v1/sites/a.test/chats/"+id+"/remote/b.test", nil)
	if res.StatusCode != 200 || !strings.Contains(text(ans), "change the footer") {
		t.Fatalf("wait: %d %s", res.StatusCode, text(ans))
	}
	if res, _ := a.call("POST", "/api/v1/sites/a.test/chats/"+id+"/remote/d.test", map[string]string{"text": "x"}); res.StatusCode != 404 {
		t.Fatalf("a site of beta not in the conversation: %d", res.StatusCode)
	}

	// Another conversation's turn of the same site cannot use these.
	turn := auth.Caller{Via: auth.ViaSocket, Turn: "a.test", Conversation: "a.test", Scopes: auth.TurnScopes("a.test")}
	if err := remoteCallerOf(turn, name); err == nil {
		t.Fatal("another conversation's turn hands work over")
	}
	if err := remoteCallerOf(auth.Caller{Via: auth.ViaSocket, Turn: "a.test", Conversation: name, Scopes: auth.TurnScopes("a.test")}, name); err != nil {
		t.Fatalf("its own turn: %v", err)
	}

	// The operator adds d.test: beta's companion takes it, and stays the
	// same conversation.
	res, out := a.call("PUT", "/api/v1/sites/a.test/chats/"+id+"/sites", map[string]any{"sites": []string{}, "remote": []map[string]any{{"node": beta, "sites": []string{"b.test", "c.test", "d.test"}}}})
	if res.StatusCode != 200 {
		t.Fatalf("edit: %d %s", res.StatusCode, text(out))
	}
	if g := am2.Remote(name); len(g) != 1 || g[0].Peer != peer || len(g[0].Sites) != 3 {
		t.Fatalf("after the edit: %+v", g)
	}
	if pc, _ := bchat.Conversation(peer); len(pc.Sites) != 2 {
		t.Fatalf("the companion's sites: %+v", pc.Sites)
	}

	// Another thread of the same conversation: the same sites, with a
	// companion of its own on beta, which follows that thread's turns.
	res, th := a.call("POST", "/api/v1/sites/a.test/chats/"+id+"/threads", map[string]any{})
	if res.StatusCode != 201 {
		t.Fatalf("new thread: %d %s", res.StatusCode, text(th))
	}
	second := th["name"].(string)
	g2 := am2.Remote(second)
	if len(g2) != 1 || g2[0].Peer == "" || g2[0].Peer == peer || len(g2[0].Sites) != 3 {
		t.Fatalf("the new thread's sites of beta: %+v", g2)
	}
	if pc, err := bchat.Conversation(g2[0].Peer); err != nil || pc.Partner == nil || pc.Partner.Name != second {
		t.Fatalf("the new thread's companion: %+v %v", pc, err)
	}
	// Its sites changed from the new thread change in the first too, and
	// each thread's companion keeps following its own.
	res, out = a.call("PUT", "/api/v1/sites/a.test/chats/"+th["id"].(string)+"/sites", map[string]any{"sites": []string{}, "remote": []map[string]any{{"node": beta, "sites": []string{"b.test", "c.test"}}}})
	if res.StatusCode != 200 {
		t.Fatalf("edit from the thread: %d %s", res.StatusCode, text(out))
	}
	if g := am2.Remote(name); len(g) != 1 || g[0].Peer != peer || len(g[0].Sites) != 2 {
		t.Fatalf("the first thread after the edit: %+v", g)
	}
	if g := am2.Remote(second); len(g) != 1 || g[0].Peer != g2[0].Peer || len(g[0].Sites) != 2 {
		t.Fatalf("the second thread after the edit: %+v", g)
	}
	// Closing it leaves the first.
	if res, out := a.call("DELETE", "/api/v1/sites/a.test/chats/"+th["id"].(string)+"/thread", nil); res.StatusCode != 200 {
		t.Fatalf("close thread: %d %s", res.StatusCode, text(out))
	}
	if res, _ := a.call("DELETE", "/api/v1/sites/a.test/chats/"+id+"/thread", nil); res.StatusCode != 400 {
		t.Fatalf("the only thread closed: %d", res.StatusCode)
	}

	// A site beta does not have is refused there, and nothing is made.
	res, out = a.call("POST", "/api/v1/sites/a.test/chats", map[string]any{"remote": []map[string]any{{"node": beta, "sites": []string{"nope.test"}}}})
	if res.StatusCode != 400 {
		t.Fatalf("unknown site on beta: %d %s", res.StatusCode, text(out))
	}
	// Only another node makes a companion.
	if res, _ := a.call("POST", "/api/v1/sites/a.test/chats", map[string]any{"partner": map[string]string{"node": "x", "name": "y.test#ab"}}); res.StatusCode != 403 {
		t.Fatalf("a companion asked by the operator: %d", res.StatusCode)
	}
}

func waitIdle(t *testing.T, m *chat.Manager, name string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !m.Running(name) {
			return
		}
	}
	t.Fatalf("%s is still at work", name)
}
