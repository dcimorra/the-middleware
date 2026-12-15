package singularity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/events"
)

type fakeChat struct {
	mu       sync.Mutex
	sessions int
	prompts  []string
	running  bool
	stopped  []string
	copies   []string
}

func newEngine(t *testing.T, root string, now *time.Time, usage []agent.Window) (*Engine, *fakeChat) {
	t.Helper()
	fc := &fakeChat{}
	e := New(Options{
		Root: root, Bus: events.New(""),
		Site: func(domain string) bool {
			st, err := os.Stat(filepath.Join(root, "sites", domain))
			return err == nil && st.IsDir()
		},
		CopiesOf: func(string) []string { fc.mu.Lock(); defer fc.mu.Unlock(); return append([]string(nil), fc.copies...) },
		NewSession: func(domain string) (string, error) {
			fc.mu.Lock()
			defer fc.mu.Unlock()
			fc.sessions++
			return domain + "#a" + strings.Repeat("0", fc.sessions), nil
		},
		Send: func(name, prompt, provider, model string) (string, error) {
			fc.mu.Lock()
			defer fc.mu.Unlock()
			fc.prompts = append(fc.prompts, prompt)
			fc.running = true
			return "t" + string(rune('0'+len(fc.prompts))), nil
		},
		Running: func(string) bool { fc.mu.Lock(); defer fc.mu.Unlock(); return fc.running },
		Stop: func(name string) error {
			fc.mu.Lock()
			defer fc.mu.Unlock()
			fc.stopped = append(fc.stopped, name)
			return nil
		},
		Actions: func(string, string) []string { return []string{"npm run build", "edit /sites/a.test/index.html"} },
		Usage:   func(string) []agent.Window { return usage },
		Now:     func() time.Time { return *now },
	})
	return e, fc
}

func site(t *testing.T, domain string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sites", domain), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func (e *Engine) end(fc *fakeChat, domain, text string) {
	st, _ := e.Get(domain)
	fc.mu.Lock()
	fc.running = false
	fc.mu.Unlock()
	e.Finished(events.Event{Type: "agent.done", Subject: st.State.Session, Data: map[string]any{"turn_id": st.State.Turn, "text": text}})
}

func (fc *fakeChat) last() string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.prompts) == 0 {
		return ""
	}
	return fc.prompts[len(fc.prompts)-1]
}

// The whole life of a mission, as the operator asked for it: a goal and a
// switch are all they give; the agent is woken with the goal and nothing
// else it must do, sleeps for what it says, says itself when the goal is
// met, and from then on is woken only to keep the site as it left it.
func TestASiteIsHandedOverWorkedOnAndDeclaredDoneByItsAgent(t *testing.T) {
	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	root := site(t, "a.test")
	e, fc := newEngine(t, root, &now, nil)

	if err := e.SetEnabled("a.test", true); !errors.Is(err, ErrNoMission) {
		t.Fatalf("on with no goal written: %v", err)
	}
	if _, err := e.Set("ghost.test", Mission{Goal: "x"}); err == nil {
		t.Fatal("a goal for a site that is not there was taken")
	}
	if _, err := e.Set("a.test", Mission{}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetEnabled("a.test", true); err == nil {
		t.Fatal("switched on with an empty goal")
	}
	if _, err := e.Set("a.test", Mission{Goal: "Llega a mil visitas al día"}); err != nil {
		t.Fatal(err)
	}
	e.Pass()
	if fc.sessions != 0 {
		t.Fatal("a mission that is off was woken")
	}
	if e.Holds("a.test") {
		t.Fatal("a mission that is off holds the site")
	}
	if err := e.SetEnabled("a.test", true); err != nil {
		t.Fatal(err)
	}
	if !e.Holds("a.test") {
		t.Fatal("switched on and the site is not its agent's")
	}
	e.Pass()
	p := fc.last()
	if fc.sessions != 1 || !strings.Contains(p, "Llega a mil visitas al día") || !strings.Contains(p, "switched on") {
		t.Fatalf("first wake: %d sessions, prompt:\n%s", fc.sessions, p)
	}
	for _, want := range []string{"middleware singularity done a.test -", "middleware singularity give-up a.test -", "Next:", "Summary:"} {
		if !strings.Contains(p, want) {
			t.Errorf("the wake does not say %q", want)
		}
	}
	// What the operator refused: a loop the house imposes. The wake names
	// no step the agent must take before or after a change.
	for _, no := range []string{"canary", "staging", "hypothesis", "rollback", "must first"} {
		if strings.Contains(strings.ToLower(p), no) {
			t.Errorf("the wake prescribes how to work (%q):\n%s", no, p)
		}
	}
	st, _ := e.Get("a.test")
	if e.Mine(st.State.Session) != "a.test" {
		t.Fatal("its running session is not taken for its own")
	}
	if e.Mine("a.test#feedbeef") != "" || e.Mine("a.test") != "" {
		t.Fatal("another conversation of the site is taken for the agent")
	}
	e.Pass()
	if fc.sessions != 1 {
		t.Fatal("woken again with a turn at work")
	}

	e.end(fc, "a.test", "Leí el sitio.\nSummary: conocí el sitio\nNext: 3d, a ver las visitas de tres días")
	st, _ = e.Get("a.test")
	if got := st.State.NextWake.Sub(now); got != 72*time.Hour {
		t.Fatalf("it asked for three days and sleeps %s", got)
	}
	if st.State.LastResult != "conocí el sitio" {
		t.Errorf("last result: %q", st.State.LastResult)
	}
	now = now.Add(71 * time.Hour)
	e.Pass()
	if fc.sessions != 1 {
		t.Fatal("woken before the time it chose")
	}
	now = now.Add(2 * time.Hour)
	e.Pass()
	if fc.sessions != 2 || !strings.Contains(fc.last(), "the time you chose: a ver las visitas de tres días") {
		t.Fatalf("second wake: %d sessions\n%s", fc.sessions, fc.last())
	}

	// Nobody but its own running turn says how the goal ended.
	st, _ = e.Get("a.test")
	if _, err := e.Declare("a.test", "a.test#feedbeef", true, "hecho"); !errors.Is(err, ErrNotYours) {
		t.Fatalf("another conversation declared it done: %v", err)
	}
	if _, err := e.Declare("a.test", st.State.Session, true, "  "); err == nil {
		t.Fatal("done with no report")
	}
	bus, stop := e.opts.Bus.Subscribe()
	defer stop()
	m, err := e.Declare("a.test", st.State.Session, true, "# Objetivo cumplido\n\nMil visitas al día durante una semana.")
	if err != nil || m.Status != StatusDone || m.Ended.IsZero() {
		t.Fatalf("declare: %+v, %v", m, err)
	}
	for told := false; !told; {
		select {
		case ev := <-bus:
			if ev.Type != "singularity.done" {
				continue
			}
			if ev.Subject != "a.test" || ev.Data["summary"] != "Objetivo cumplido" {
				t.Fatalf("what the operator is told: %+v", ev)
			}
			told = true
		case <-time.After(2 * time.Second):
			t.Fatal("the operator was not told")
		}
	}
	e.end(fc, "a.test", "Summary: objetivo cumplido\nNext: 1d, revisar")

	// It is still on, and still the site's: what is left is upkeep.
	if !e.Holds("a.test") {
		t.Fatal("after done the site is nobody's")
	}
	now = now.Add(25 * time.Hour)
	e.Pass()
	p = fc.last()
	if fc.sessions != 3 || !strings.Contains(p, "The mission is over") || !strings.Contains(p, "Change nothing else") || !strings.Contains(p, "Mil visitas al día durante una semana") {
		t.Fatalf("the wake after done:\n%s", p)
	}
	if strings.Contains(p, "singularity done") {
		t.Error("a finished mission is told to say done again")
	}
	e.end(fc, "a.test", "Summary: todo bien\nNext: 7d, nada que hacer")

	// A new goal is a new mission.
	if _, err := e.Set("a.test", Mission{Goal: "Ahora, diez mil"}); err != nil {
		t.Fatal(err)
	}
	st, _ = e.Get("a.test")
	if st.Mission.Status != StatusWorking || st.Mission.Report != "" {
		t.Fatalf("a new goal kept the old ending: %+v", st.Mission)
	}
	e.Pass()
	if p = fc.last(); fc.sessions != 4 || !strings.Contains(p, "Ahora, diez mil") || !strings.Contains(p, "the operator changed your goal") || strings.Contains(p, "The mission is over") {
		t.Fatalf("the wake after a new goal:\n%s", p)
	}

	// The journal has it all, by kind, and the turns say what they did.
	j, _ := e.Journal("a.test", 0)
	kinds := map[string]int{}
	var did []string
	for _, en := range j {
		kinds[en.Kind]++
		if en.Kind == "turn" {
			did = en.Commands
		}
	}
	for _, k := range []string{KindGoal, "on", "wake", "turn", KindDone} {
		if kinds[k] == 0 {
			t.Errorf("the journal has no %q line: %v", k, kinds)
		}
	}
	if len(did) != 2 || did[1] != "edit /sites/a.test/index.html" {
		t.Errorf("a turn's line does not say what it did: %v", did)
	}
}

// The switch, the stop and how it ended are decisions: they are on disk
// and a restart finds them as they were.
func TestWhatWasDecidedSurvivesARestart(t *testing.T) {
	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	root := site(t, "a.test")
	e, fc := newEngine(t, root, &now, nil)
	e.Set("a.test", Mission{Goal: "g", Model: "sonnet", Provider: "claude"})
	e.SetEnabled("a.test", true)
	e.Pass()
	st, _ := e.Get("a.test")
	if _, err := e.Declare("a.test", st.State.Session, false, "No se puede: el dominio está vetado."); err != nil {
		t.Fatal(err)
	}

	e2, _ := newEngine(t, root, &now, nil)
	st2, err := e2.Get("a.test")
	if err != nil || !st2.Mission.Enabled || st2.Mission.Status != StatusGaveUp || st2.Mission.Model != "sonnet" || st2.State.Session != st.State.Session {
		t.Fatalf("after a restart: %+v, %v", st2, err)
	}

	// Stop cuts the turn and writes the switch off.
	if err := e.Halt("a.test"); err != nil {
		t.Fatal(err)
	}
	if len(fc.stopped) != 1 || fc.stopped[0] != st.State.Session {
		t.Fatalf("stop did not cut its turn: %v", fc.stopped)
	}
	e3, fc3 := newEngine(t, root, &now, nil)
	if e3.Holds("a.test") {
		t.Fatal("a stopped mission came back on after a restart")
	}
	now = now.Add(48 * time.Hour)
	e3.Pass()
	if fc3.sessions != 0 {
		t.Fatal("a stopped mission was woken")
	}
	if e3.Mine(st.State.Session) != "" {
		t.Fatal("the session of a stopped mission is still taken for the agent")
	}
}

// The subscription is shared: above its share of a window it is not
// woken, and it is when the window resets.
func TestItIsHeldByTheSubscriptionsWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	root := site(t, "a.test")
	usage := []agent.Window{{Name: "5h", Used: 85, ResetsAt: now.Add(2 * time.Hour)}}
	e, fc := newEngine(t, root, &now, usage)
	e.Set("a.test", Mission{Goal: "g"})
	e.SetEnabled("a.test", true)
	e.Pass()
	st, _ := e.Get("a.test")
	if fc.sessions != 0 || !strings.Contains(st.State.Skipped, "85%") || !st.State.NextWake.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("above 80%% of the window: %d sessions, %+v", fc.sessions, st.State)
	}
	usage[0].Used = 10
	now = now.Add(2*time.Hour + time.Minute)
	e.Pass()
	if fc.sessions != 1 {
		t.Fatal("not woken once the window reset")
	}
}

// Its test copies are the ones the operator had when switching it on and
// the ones it made; a site that merely calls itself a copy of this one
// does not walk into its hands, and a copy that is gone is not reached.
func TestItsCopiesAreTheOnesHandedOverAndTheOnesItMade(t *testing.T) {
	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	root := site(t, "a.test")
	e, fc := newEngine(t, root, &now, nil)
	fc.copies = []string{"staging.a.test"}
	e.Set("a.test", Mission{Goal: "g"})
	if got := e.Copies("a.test"); len(got) != 0 {
		t.Fatalf("copies of a mission that is off: %v", got)
	}
	e.SetEnabled("a.test", true)
	if got := e.Copies("a.test"); len(got) != 1 || got[0] != "staging.a.test" {
		t.Fatalf("the copy that was there at the switch: %v", got)
	}
	fc.mu.Lock()
	fc.copies = []string{"staging.a.test", "intruder.test", "try.a.test"}
	fc.mu.Unlock()
	if got := e.Copies("a.test"); len(got) != 1 {
		t.Fatalf("a site that called itself a copy afterwards is reached: %v", got)
	}
	e.AddCopy("a.test", "try.a.test")
	if got := e.Copies("a.test"); len(got) != 2 || got[1] != "try.a.test" {
		t.Fatalf("the copy it made: %v", got)
	}
	fc.mu.Lock()
	fc.copies = []string{"try.a.test"}
	fc.mu.Unlock()
	if got := e.Copies("a.test"); len(got) != 1 || got[0] != "try.a.test" {
		t.Fatalf("a copy that is gone: %v", got)
	}
}

// Something failing on a site in its agent's hands wakes that agent
// early, since nobody else looks at it, but not sooner than its own lower
// bound; and a site deleted takes its mission with it.
func TestAFailureWakesItEarlyAndADeletedSiteIsForgotten(t *testing.T) {
	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	root := site(t, "a.test")
	e, fc := newEngine(t, root, &now, nil)
	e.Set("a.test", Mission{Goal: "g"})
	e.SetEnabled("a.test", true)
	e.Pass()
	e.end(fc, "a.test", "Summary: s\nNext: 5d, medir")
	now = now.Add(2 * time.Minute)
	e.Seen(events.Event{Type: "site.crashed", Subject: "other.test", Level: "error", Message: "exit 1"})
	e.Seen(events.Event{Type: "site.started", Subject: "a.test", Message: "fine"})
	if st, _ := e.Get("a.test"); st.State.NextWake.Sub(now) < 4*24*time.Hour {
		t.Fatalf("woken early for nothing of its own: %+v", st.State)
	}
	e.Seen(events.Event{Type: "site.crashed", Subject: "a.test", Level: "error", Message: "exit 1"})
	st, _ := e.Get("a.test")
	if want := now.Add(8 * time.Minute); !st.State.NextWake.Equal(want) {
		t.Fatalf("a crash two minutes after its wake: next %s, want %s (its ten minutes)", st.State.NextWake, want)
	}
	now = now.Add(9 * time.Minute)
	e.Pass()
	if p := fc.last(); fc.sessions != 2 || !strings.Contains(p, "something went wrong on the site (site.crashed): exit 1") || strings.Contains(p, "the time you chose") {
		t.Fatalf("the early wake:\n%s", p)
	}

	if err := e.Forget("a.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "singularity", "a.test")); !os.IsNotExist(err) {
		t.Fatal("a forgotten mission left its folder")
	}
	if len(fc.stopped) != 1 {
		t.Fatal("forgetting it did not cut its turn")
	}
	if e.Holds("a.test") {
		t.Fatal("a forgotten mission holds the site")
	}
}
