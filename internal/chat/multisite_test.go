package chat

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/agent"
)

// A conversation opened for several sites takes only sites of this node,
// each once, never its own site among the others, and only from the
// panel: a site's code opening one through its door names no other site.
func TestAConversationOfSeveralSitesTakesOnlySitesOfThisNode(t *testing.T) {
	m, root, _ := newManager(t, &fakeProvider{key: "fake"})
	os.MkdirAll(filepath.Join(root, "sites", "c.test"), 0o755)
	name, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: []string{"c.test", "b.test", "a.test", "B.test ", ""}})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Reach(name); !slices.Equal(got, []string{"b.test", "c.test"}) {
		t.Fatalf("reach %v", got)
	}
	if got := m.Sites(name); !slices.Equal(got, []string{"a.test", "b.test", "c.test"}) {
		t.Fatalf("sites %v", got)
	}
	for _, bad := range [][]string{{"elsewhere.test"}, {"../a.test"}, {Middleware}, {"crew~x"}} {
		if _, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: bad}); !errors.Is(err, ErrSites) {
			t.Errorf("%v: %v, want ErrSites", bad, err)
		}
	}
	if _, err := m.Create("a.test", CreateOptions{Origin: OriginSite, Sites: []string{"b.test"}}); !errors.Is(err, ErrSites) {
		t.Errorf("a site door conversation took other sites: %v", err)
	}
	// The site's first conversation, and one of one site, reach nothing
	// beyond it.
	if got := m.Reach("a.test"); got != nil {
		t.Errorf("the first conversation reaches %v", got)
	}
	plain, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel})
	if got := m.Reach(plain); got != nil {
		t.Errorf("a conversation of one site reaches %v", got)
	}
	// A site deleted since is left out, and the rest still works.
	os.RemoveAll(filepath.Join(root, "sites", "c.test"))
	if got := m.Reach(name); !slices.Equal(got, []string{"b.test"}) {
		t.Fatalf("reach after a delete %v", got)
	}
}

// A turn of a conversation of several sites has every one of their
// folders open to write, their logs to read, the preamble saying so by
// name, and the git settings of the conversation (which push to the
// repositories of each site) instead of its first site's.
func TestATurnOfSeveralSitesOpensEveryOneOfThem(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindResult, Text: "ok"}}}
	m, root, bus := newManager(t, p)
	for _, d := range []string{"c.test", "d.test"} {
		os.MkdirAll(filepath.Join(root, "sites", d), 0o755)
	}
	os.MkdirAll(filepath.Join(root, "data", "logs", "b.test"), 0o755)
	var envFor []string
	m.SetTurnEnv(func(key string) map[string]string {
		envFor = append(envFor, key)
		return map[string]string{"GIT_FOR": key}
	})
	name, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: []string{"b.test", "c.test"}})
	if err != nil {
		t.Fatal(err)
	}
	ch, unsub := bus.Subscribe()
	defer unsub()
	if _, err := m.Send(name, "change the footer of all of them", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	req := p.last()
	b, c, d := filepath.Join(root, "sites", "b.test"), filepath.Join(root, "sites", "c.test"), filepath.Join(root, "sites", "d.test")
	if !slices.Contains(req.Jail.Shared, b) || !slices.Contains(req.Jail.Shared, c) {
		t.Fatalf("shared %v", req.Jail.Shared)
	}
	if slices.Contains(req.Jail.Shared, d) {
		t.Fatal("a site the conversation was not opened for is shared")
	}
	if !slices.Contains(req.Jail.Lent, filepath.Join(root, "data", "logs", "b.test")) {
		t.Fatalf("the other site's logs are not lent: %v", req.Jail.Lent)
	}
	denied := false
	for _, x := range req.Jail.Deny {
		if x == b || x == c {
			t.Fatalf("%s is still denied", x)
		}
		denied = denied || x == d
	}
	if !denied {
		t.Fatal("the other sites of the node are no longer denied")
	}
	for _, want := range []string{"several sites", "b.test: its folder " + b, "c.test: its folder " + c} {
		if !strings.Contains(req.System, want) {
			t.Errorf("the preamble does not say %q", want)
		}
	}
	if req.Env["GIT_FOR"] != name || req.Env[MarkVar] != name {
		t.Fatalf("env: git for %q, mark %q", req.Env["GIT_FOR"], req.Env[MarkVar])
	}

	// The site's own conversation is as it was: its git settings, and
	// no other site open.
	if _, err := m.Send("a.test", "hello", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	if req := p.last(); req.Env["GIT_FOR"] != "a.test" || slices.Contains(req.Jail.Shared, b) || strings.Contains(req.System, "several sites") {
		t.Fatalf("the site's own conversation reaches the others: git for %q, shared %v", req.Env["GIT_FOR"], req.Jail.Shared)
	}
}

// The sites page lists the conversations of several sites, and the list
// of each site they reach shows them, with the site they are kept in.
func TestConversationsOfSeveralSitesAreListedWhereverTheyWork(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindResult, Text: "ok"}}}
	m, _, bus := newManager(t, p)
	name, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Title: "Paraloo", Sites: []string{"b.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Multi(); len(got) != 0 {
		t.Fatalf("one with no message yet is listed: %+v", got)
	}
	ch, unsub := bus.Subscribe()
	defer unsub()
	if _, err := m.Send(name, "hi", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	got := m.Multi()
	if len(got) != 1 || got[0].Name != name || got[0].Domain != "a.test" || !slices.Equal(got[0].Sites, []string{"b.test"}) || got[0].Title != "Paraloo" {
		t.Fatalf("multi %+v", got)
	}
	in := m.Including("b.test")
	if len(in) != 1 || in[0].Domain != "a.test" || in[0].ID != got[0].ID {
		t.Fatalf("b.test's list %+v", in)
	}
	if in := m.Including("a.test"); len(in) != 0 {
		t.Fatalf("the site it is kept in lists it twice: %+v", in)
	}
	if l := m.List("a.test"); len(l) != 1 || !slices.Equal(l[0].Sites, []string{"b.test"}) {
		t.Fatalf("a.test's list %+v", l)
	}
}

// A conversation under way takes another site, and its next message has
// that site's folder open and named in the preamble, with the git
// settings of the conversation; the history stays. Taken off again, the
// next turn is of its first site alone. The rules are those of opening
// one: sites of this node, and only a panel conversation of a site.
func TestAConversationUnderWayTakesAnotherSite(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindResult, Text: "ok"}}}
	m, root, bus := newManager(t, p)
	os.MkdirAll(filepath.Join(root, "sites", "c.test"), 0o755)
	var envFor []string
	m.SetTurnEnv(func(key string) map[string]string {
		envFor = append(envFor, key)
		return map[string]string{"GIT_FOR": key}
	})
	ch, unsub := bus.Subscribe()
	defer unsub()
	name, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: []string{"b.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Send(name, "change the header", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	c := filepath.Join(root, "sites", "c.test")
	if slices.Contains(p.last().Jail.Shared, c) {
		t.Fatal("c.test is open before it was added")
	}

	got, err := m.SetSites(name, []string{"b.test", "c.test"})
	if err != nil || !slices.Equal(got, []string{"b.test", "c.test"}) {
		t.Fatalf("%v %v", got, err)
	}
	waitFor(t, ch, "chat.sites")
	if _, err := m.Send(name, "and the vertical's too", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	req := p.last()
	if !slices.Contains(req.Jail.Shared, c) || !strings.Contains(req.System, "c.test: its folder "+c) || req.Env["GIT_FOR"] != name {
		t.Fatalf("the added site is not reached: shared %v, git for %q", req.Jail.Shared, req.Env["GIT_FOR"])
	}
	if h, _ := m.History(name); len(h.Turns) != 4 {
		t.Fatalf("the history did not stay: %d turns", len(h.Turns))
	}
	found := false
	for _, sm := range m.Including("c.test") {
		found = found || sm.Name == name
	}
	if !found {
		t.Fatal("c.test's list does not show the conversation that now works on it")
	}

	// Every other site taken off: a conversation of its first site alone.
	if got, err := m.SetSites(name, nil); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := m.Send(name, "only here now", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	if req := p.last(); slices.Contains(req.Jail.Shared, c) || strings.Contains(req.System, "several sites") || req.Env["GIT_FOR"] != "a.test" {
		t.Fatalf("still reaches the others: shared %v, git for %q", req.Jail.Shared, req.Env["GIT_FOR"])
	}

	for _, bad := range [][]string{{"elsewhere.test"}, {Middleware}, {"../a.test"}} {
		if _, err := m.SetSites(name, bad); !errors.Is(err, ErrSites) {
			t.Errorf("%v: %v, want ErrSites", bad, err)
		}
	}
	door, _ := m.Create("a.test", CreateOptions{Origin: OriginSite})
	for _, n := range []string{"a.test", Middleware, door} {
		if _, err := m.SetSites(n, []string{"b.test"}); err == nil {
			t.Errorf("%s took other sites", n)
		}
	}
}
