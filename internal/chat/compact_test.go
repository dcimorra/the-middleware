package chat

import (
	"errors"
	"math"
	"testing"

	"github.com/dcimorra/the-middleware/internal/agent"
)

// compacter is a fake provider that compacts, as Claude Code does.
type compacter struct{ *fakeProvider }

func (compacter) CompactPrompt() string { return "/compact" }

// The panel compacts a conversation: the agent's own command goes alone
// on the session the conversation is in, the turn says the size before
// and after and how long it took, the conversation keeps the size after,
// and the empty answer is not taken for a silent agent and run again.
func TestACompactionRunsTheAgentsCommandAndSaysTheSizes(t *testing.T) {
	p := &fakeProvider{key: "fake", scripts: [][]agent.Event{
		{{Kind: agent.KindText, Text: "done", SessionID: "s1"}, {Kind: agent.KindResult, SessionID: "s1", Context: 50000, Window: 200000}},
		{{Kind: agent.KindCompact, Context: 52000, After: 8000, SessionID: "s1"}, {Kind: agent.KindResult, SessionID: "s1"}},
	}}
	m, _, bus := newManager(t, p)
	reg := agent.NewRegistry()
	reg.Register(compacter{p})
	m.opts.Registry = reg
	ch, unsub := bus.Subscribe()
	defer unsub()

	if _, err := m.Compact("a.test"); !errors.Is(err, ErrNoCompact) {
		t.Fatalf("a conversation with no session compacted: %v", err)
	}
	if _, err := m.Send("a.test", "build the thing", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	plan, err := m.PlanCompact("a.test")
	if err != nil || !plan.Can || plan.Before != 50000 || plan.Window != 200000 || plan.Seconds <= 0 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if _, err := m.Compact("a.test"); err != nil {
		t.Fatal(err)
	}
	if ev := waitFor(t, ch, "agent.compact"); ev.Data["after"] != 8000 {
		t.Fatalf("compact event %+v", ev.Data)
	}
	done := waitFor(t, ch, "agent.done")
	if done.Data["compact"] == nil {
		t.Fatalf("done says nothing of the compaction: %+v", done.Data)
	}
	if req := p.last(); req.Prompt != "/compact" || req.SessionID != "s1" {
		t.Fatalf("prompt %q on session %q", req.Prompt, req.SessionID)
	}
	if n := len(p.reqs); n != 2 {
		t.Fatalf("%d runs: the compaction was run again as an empty answer", n)
	}
	c, _ := m.History("a.test")
	if len(c.Turns) != 4 {
		t.Fatalf("turns %+v", c.Turns)
	}
	ask, got := c.Turns[2], c.Turns[3].Compact
	if ask.Command != CommandCompact || got == nil || got.Before != 52000 || got.After != 8000 || got.Window != 200000 {
		t.Fatalf("turn %+v, compaction %+v", ask, got)
	}
	if c.Context != 8000 || c.Title != "build the thing" {
		t.Fatalf("conversation context %d, title %q", c.Context, c.Title)
	}
	// The next estimate learns from this one.
	if plan, _ := m.PlanCompact("a.test"); plan.Before != 8000 {
		t.Fatalf("plan after %+v", plan)
	}

	// An agent that cannot compact is not asked to.
	plain := &fakeProvider{key: "fake"}
	m2, _, _ := newManager(t, plain)
	c2 := m2.load("a.test")
	c2.Provider, c2.Sessions = "fake", map[string]string{"fake": "s9"}
	m2.save(c2)
	if _, err := m2.Compact("a.test"); !errors.Is(err, ErrNoCompact) {
		t.Fatalf("an agent without compaction: %v", err)
	}
	if plan, _ := m2.PlanCompact("a.test"); plan.Can || plan.Why == "" {
		t.Fatalf("plan %+v", plan)
	}
}

// A turn the CLI compacted by itself on the way, its context full, is an
// answer like any other: what it said is kept whole, its compaction is
// marked automatic and carries no seconds (the turn's length is not the
// compaction's), and the estimate of the next compaction leaves it out.
func TestAnAutomaticCompactionKeepsTheAnswer(t *testing.T) {
	p := &fakeProvider{key: "fake", scripts: [][]agent.Event{
		{
			{Kind: agent.KindText, Text: "looking at it", SessionID: "s1"},
			{Kind: agent.KindCompact, Context: 190000, After: 30000, Text: "auto", SessionID: "s1"},
			{Kind: agent.KindText, Text: "all done: the thing is built", SessionID: "s1"},
			{Kind: agent.KindResult, SessionID: "s1", Context: 34000, Window: 200000},
		},
	}}
	m, _, bus := newManager(t, p)
	ch, unsub := bus.Subscribe()
	defer unsub()
	if _, err := m.Send("a.test", "build the thing", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	c, _ := m.History("a.test")
	if len(c.Turns) != 2 {
		t.Fatalf("turns %+v", c.Turns)
	}
	got := c.Turns[1]
	if got.Role != "assistant" || got.Text != "looking at it\n\nall done: the thing is built" {
		t.Fatalf("the answer was not kept: %+v", got)
	}
	if got.Compact == nil || !got.Compact.Auto || got.Compact.Seconds != 0 || got.Compact.Before != 190000 || got.Compact.After != 30000 {
		t.Fatalf("compaction %+v", got.Compact)
	}
	// Turns saved before Auto existed carry the whole turn's seconds: the
	// estimate goes by the command before the turn, not by the mark.
	c.Turns[1].Compact.Auto, c.Turns[1].Compact.Seconds = false, 600
	c.Context = 30000
	if est, guess := estimateCompact(c), int(math.Ceil(compactBase+30000*compactRate)); est != guess {
		t.Fatalf("estimate %d, want the default %d", est, guess)
	}
}

// A favourite is listed first, survives the deletion of every
// conversation, and one emptied keeps its title, sites and mark and stays
// listed with no message: a group of sites is emptied, not made again.
func TestAFavouriteIsKeptAndAnEmptiedConversationStays(t *testing.T) {
	p := &fakeProvider{key: "fake", script: []agent.Event{{Kind: agent.KindText, Text: "ok", SessionID: "s1"}, {Kind: agent.KindResult, SessionID: "s1"}}}
	m, _, bus := newManager(t, p)
	ch, unsub := bus.Subscribe()
	defer unsub()
	group, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel, Title: "Paraloo", Sites: []string{"b.test"}})
	other, _ := m.Create("a.test", CreateOptions{Origin: OriginPanel})
	for _, n := range []string{group, other} {
		if _, err := m.Send(n, "hi", ""); err != nil {
			t.Fatal(err)
		}
		waitFor(t, ch, "agent.done")
	}
	if err := m.Pin(group, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Clear(group); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Conversation(group)
	if len(c.Turns) != 0 || c.SessionID != "" || len(c.Sessions) != 0 || !c.Pinned || c.Title != "Paraloo" || len(c.Sites) != 1 || c.Cleared.IsZero() {
		t.Fatalf("emptied %+v", c)
	}
	listed := false
	for _, sm := range m.List("a.test") {
		listed = listed || (sm.Name == group && sm.Pinned)
	}
	if !listed {
		t.Fatal("the emptied favourite is not listed")
	}
	if multi := m.Multi(); len(multi) != 1 || !multi[0].Pinned {
		t.Fatalf("multi %+v", multi)
	}
	// The next message starts a new session.
	if _, err := m.Send(group, "again", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, "agent.done")
	if p.last().SessionID != "" {
		t.Fatalf("an emptied conversation resumed %q", p.last().SessionID)
	}
	if n, err := m.Purge("a.test"); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if _, err := m.Conversation(group); err != nil {
		t.Fatalf("the favourite went with the purge: %v", err)
	}
	if _, err := m.Conversation(other); err == nil {
		t.Fatal("the other one stayed")
	}
	if n, _, _ := m.PurgeAll(); n != 0 {
		t.Fatalf("purge all took %d", n)
	}
	if _, err := m.Conversation(group); err != nil {
		t.Fatalf("the favourite went with the purge of the node: %v", err)
	}
}
