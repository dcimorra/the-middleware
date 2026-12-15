package chat

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/agent"
)

// A session of the agent a site was handed to is a conversation of that
// site: the site's own walls, with the test copies of its mission open
// like the site's folder, and told on top of the site's preamble that it
// decides everything and that nobody answers. What the operator refused
// is checked here too: the text names its tools as a menu and prescribes
// no step before or after a change.
func TestASingularitySessionRunsInsideTheSitesWallsWithItsCopies(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindResult, Text: "Summary: s\nNext: 1d, look"}}}
	m, root, bus := newManager(t, p)
	for _, d := range []string{"staging.a.test", "c.test"} {
		os.MkdirAll(filepath.Join(root, "sites", d), 0o755)
	}
	copies := []string{"staging.a.test", "gone.test"}
	m.SetCopies(func(domain string) []string {
		if domain != "a.test" {
			return nil
		}
		return copies
	})
	m.SetTurnEnv(func(key string) map[string]string { return map[string]string{"GIT_FOR": key} })
	name, err := m.Create("a.test", CreateOptions{Origin: OriginSingularity, Title: "Singularity"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Reach(name); !slices.Equal(got, []string{"staging.a.test"}) {
		t.Fatalf("reach %v", got)
	}
	ch, unsub := bus.Subscribe()
	defer unsub()
	if _, err := m.Send(name, "Wake. The goal: grow.", ""); err != nil {
		t.Fatal(err)
	}
	done := waitFor(t, ch, "agent.done")
	if done.Data["origin"] != OriginSingularity {
		t.Errorf("the turn's end does not say whose it is: %v", done.Data["origin"])
	}
	req := p.last()
	a, cp, other := filepath.Join(root, "sites", "a.test"), filepath.Join(root, "sites", "staging.a.test"), filepath.Join(root, "sites", "c.test")
	if req.Workdir != a || req.Jail.SiteDir != a {
		t.Fatalf("it does not run in the site's folder: %s", req.Workdir)
	}
	if !slices.Contains(req.Jail.Shared, cp) || slices.Contains(req.Jail.Shared, other) {
		t.Fatalf("shared %v", req.Jail.Shared)
	}
	if !slices.Contains(req.Jail.Deny, other) || !slices.Contains(req.Jail.Deny, filepath.Join(root, "data", "chat")) {
		t.Fatalf("another site, or the house's data, is open to it: %v", req.Jail.Deny)
	}
	for _, want := range []string{
		"You are working on the site a.test",
		"handed to you whole",
		"nobody answers",
		"a menu and not a procedure",
		"middleware singularity done a.test -",
		"middleware site staging a.test",
		"staging.a.test: its folder " + cp,
		filepath.Join(root, "data", "homes", "a.test", "singularity", "notebook.md"),
	} {
		if !strings.Contains(req.System, want) {
			t.Errorf("its session is not told %q", want)
		}
	}
	for _, no := range []string{"you must first", "before every change", "always use a test copy", "always make a copy"} {
		if strings.Contains(strings.ToLower(req.System), no) {
			t.Errorf("its session prescribes how to work: %q", no)
		}
	}
	// It pushes to the site's repositories as the site's conversations
	// do: the site is its own, repositories included.
	if req.Env["GIT_FOR"] == "" {
		t.Error("its turn has no git settings")
	}

	// Idle, its sessions are not in the bar of recent conversations, and
	// a question a turn left is not the operator's to answer.
	for _, r := range m.Recent(50) {
		if r.Name == name {
			t.Error("an idle session of the agent is listed among the recent conversations")
		}
	}

	// A plain conversation of the site is told none of it and reaches no
	// copy.
	if _, err := m.Send("a.test", "hello", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	if req := p.last(); strings.Contains(req.System, "handed to you whole") || slices.Contains(req.Jail.Shared, cp) {
		t.Fatal("the site's own conversation was taken for its agent")
	}
}
