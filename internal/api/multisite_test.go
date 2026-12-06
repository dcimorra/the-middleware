package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/chat"
)

// A conversation the operator opens for several sites of the node: the
// sites page lists it, each site's list shows it, and a turn of it reaches
// every one of its sites at the socket as a turn of each site's own does,
// and no other. A turn of the first site's own conversation reaches none
// of them, and neither does one that names a conversation of a site with
// no other sites.
func TestAConversationOfSeveralSitesReachesEachOfThemAndNoOther(t *testing.T) {
	f := newFixture(t).withToken()
	for _, d := range []string{"paraloo.test", "api.paraloo.test", "tech.paraloo.test", "other.test"} {
		f.makeSite(d)
	}
	reg := agent.NewRegistry()
	reg.Register(fakeProvider{key: "claude"})
	m := chat.New(chat.Options{Root: f.root, Bus: f.bus, Registry: reg})
	f.srv.RegisterAgents(AgentsOptions{Registry: reg, Chat: m})

	res, out := f.call("POST", "/api/v1/sites/paraloo.test/chats", map[string]any{"title": "Paraloo", "sites": []string{"api.paraloo.test", "tech.paraloo.test"}})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", res.StatusCode, text(out))
	}
	name := out["name"].(string)
	for _, bad := range []map[string]any{
		{"sites": []string{"elsewhere.test"}},
		{"sites": []string{"../paraloo.test"}},
	} {
		if res, out := f.call("POST", "/api/v1/sites/paraloo.test/chats", bad); res.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: %d %s, want 400", bad, res.StatusCode, text(out))
		}
	}
	if res, out := f.call("POST", "/api/v1/chat/middleware/chats", map[string]any{"sites": []string{"other.test"}}); res.StatusCode != http.StatusBadRequest {
		t.Errorf("the house's conversation took sites: %d %s", res.StatusCode, text(out))
	}
	if res, out := f.call("GET", "/api/v1/sites/paraloo.test/chats/"+out["id"].(string), nil); res.StatusCode != 200 || !strings.Contains(text(out), `"tech.paraloo.test"`) {
		t.Fatalf("history: %d %s", res.StatusCode, text(out))
	}

	turn := func(conv, method, path string) int {
		t.Helper()
		req, _ := http.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.srv.Panel().ServeHTTP(rec, req.WithContext(auth.WithSocketTurn(req.Context(), conv)))
		return rec.Code
	}
	for _, c := range []struct {
		conv, method, path string
		want               int
	}{
		{name, "GET", "/api/v1/sites/paraloo.test", 200},
		{name, "GET", "/api/v1/sites/api.paraloo.test", 200},
		{name, "GET", "/api/v1/sites/tech.paraloo.test/logs", 200},
		{name, "POST", "/api/v1/sites/api.paraloo.test/restart", -1},
		{name, "GET", "/api/v1/sites/other.test", 403},
		{name, "DELETE", "/api/v1/sites/api.paraloo.test", 403},
		{"paraloo.test", "GET", "/api/v1/sites/api.paraloo.test", 403},
		{"api.paraloo.test", "GET", "/api/v1/sites/paraloo.test", 403},
		{"paraloo.test#00ff", "GET", "/api/v1/sites/api.paraloo.test", 403},
	} {
		// -1 is anything but a refusal: what the route answers past the
		// gate is not this test's business.
		if code := turn(c.conv, c.method, c.path); code != c.want && !(c.want == -1 && code != 403 && code != 401) {
			t.Errorf("%s: %s %s: %d, want %d", c.conv, c.method, c.path, code, c.want)
		}
	}
}

// A delegate opens a conversation of several sites only with sites they
// may talk to the agents of, each one; and one a site is taken from them
// since is no longer theirs to write in.
func TestADelegatesConversationOfSeveralSitesIsHeldToTheirSites(t *testing.T) {
	f := newFixture(t).withToken()
	for _, d := range []string{"a.example", "b.example", "c.example"} {
		f.makeSite(d)
	}
	reg := agent.NewRegistry()
	reg.Register(fakeProvider{key: "claude"})
	m := chat.New(chat.Options{Root: f.root, Bus: f.bus, Registry: reg})
	f.srv.RegisterAgents(AgentsOptions{Registry: reg, Chat: m})
	grants := []auth.Grant{{Site: "a.example", Perms: []string{"agents"}}, {Site: "b.example", Perms: []string{"agents"}}, {Site: "c.example", Perms: []string{"operate"}}}
	if res, out := f.call("POST", "/api/v1/users", map[string]any{"name": "bob", "password": "a-good-password", "grants": grants}); res.StatusCode != http.StatusCreated {
		t.Fatalf("create user: %d %s", res.StatusCode, text(out))
	}
	bob := f.login("bob")
	if res, out := bob.call("POST", "/api/v1/sites/a.example/chats", map[string]any{"sites": []string{"c.example"}}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("a site without agents: %d %s", res.StatusCode, text(out))
	}
	res, out := bob.call("POST", "/api/v1/sites/a.example/chats", map[string]any{"sites": []string{"b.example"}})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", res.StatusCode, text(out))
	}
	id := out["id"].(string)
	// The provider here is never available: past the gate is a 4xx of
	// its own, not 403.
	if res, out := bob.call("POST", "/api/v1/sites/a.example/chats/"+id, map[string]string{"text": "hi"}); res.StatusCode == http.StatusForbidden {
		t.Fatalf("send: %d %s", res.StatusCode, text(out))
	}
	var users []auth.PublicUser
	getJSON(t, f, "/api/v1/users", &users)
	f.call("PUT", "/api/v1/users/"+users[0].ID, map[string]any{"grants": []auth.Grant{{Site: "a.example", Perms: []string{"agents"}}}})
	if res, out := bob.call("POST", "/api/v1/sites/a.example/chats/"+id, map[string]string{"text": "hi"}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("send after b.example was taken: %d %s", res.StatusCode, text(out))
	}
}
