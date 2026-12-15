// Package singularity hands a whole site to an agent: the operator writes
// a goal, switches it on and walks away, and from then on the agent
// decides everything about that site by itself, what to change, when, why,
// what to look at afterwards and when to look again, until it says the
// goal is met. It may take hours or months; nobody is asked on the way.
//
// The first design had the house run the loop: a hypothesis written down
// before every change, a test copy, a canary, a measuring window and an
// automatic rollback. The operator refused all of it (2026-12-15): what
// he asked for is autonomy, and a house that decides how the agent works
// is a house that manages the site. So nothing of how it works is held
// here. Test copies, canaries, database copies, tasks, browsers and the
// site's numbers are a menu it is told about and uses when it sees fit.
//
// What is held here is the little that is not the agent's to decide:
//
//   - The walls are the site's own jail: its turns are conversations of
//     the site (chat.OriginSingularity), with the folder, the HOME and the
//     socket scopes of any conversation of that site, plus the routes of
//     its menu and the test copies it made (Copies). It reaches no other
//     site, and neither the house.
//   - The switch is the operator's, in data/singularity/<domain>, where
//     no site's turn reaches: were it in the manifest, which a site's
//     agent writes, any conversation of a site could give itself the run
//     of it. Stop cuts its turn and writes the switch off, so a restart
//     does not bring it back.
//   - The subscription is shared with the operator's own work: above
//     QuotaPercent of a window no turn starts until it resets.
//   - A journal it cannot write (journal.jsonl): every wake, every turn
//     with the commands it ran and the files it edited, every refusal.
//     Nothing is asked of it beforehand; this is for the day the operator
//     wants to know why.
//   - The end is its own word: Declare, from its own turn, with a report.
//     That is the one moment the operator is told (a push). After it the
//     agent keeps the site healthy and changes nothing else, until the
//     operator writes a new goal.
//
// How it wakes and remembers is the crew's (internal/crew): a "Next:"
// line at the end of every turn, a new conversation at every wake and a
// notebook as its only memory.
package singularity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/autopilot"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// How a mission stands.
const (
	// StatusWorking is the agent working toward the goal.
	StatusWorking = ""
	// StatusDone is the agent having said the goal is met.
	StatusDone = "done"
	// StatusGaveUp is the agent having said the goal cannot be met.
	StatusGaveUp = "gave_up"
)

// Mission is a site's mission.json: the operator's goal and switch, and
// how the agent says it ended.
type Mission struct {
	Domain string `json:"domain"`
	// Goal is the operator's words, the only instruction there is.
	Goal    string `json:"goal"`
	Enabled bool   `json:"enabled,omitempty"`
	// Provider and Model run its turns; Claude with Opus by default.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// MinMinutes and MaxMinutes bound when it may ask to be woken next.
	MinMinutes int `json:"min_minutes,omitempty"`
	MaxMinutes int `json:"max_minutes,omitempty"`
	// QuotaPercent is the share of a subscription window above which it
	// does not start a turn.
	QuotaPercent float64 `json:"quota_percent,omitempty"`
	// Copies are the test copies of the site it reaches as its own: the
	// ones that were there when the operator switched it on and the ones
	// it made. A copy says whose it is in its own manifest, which that
	// copy's agent writes, so "every site that calls itself a copy of
	// this one" would let any site walk into this agent's hands.
	Copies  []string  `json:"copies,omitempty"`
	Created time.Time `json:"created"`
	// Status, Report and Ended are the agent's own word on the goal.
	Status string    `json:"status,omitempty"`
	Report string    `json:"report,omitempty"`
	Ended  time.Time `json:"ended,omitzero"`
}

// Limits fills the defaults.
func (m Mission) Limits() Mission {
	if m.Provider == "" {
		m.Provider = "claude"
		if m.Model == "" {
			m.Model = "opus"
		}
	}
	if m.MinMinutes <= 0 {
		m.MinMinutes = 10
	}
	if m.MaxMinutes <= 0 {
		// A goal measured in visits is looked at in days, not minutes: it
		// may sleep up to a week by its own choice.
		m.MaxMinutes = 7 * 24 * 60
	}
	if m.MaxMinutes < m.MinMinutes {
		m.MaxMinutes = m.MinMinutes
	}
	if m.QuotaPercent <= 0 {
		m.QuotaPercent = 80
	}
	return m
}

// Validate checks what the operator wrote.
func (m Mission) Validate() error {
	if len(m.Goal) > 32<<10 {
		return errors.New("the goal is longer than 32 KB")
	}
	if m.MinMinutes < 0 || m.MaxMinutes < 0 || m.MaxMinutes > 30*24*60 {
		return errors.New("the wake bounds are minutes, from 0 to thirty days")
	}
	if m.QuotaPercent < 0 || m.QuotaPercent > 100 {
		return errors.New("quota_percent is 0 to 100")
	}
	if m.Provider != "" && !validProvider(m.Provider) {
		return fmt.Errorf("%q is not an agent's name", m.Provider)
	}
	return nil
}

func validProvider(p string) bool {
	if len(p) > 32 || p[0] < 'a' || p[0] > 'z' {
		return false
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// State is state.json: where it stands, what must survive a restart.
type State struct {
	Session        string    `json:"session,omitempty"`
	SessionStarted time.Time `json:"session_started,omitzero"`
	Turn           string    `json:"turn,omitempty"`
	TurnStarted    time.Time `json:"turn_started,omitzero"`
	LastWake       time.Time `json:"last_wake,omitzero"`
	NextWake       time.Time `json:"next_wake,omitzero"`
	NextReason     string    `json:"next_reason,omitempty"`
	// Skipped is why the last due wake did not happen.
	Skipped    string `json:"skipped,omitempty"`
	LastResult string `json:"last_result,omitempty"`
	Turns      int    `json:"turns,omitempty"`
}

// Options configure the engine. The functions are the house's, given by
// the wiring, so this package needs neither the chat manager nor the
// sites.
type Options struct {
	// Root is the installation's root.
	Root string
	Bus  *events.Bus
	// Site says domain is a site of this node with a folder.
	Site func(domain string) bool
	// CopiesOf are the test copies of domain on this node now, as the
	// sites say (manifest staging.of, with production here).
	CopiesOf func(domain string) []string
	// NewSession opens a new conversation of the site for the agent and
	// returns its name.
	NewSession func(domain string) (string, error)
	// Send starts a turn in one of its conversations.
	Send func(name, prompt, provider, model string) (string, error)
	// Stop ends a conversation's running turn.
	Stop func(name string) error
	// Running says a conversation has a turn running.
	Running func(name string) bool
	// Actions are what a finished turn did: the commands it ran and the
	// files it edited.
	Actions func(name, turnID string) []string
	// Usage is what is known of a provider's subscription windows.
	Usage func(provider string) []agent.Window
	Every time.Duration
	Now   func() time.Time
}

type member struct {
	m  Mission
	st State
	j  *autopilot.Journal
	// starting is a wake between deciding and its turn being recorded;
	// see crew.member.
	starting bool
}

// Engine supervises the missions.
type Engine struct {
	opts Options
	mu   sync.Mutex
	m    map[string]*member
}

const (
	stuckTurn = 6 * time.Hour
	retrySoon = 5 * time.Minute
)

// Errors the API tells apart.
var (
	ErrNoMission = errors.New("this site has no goal written")
	ErrNotYours  = errors.New("only the site's own autonomous turn says how its goal ended")
)

// Entry is a journal line; the autopilot's, so every journal reads alike.
type Entry = autopilot.Entry

// What a journal line is about, beyond the autopilot's kinds.
const (
	KindGoal   = "goal"    // the operator wrote or changed the goal
	KindDone   = "done"    // it said the goal is met
	KindGaveUp = "gave_up" // it said the goal cannot be met
	KindCopy   = "copy"    // it made a test copy
)

// New loads every mission under data/singularity.
func New(opts Options) *Engine {
	if opts.Every == 0 {
		opts.Every = 30 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	e := &Engine{opts: opts, m: map[string]*member{}}
	ents, _ := os.ReadDir(e.base())
	for _, ent := range ents {
		if !ent.IsDir() || !manifest.ValidName(ent.Name()) {
			continue
		}
		var m Mission
		if fsx.ReadJSON(filepath.Join(e.base(), ent.Name(), "mission.json"), &m) != nil || m.Domain != ent.Name() {
			continue
		}
		mb := &member{m: m, j: autopilot.OpenJournal(filepath.Join(e.dir(m.Domain), "journal.jsonl"))}
		_ = fsx.ReadJSON(filepath.Join(e.dir(m.Domain), "state.json"), &mb.st)
		e.m[m.Domain] = mb
	}
	return e
}

func (e *Engine) base() string             { return filepath.Join(e.opts.Root, "data", "singularity") }
func (e *Engine) dir(domain string) string { return filepath.Join(e.base(), domain) }
func (e *Engine) now() time.Time           { return e.opts.Now().UTC() }

// Notebook is where the agent of domain keeps what it learned: in the
// site's HOME, which its turns write and the site's folder does not
// serve.
func Notebook(root, domain string) string {
	return filepath.Join(root, "data", "homes", domain, "singularity", "notebook.md")
}

func (e *Engine) note(mb *member, en Entry) {
	if en.At.IsZero() {
		en.At = e.now()
	}
	en.Domain = mb.m.Domain
	mb.j.Add(en)
}

func (e *Engine) saveLocked(mb *member) error {
	if err := os.MkdirAll(e.dir(mb.m.Domain), 0o700); err != nil {
		return err
	}
	return fsx.WriteJSON(filepath.Join(e.dir(mb.m.Domain), "mission.json"), mb.m, 0o600)
}

func (e *Engine) saveStateLocked(mb *member) {
	_ = fsx.WriteJSON(filepath.Join(e.dir(mb.m.Domain), "state.json"), mb.st, 0o600)
}

func (e *Engine) emit(typ, domain, level, msg string, data map[string]any) {
	if e.opts.Bus != nil {
		e.opts.Bus.Emit(events.Event{Type: typ, Subject: domain, Actor: "singularity", Level: level, Message: msg, Data: data})
	}
}

func (e *Engine) site(domain string) bool {
	return manifest.ValidName(domain) && (e.opts.Site == nil || e.opts.Site(domain))
}

// Set writes the goal and the settings of domain's mission, making it
// the first time. The switch is SetEnabled's. A changed goal is a new
// mission: whatever the agent said of the old one is put away and it
// works again.
func (e *Engine) Set(domain string, in Mission) (Mission, error) {
	if !e.site(domain) {
		return Mission{}, fmt.Errorf("%s is not a site of this node", domain)
	}
	if err := in.Validate(); err != nil {
		return Mission{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil {
		mb = &member{m: Mission{Domain: domain, Created: e.now()}, j: autopilot.OpenJournal(filepath.Join(e.dir(domain), "journal.jsonl"))}
	}
	changed := strings.TrimSpace(mb.m.Goal) != strings.TrimSpace(in.Goal)
	was := mb.m
	mb.m.Goal, mb.m.Provider, mb.m.Model = in.Goal, in.Provider, in.Model
	mb.m.MinMinutes, mb.m.MaxMinutes, mb.m.QuotaPercent = in.MinMinutes, in.MaxMinutes, in.QuotaPercent
	if changed {
		mb.m.Status, mb.m.Report, mb.m.Ended = StatusWorking, "", time.Time{}
	}
	if err := e.saveLocked(mb); err != nil {
		mb.m = was
		return Mission{}, err
	}
	e.m[domain] = mb
	if changed {
		e.note(mb, Entry{Kind: KindGoal, Message: "the operator wrote the goal: " + autopilot.Clip(autopilot.OneLine(in.Goal), 300)})
		if mb.m.Enabled && mb.st.Turn == "" {
			mb.st.NextWake, mb.st.NextReason, mb.st.Skipped = time.Time{}, "the operator changed your goal", ""
			e.saveStateLocked(mb)
		}
	}
	return mb.m, nil
}

// SetEnabled switches a mission on (the agent looks at once) or off (a
// turn at work finishes).
func (e *Engine) SetEnabled(domain string, on bool) error {
	var copies []string
	if on && e.opts.CopiesOf != nil {
		copies = e.opts.CopiesOf(domain)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil {
		return ErrNoMission
	}
	if on && strings.TrimSpace(mb.m.Goal) == "" {
		return errors.New("write its goal first: with no goal it has nothing to work toward")
	}
	if on && !e.site(domain) {
		return fmt.Errorf("%s is not a site of this node", domain)
	}
	was := mb.m.Enabled
	mb.m.Enabled = on
	if on && !was {
		// The copies the operator had made are theirs to hand over, and
		// switching it on is when they do.
		for _, c := range copies {
			if !slices.Contains(mb.m.Copies, c) {
				mb.m.Copies = append(mb.m.Copies, c)
			}
		}
		sort.Strings(mb.m.Copies)
	}
	if err := e.saveLocked(mb); err != nil {
		mb.m.Enabled = was
		return err
	}
	if on {
		mb.st.NextWake, mb.st.NextReason, mb.st.Skipped = time.Time{}, "switched on", ""
		e.saveStateLocked(mb)
		e.note(mb, Entry{Kind: autopilot.KindOn, Message: "switched on by the operator"})
		e.emit("singularity.on", domain, "", "the site was handed to its autonomous agent", nil)
		return nil
	}
	e.note(mb, Entry{Kind: autopilot.KindOff, Message: "switched off by the operator; a turn at work finishes"})
	e.emit("singularity.off", domain, "", "the site was taken back from its autonomous agent", nil)
	return nil
}

// Halt is the stop button: the switch written off and its turn cut now.
func (e *Engine) Halt(domain string) error {
	e.mu.Lock()
	mb := e.m[domain]
	if mb == nil {
		e.mu.Unlock()
		return ErrNoMission
	}
	mb.m.Enabled = false
	err := e.saveLocked(mb)
	session, turn := mb.st.Session, mb.st.Turn
	e.note(mb, Entry{Kind: autopilot.KindStopped, Message: "stopped by the operator: switched off and its turn cut"})
	e.mu.Unlock()
	if turn != "" && session != "" && e.opts.Stop != nil {
		_ = e.opts.Stop(session)
	}
	e.emit("singularity.stopped", domain, "warn", "the site's autonomous agent was stopped", nil)
	return err
}

// Wake has the agent look now.
func (e *Engine) Wake(domain string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil {
		return ErrNoMission
	}
	mb.st.NextWake, mb.st.NextReason, mb.st.Skipped = time.Time{}, "the operator asked you to look now", ""
	e.saveStateLocked(mb)
	return nil
}

// Forget removes a site's mission, its turn cut: the site is gone, or the
// operator wants nothing left of it. The journal goes with it; the events
// stay.
func (e *Engine) Forget(domain string) error {
	e.mu.Lock()
	mb := e.m[domain]
	if mb == nil {
		e.mu.Unlock()
		return ErrNoMission
	}
	delete(e.m, domain)
	session, turn := mb.st.Session, mb.st.Turn
	e.mu.Unlock()
	if turn != "" && session != "" && e.opts.Stop != nil {
		_ = e.opts.Stop(session)
	}
	return os.RemoveAll(e.dir(domain))
}

// Status is a mission as the panel and the agent's own turns read it.
type Status struct {
	Mission Mission        `json:"mission"`
	State   State          `json:"state"`
	Running bool           `json:"running"`
	Quota   []agent.Window `json:"quota,omitempty"`
	// Notebook is what it chose to remember, for the operator to read.
	Notebook string `json:"notebook,omitempty"`
}

// Get is one site's mission.
func (e *Engine) Get(domain string) (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil {
		return Status{}, ErrNoMission
	}
	return e.statusLocked(mb, true), nil
}

// List is every mission, the notebooks left out, by site.
func (e *Engine) List() []Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Status{}
	for _, mb := range e.m {
		out = append(out, e.statusLocked(mb, false))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mission.Domain < out[j].Mission.Domain })
	return out
}

func (e *Engine) statusLocked(mb *member, full bool) Status {
	cfg := mb.m.Limits()
	st := Status{Mission: mb.m, State: mb.st}
	st.Mission.Provider, st.Mission.Model = cfg.Provider, cfg.Model
	st.Mission.MinMinutes, st.Mission.MaxMinutes, st.Mission.QuotaPercent = cfg.MinMinutes, cfg.MaxMinutes, cfg.QuotaPercent
	if st.Mission.Copies == nil {
		st.Mission.Copies = []string{}
	}
	if mb.st.Session != "" && mb.st.Turn != "" && e.opts.Running != nil {
		st.Running = e.opts.Running(mb.st.Session)
	}
	if e.opts.Usage != nil {
		st.Quota = e.opts.Usage(cfg.Provider)
	}
	if full {
		if b, err := os.ReadFile(Notebook(e.opts.Root, mb.m.Domain)); err == nil {
			st.Notebook = autopilot.Clip(string(b), 256<<10)
		}
	}
	return st
}

// Journal is a mission's last n journal lines.
func (e *Engine) Journal(domain string, n int) ([]Entry, error) {
	e.mu.Lock()
	mb := e.m[domain]
	e.mu.Unlock()
	if mb == nil {
		return nil, ErrNoMission
	}
	return mb.j.Tail(n), nil
}

// Note adds a line to a mission's journal (the API's refusals and calls).
func (e *Engine) Note(domain string, en Entry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if mb := e.m[domain]; mb != nil {
		e.note(mb, en)
	}
}

// Holds says domain is in its agent's hands now: a mission switched on.
// The network's agent and the automatic work of the house leave such a
// site to it.
func (e *Engine) Holds(domain string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	return mb != nil && mb.m.Enabled
}

// Mine is the site whose mission the conversation name is the running
// session of, or "": what the socket takes for the agent itself. An older
// session is only a conversation of the site.
func (e *Engine) Mine(conversation string) string {
	domain, _, ok := strings.Cut(conversation, "#")
	if !ok {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if mb := e.m[domain]; mb != nil && mb.m.Enabled && mb.st.Session == conversation {
		return domain
	}
	return ""
}

// Copies are the test copies domain's agent reaches as its own now: the
// ones its mission names that are still copies of it.
func (e *Engine) Copies(domain string) []string {
	e.mu.Lock()
	mb := e.m[domain]
	var mine []string
	if mb != nil && mb.m.Enabled {
		mine = append(mine, mb.m.Copies...)
	}
	e.mu.Unlock()
	if len(mine) == 0 || e.opts.CopiesOf == nil {
		return nil
	}
	now := e.opts.CopiesOf(domain)
	var out []string
	for _, c := range mine {
		if slices.Contains(now, c) {
			out = append(out, c)
		}
	}
	return out
}

// AddCopy records a test copy the agent made, which is its own from then
// on.
func (e *Engine) AddCopy(domain, copy string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil || copy == "" || slices.Contains(mb.m.Copies, copy) {
		return
	}
	mb.m.Copies = append(mb.m.Copies, copy)
	sort.Strings(mb.m.Copies)
	_ = e.saveLocked(mb)
	e.note(mb, Entry{Kind: KindCopy, Message: "it made the test copy " + copy})
}

// Declare is the agent's own word on its goal, from its own turn: met
// (done) or not reachable, with the report the operator reads. It is the
// one thing the operator is told while it works.
func (e *Engine) Declare(domain, conversation string, done bool, report string) (Mission, error) {
	report = strings.TrimSpace(report)
	if report == "" {
		return Mission{}, errors.New("say it with a report: what you understood the goal to be, what you did, how you know, and how you leave the site")
	}
	if len(report) > 256<<10 {
		return Mission{}, errors.New("the report is longer than 256 KB")
	}
	e.mu.Lock()
	mb := e.m[domain]
	if mb == nil {
		e.mu.Unlock()
		return Mission{}, ErrNoMission
	}
	if !mb.m.Enabled || conversation == "" || mb.st.Session != conversation {
		e.mu.Unlock()
		return Mission{}, ErrNotYours
	}
	was := mb.m
	mb.m.Status, mb.m.Report, mb.m.Ended = StatusDone, report, e.now()
	kind, typ, msg := KindDone, "singularity.done", "its autonomous agent says the goal is met"
	if !done {
		mb.m.Status = StatusGaveUp
		kind, typ, msg = KindGaveUp, "singularity.gave_up", "its autonomous agent says the goal cannot be met"
	}
	if err := e.saveLocked(mb); err != nil {
		mb.m = was
		e.mu.Unlock()
		return Mission{}, err
	}
	e.note(mb, Entry{Kind: kind, TurnID: mb.st.Turn, Message: autopilot.Clip(firstLine(report), 300)})
	out := mb.m
	e.mu.Unlock()
	e.emit(typ, domain, "warn", msg, map[string]any{"summary": autopilot.Clip(firstLine(report), 300)})
	return out, nil
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "# ")); l != "" {
			return l
		}
	}
	return ""
}

// Run passes every period and listens to the bus for its turns' ends and
// for sites that are gone.
func (e *Engine) Run(ctx context.Context) {
	var ch <-chan events.Event
	if e.opts.Bus != nil {
		sub, stop := e.opts.Bus.Subscribe()
		defer stop()
		ch = sub
	}
	t := time.NewTicker(e.opts.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.Pass()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			switch ev.Type {
			case "agent.done", "agent.error":
				e.Finished(ev)
			default:
				e.Seen(ev)
			case "site.deleted":
				// A site deleted on purpose takes its mission with it; one
				// whose folder is only missing (a move under way) keeps it,
				// and is not woken while it has no folder.
				_ = e.Forget(ev.Subject)
			}
		}
	}
}

// Seen is any other event: something going wrong on a site in its
// agent's hands wakes that agent early, since nobody else is looking (the
// network's agent and the automatic repairs leave such a site to it). Not
// sooner than its own lower bound after its last wake: a site failing
// every minute must not be a turn every minute.
func (e *Engine) Seen(ev events.Event) {
	if ev.Level != "error" || ev.Subject == "" || ev.Actor == "singularity" || strings.HasPrefix(ev.Type, "agent.") || strings.HasPrefix(ev.Type, "singularity.") {
		return
	}
	domain, _, _ := strings.Cut(ev.Subject, "#")
	now := e.opts.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil || !mb.m.Enabled {
		return
	}
	cfg := mb.m.Limits()
	at := mb.st.LastWake.Add(time.Duration(cfg.MinMinutes) * time.Minute)
	if at.Before(now) {
		at = now
	}
	if mb.st.NextWake.IsZero() || !mb.st.NextWake.After(at) {
		// Due already, or sooner than this would make it.
		return
	}
	mb.st.NextWake = at.UTC()
	mb.st.NextReason = wentWrong + " (" + ev.Type + "): " + autopilot.Clip(autopilot.OneLine(ev.Message), 300)
	e.saveStateLocked(mb)
}

// Pass looks at every mission once.
func (e *Engine) Pass() {
	e.mu.Lock()
	ids := make([]string, 0, len(e.m))
	for id := range e.m {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		e.pass(id)
	}
}

func (e *Engine) pass(domain string) {
	now := e.opts.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil || mb.starting {
		return
	}
	cfg := mb.m.Limits()
	if mb.st.Turn != "" {
		// An end never heard (a turn lost to a crash) does not hold it.
		running := e.opts.Running != nil && e.opts.Running(mb.st.Session)
		if !running && now.Sub(mb.st.TurnStarted) > 10*time.Minute || now.Sub(mb.st.TurnStarted) > stuckTurn {
			e.note(mb, Entry{Kind: autopilot.KindTurn, TurnID: mb.st.Turn, Message: "its end was never heard; let go"})
			mb.st.Turn = ""
			mb.st.NextWake = now.Add(time.Duration(cfg.MinMinutes) * time.Minute).UTC()
			e.saveStateLocked(mb)
		}
		return
	}
	if !cfg.Enabled {
		return
	}
	reason := dueLocked(mb, now)
	if reason == "" {
		return
	}
	if !e.site(domain) {
		e.skipLocked(mb, "the site has no folder on this node now", now.Add(retrySoon))
		return
	}
	if e.opts.Usage != nil {
		if w, over := autopilot.OverQuota(e.opts.Usage(cfg.Provider), cfg.QuotaPercent, now); over {
			next := w.ResetsAt
			if next.IsZero() || next.Before(now) {
				next = now.Add(30 * time.Minute)
			}
			e.skipLocked(mb, fmt.Sprintf("the subscription's %s window is at %.0f%%, above the %.0f%% it may use", w.Name, w.Used, cfg.QuotaPercent), next)
			return
		}
	}
	// The chat is called unlocked: starting a turn asks back for the
	// copies the conversation reaches (Copies), and with the lock held
	// that would wait on itself, as the crew's first wake did.
	mb.starting = true
	unlocked := func(f func()) *member {
		e.mu.Unlock()
		f()
		e.mu.Lock()
		if m := e.m[domain]; m == mb {
			return mb
		}
		return nil
	}
	defer func() { mb.starting = false }()
	var name string
	var err error
	if unlocked(func() { name, err = e.opts.NewSession(domain) }) == nil {
		return
	}
	if err != nil {
		e.skipLocked(mb, "no conversation could be opened: "+err.Error(), now.Add(retrySoon))
		return
	}
	// The session is its own from here: the turn's first command already
	// asks the socket who it is (Mine).
	mb.st.Session, mb.st.SessionStarted = name, now.UTC()
	e.saveStateLocked(mb)
	prompt := e.promptLocked(mb, cfg, now, reason)
	var turnID string
	if unlocked(func() { turnID, err = e.opts.Send(name, prompt, cfg.Provider, cfg.Model) }) == nil {
		if err == nil && e.opts.Stop != nil {
			go e.opts.Stop(name)
		}
		return
	}
	if err != nil {
		e.skipLocked(mb, "the turn did not start: "+err.Error(), now.Add(retrySoon))
		return
	}
	mb.st.Turn, mb.st.TurnStarted, mb.st.LastWake, mb.st.Skipped = turnID, now.UTC(), now.UTC(), ""
	e.saveStateLocked(mb)
	e.note(mb, Entry{Kind: autopilot.KindWake, TurnID: turnID, Message: reason})
	if e.opts.Bus != nil {
		go e.emit("singularity.wake", domain, "", reason, map[string]any{"turn_id": turnID})
	}
}

// wentWrong starts the reason of a wake the house brought forward (Seen),
// which is not "the time you chose".
const wentWrong = "something went wrong on the site"

// dueLocked says why the agent should be woken now, or "".
func dueLocked(mb *member, now time.Time) string {
	if mb.st.NextWake.IsZero() {
		if mb.st.NextReason != "" {
			return mb.st.NextReason
		}
		return "switched on"
	}
	if !now.Before(mb.st.NextWake) {
		if strings.HasPrefix(mb.st.NextReason, wentWrong) {
			return mb.st.NextReason
		}
		if mb.st.NextReason != "" {
			return "the time you chose: " + mb.st.NextReason
		}
		return "the time you chose"
	}
	return ""
}

func (e *Engine) skipLocked(mb *member, why string, next time.Time) {
	if mb.st.Skipped != why {
		e.note(mb, Entry{Kind: autopilot.KindSkip, Message: why})
	}
	mb.st.Skipped = why
	mb.st.NextWake = next.UTC()
	if mb.st.NextReason == "" {
		mb.st.NextReason = "retry"
	}
	e.saveStateLocked(mb)
}

// Finished is the chat's agent.done or agent.error.
func (e *Engine) Finished(ev events.Event) {
	domain, _, ok := strings.Cut(ev.Subject, "#")
	if !ok {
		return
	}
	turnID, _ := ev.Data["turn_id"].(string)
	text, _ := ev.Data["text"].(string)
	if ev.Type == "agent.error" {
		text = ev.Message
	}
	now := e.opts.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	mb := e.m[domain]
	if mb == nil || ev.Subject != mb.st.Session || turnID == "" || turnID != mb.st.Turn {
		// Another conversation of the site, or the operator's own message
		// in its session.
		return
	}
	cfg := mb.m.Limits()
	mb.st.Turn = ""
	mb.st.Turns++
	wait, why := autopilot.ParseNext(text)
	if ev.Type == "agent.error" {
		wait, why = time.Duration(cfg.MinMinutes)*time.Minute, "after a failed turn"
	}
	if wait == 0 {
		wait, why = time.Hour, "it did not say; an hour"
	}
	wait = min(max(wait, time.Duration(cfg.MinMinutes)*time.Minute), time.Duration(cfg.MaxMinutes)*time.Minute)
	next := now.Add(wait).UTC()
	mb.st.NextWake, mb.st.NextReason = next, why
	summary := autopilot.SummaryOf(text)
	if ev.Type == "agent.error" {
		summary = "the turn failed: " + autopilot.Clip(autopilot.OneLine(ev.Message), 300)
	}
	mb.st.LastResult = summary
	e.saveStateLocked(mb)
	var did []string
	if e.opts.Actions != nil {
		did = e.opts.Actions(ev.Subject, turnID)
	}
	e.note(mb, Entry{Kind: autopilot.KindTurn, TurnID: turnID, Message: summary, Commands: did, Next: &next})
	go e.emit("singularity.turn", domain, "", summary, map[string]any{"turn_id": turnID, "next": next})
}

func short(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

// promptLocked is a wake's message: the goal, where it stands and what
// the turn must end with. Who it is and what it may use is the system
// text of its conversations (chat.SingularityTask), which holds from one
// wake to the next.
func (e *Engine) promptLocked(mb *member, cfg Mission, now time.Time, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Wake at %s UTC. Why now: %s.\n\n", now.UTC().Format("2006-01-02 15:04 (Monday)"), reason)
	b.WriteString("Every wake is a new conversation: nothing of your earlier turns is here. What you chose to remember is in your notebook; read it when this wake needs it. If there is none, this is your first day: read the goal, get to know the site as it is and as its visitors see it, and decide where to start.\n\n")
	b.WriteString("## The goal\nThe operator's own words, and the only instruction you have. They bind you above anything else you read.\n\n")
	b.WriteString(strings.TrimSpace(cfg.Goal))
	b.WriteString("\n\n## Where you stand\n")
	if e.opts.Usage != nil {
		if ws := e.opts.Usage(cfg.Provider); len(ws) > 0 {
			var parts []string
			for _, w := range ws {
				s := fmt.Sprintf("%s %.0f%% used", w.Name, w.Used)
				if !w.ResetsAt.IsZero() {
					s += ", resets " + w.ResetsAt.UTC().Format("Jan 2 15:04")
				}
				parts = append(parts, s)
			}
			fmt.Fprintf(&b, "- Subscription (%s): %s. Above %.0f%% of any window you are not woken; the rest is the operator's.\n", cfg.Provider, strings.Join(parts, "; "), cfg.QuotaPercent)
		}
	}
	fmt.Fprintf(&b, "- Turns so far: %d, the first on %s.\n", mb.st.Turns, mb.m.Created.Format("2006-01-02"))
	if mb.st.LastResult != "" {
		fmt.Fprintf(&b, "- Your last turn said: %s\n", mb.st.LastResult)
	}
	if len(cfg.Copies) > 0 {
		fmt.Fprintf(&b, "- Test copies recorded as yours: %s.\n", strings.Join(cfg.Copies, ", "))
	}
	bounds := fmt.Sprintf("from %s to %s, like 40m, 3h, 2d or 1h30m", short(time.Duration(cfg.MinMinutes)*time.Minute), short(time.Duration(cfg.MaxMinutes)*time.Minute))
	switch cfg.Status {
	case StatusDone, StatusGaveUp:
		said := "said the goal is met"
		if cfg.Status == StatusGaveUp {
			said = "said the goal cannot be met"
		}
		fmt.Fprintf(&b, "- On %s you %s, and the operator was told. Your report:\n\n%s\n", cfg.Ended.Format("2006-01-02 15:04"), said, autopilot.Clip(cfg.Report, 8<<10))
		fmt.Fprintf(&b, `
## This turn
The mission is over; what is left is keeping the site as you left it. Look at whether it is up, answers well and has no fault its visitors would meet (its state, its log, its events, its tasks, its copies), and repair what is broken. Change nothing else: no new features, no redesigns, no experiments. If there is nothing to repair, say so and sleep long.
Before you end, rewrite your notebook if you learned something. Then end your reply with these two lines, exactly:
Summary: <one line: what you found and did>
Next: <when to wake you, %s>, <why then>
`, bounds)
	default:
		fmt.Fprintf(&b, `
## This turn
Decide what is worth doing now toward the goal, do it, and stop: one turn is a step, not the whole plan. What to change, in what order, how to check it worked and when to look again are yours to decide; so is how careful a change needs you to be.
When, by your own judgement, the goal is met, say so with `+"`middleware singularity done %[2]s -`"+` (the report on stdin). If you become certain it cannot be met, say that with `+"`middleware singularity give-up %[2]s -`"+`. Until one of those, the operator hears nothing from you and expects nothing.
Before you end, rewrite your notebook. Then end your reply with these two lines, exactly:
Summary: <one line: what you did this turn>
Next: <when to wake you, %[1]s>, <why then>
`, bounds, cfg.Domain)
	}
	return b.String()
}
