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

// A conversation of several sites opens another thread on the same sites:
// its own turns and session, the same folders open, the group listed once
// on the sites page (by its last used thread, counting them), and the
// threads beside each other in the conversation, the oldest first. The
// first one keeps its turns.
func TestAConversationOfSeveralSitesOpensAnotherThread(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindResult, Text: "ok"}}}
	m, root, bus := newManager(t, p)
	os.MkdirAll(filepath.Join(root, "sites", "c.test"), 0o755)
	ch, unsub := bus.Subscribe()
	defer unsub()
	first, err := m.Create("a.test", CreateOptions{Origin: OriginPanel, Title: "Paraloo", Sites: []string{"b.test", "c.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Send(first, "change the header of all of them", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")

	second, err := m.NewThread(first, "")
	if err != nil {
		t.Fatal(err)
	}
	if second == first || !strings.HasPrefix(second, "a.test#") {
		t.Fatalf("new thread %q", second)
	}
	if got := m.Reach(second); !slices.Equal(got, []string{"b.test", "c.test"}) {
		t.Fatalf("the new thread reaches %v", got)
	}
	// Opened a moment ago, it is a thread already, though with no message.
	h, _ := m.History(second)
	if len(h.Turns) != 0 || len(h.Threads) != 2 || h.Threads[0].Name != first || h.Threads[1].Name != second {
		t.Fatalf("history of the new thread: %d turns, threads %+v", len(h.Turns), h.Threads)
	}
	if _, err := m.Send(second, "now something else", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	if req := p.last(); !slices.Contains(req.Jail.Shared, filepath.Join(root, "sites", "c.test")) || !strings.Contains(req.System, "several sites") {
		t.Fatalf("the new thread's turn does not open the sites: %v", req.Jail.Shared)
	}
	if h, _ := m.History(first); len(h.Turns) != 2 || len(h.Threads) != 2 {
		t.Fatalf("the first thread: %d turns, %d threads", len(h.Turns), len(h.Threads))
	}
	// A third from the second is of the same group, not a group of its own.
	third, err := m.NewThread(second, "Precios")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.ThreadNames(first); len(got) != 3 || !slices.Contains(got, third) {
		t.Fatalf("thread names %v", got)
	}
	// The third, with no message yet, is not counted, as lists leave
	// those out.
	got := m.Multi()
	if len(got) != 1 || got[0].Threads != 2 || got[0].Name != second {
		t.Fatalf("the sites page lists the group as %+v", got)
	}
	if in := m.Including("b.test"); len(in) != 1 || in[0].Threads != 2 {
		t.Fatalf("b.test's list %+v", in)
	}
}

// The sites belong to the group: changed from any thread they change in
// every one, so no thread works on other sites under the same name.
func TestTheSitesOfAConversationAreEveryThreads(t *testing.T) {
	m, root, _ := newManager(t, &fakeProvider{key: "fake"})
	os.MkdirAll(filepath.Join(root, "sites", "c.test"), 0o755)
	first, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: []string{"b.test"}})
	second, err := m.NewThread(first, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range m.ThreadNames(second) {
		if _, err := m.SetSites(n, []string{"b.test", "c.test"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{first, second} {
		if got := m.Reach(n); !slices.Equal(got, []string{"b.test", "c.test"}) {
			t.Fatalf("%s reaches %v", n, got)
		}
	}
}

// Only a conversation of several sites has threads, and a thread is
// closed only while the group has another: the last one is the
// conversation itself.
func TestOnlyAConversationOfSeveralSitesHasThreads(t *testing.T) {
	m, _, _ := newManager(t, &fakeProvider{key: "fake"})
	plain, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel})
	door, _ := m.Create("a.test", CreateOptions{Origin: OriginSite})
	companion, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel, Partner: &Partner{Node: "n1", Name: "x.test#1"}})
	for _, n := range []string{"a.test", plain, door, companion, "a.test#ffff"} {
		if _, err := m.NewThread(n, ""); err == nil {
			t.Errorf("%s opened a thread", n)
		}
	}
	first, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel, Sites: []string{"b.test"}})
	if err := m.DeleteThread(first); !errors.Is(err, ErrThread) {
		t.Fatalf("the only thread closed: %v", err)
	}
	second, _ := m.NewThread(first, "")
	if err := m.DeleteThread(first); err != nil {
		t.Fatal(err)
	}
	// The group goes on in the second, under the first's id as its key.
	if got := m.ThreadNames(second); !slices.Equal(got, []string{second}) {
		t.Fatalf("threads after closing the first: %v", got)
	}
	third, err := m.NewThread(second, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.ThreadNames(third); len(got) != 2 {
		t.Fatalf("threads %v", got)
	}
}
