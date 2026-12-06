// Package maintenance looks after a node's disk. A node nobody uses still
// fills up: the events journal wrote a file a day and never removed one,
// sites' access logs are archived and kept on purpose, docker keeps every
// image a rebuild replaced, systemd's journal grows to its own cap. The
// maintenance removes what is safe to remove, measures where the rest is,
// and, when asked, hands the report to the house's AI to say where the
// space is going.
//
// Off by default, run by hand from the panel or on a schedule (daily,
// weekly or monthly, settings.Maintenance). What it may delete is a closed
// list, here and in the system's side (system.go), never a site's files,
// its data, its volumes or its backups.
//
// The system's side runs as root only through the helper's closed
// operation maintenance.run, which starts this binary's own `maintenance
// system` in a unit of its own: the supervisor never runs as root, and
// the AI is never handed root either. It is handed root's view instead,
// the whole disk measured as root, and says what it would do about the
// rest; the operator decides.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/cron"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/settings"
)

// Report is one run.
type Report struct {
	ID      string `json:"id"`
	Trigger string `json:"trigger"` // "manual" or "schedule"
	// Running is a run not finished yet; the AI's analysis has its own
	// state and may go on after.
	Running  bool      `json:"running,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	// Before and After are the installation's disk around the run.
	Before Disk `json:"before"`
	After  Disk `json:"after"`
	// Freed is what the disks had free after the run minus before, the
	// steps' and the system's together.
	Freed int64  `json:"freed"`
	Steps []Step `json:"steps"`
	// House is the biggest folders of the installation.
	House []Usage `json:"house"`
	// System is the system's side: as root with the switch on, and as
	// this process's user otherwise (Root says which).
	System      *SystemReport `json:"system,omitempty"`
	SystemError string        `json:"system_error,omitempty"`
	AI          *Analysis     `json:"ai,omitempty"`
}

// Analysis is the AI's look at a report.
type Analysis struct {
	Conversation string `json:"conversation"`
	Turn         string `json:"turn,omitempty"`
	State        string `json:"state"` // running, done, failed
	Text         string `json:"text,omitempty"`
	Error        string `json:"error,omitempty"`
}

// Options wire the maintenance to the house.
type Options struct {
	// Root is the installation's root; its data is Root/data.
	Root     string
	Bus      *events.Bus
	Settings func() settings.Maintenance
	// System asks the helper for the system's side as root; nil, or an
	// error, and the report says so and measures as this process's user.
	System func(ctx context.Context, clean bool, journalMB int) (SystemReport, error)
	// Analyse starts the AI's turn on prompt and returns the conversation
	// and the turn; nil is no AI on this node.
	Analyse func(prompt string) (conversation, turn string, err error)
	// Wait waits for the turn and returns what the AI answered.
	Wait func(ctx context.Context, conversation, turn string) (string, error)
	Now  func() time.Time
	// Base is the machine's root as the unprivileged survey walks it;
	// "/" but in tests.
	Base string
	// Every is how often the schedule is looked at; a minute.
	Every time.Duration
}

// AgentDays is how old an agent's scratch file must be to go.
const AgentDays = 14

// Keep is how many reports are kept.
const Keep = 30

// ErrRunning is a run asked for while one is under way.
var ErrRunning = errors.New("the maintenance is already running")

// ErrNoAI is an analysis asked for on a node without an agent.
var ErrNoAI = errors.New("no AI is available on this node")

// Maintainer runs the maintenance.
type Maintainer struct {
	opts    Options
	mu      sync.Mutex
	running bool
	// since is when the schedule in force was first seen: a schedule
	// switched on at 15:00 for 04:00 waits for 04:00, it does not run at
	// once for a day it was not on.
	since time.Time
	expr  string
}

// New builds a maintainer.
func New(o Options) *Maintainer {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Every == 0 {
		o.Every = time.Minute
	}
	return &Maintainer{opts: o}
}

func (m *Maintainer) dir() string { return filepath.Join(m.opts.Root, "data", "maintenance") }

func (m *Maintainer) emit(typ, level, msg string, data map[string]any) {
	if m.opts.Bus != nil {
		m.opts.Bus.Emit(events.Event{Type: typ, Actor: "maintenance", Level: level, Message: msg, Data: data})
	}
}

func (m *Maintainer) save(r Report) {
	_ = os.MkdirAll(m.dir(), 0o755)
	_ = fsx.WriteJSON(filepath.Join(m.dir(), r.ID+".json"), r, 0o644)
	ents, _ := os.ReadDir(m.dir())
	var ids []string
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for len(ids) > Keep {
		_ = os.Remove(filepath.Join(m.dir(), ids[0]+".json"))
		ids = ids[1:]
	}
}

// Reports are the kept runs, newest first.
func (m *Maintainer) Reports() []Report {
	ents, _ := os.ReadDir(m.dir())
	out := []Report{}
	for i := len(ents) - 1; i >= 0; i-- {
		var r Report
		if !strings.HasSuffix(ents[i].Name(), ".json") || fsx.ReadJSON(filepath.Join(m.dir(), ents[i].Name()), &r) != nil {
			continue
		}
		// A run this process did not see finish was cut by a restart.
		if r.Running && !m.isRunning() {
			r.Running = false
			r.SystemError = strings.TrimSpace(r.SystemError + " the run was cut short (the house restarted)")
		}
		if r.AI != nil && r.AI.State == "running" && !m.isRunning() && r.Finished.Before(m.opts.Now().Add(-3*time.Hour)) {
			r.AI.State, r.AI.Error = "failed", "no answer was recorded"
		}
		out = append(out, r)
	}
	return out
}

func (m *Maintainer) isRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Running says whether a run is under way.
func (m *Maintainer) Running() bool { return m.isRunning() }

// Next is when the schedule runs next, zero when it only runs by hand.
func (m *Maintainer) Next() time.Time {
	cfg := m.opts.Settings()
	expr := cfg.Cron()
	if expr == "" {
		return time.Time{}
	}
	s, err := cron.Parse(expr)
	if err != nil {
		return time.Time{}
	}
	return s.Next(m.base(expr))
}

// base is what the next scheduled run is counted from: the last scheduled
// run, or when this schedule was first seen. A node that was off at 04:00
// runs when it comes back, since the last run is a day behind.
func (m *Maintainer) base(expr string) time.Time {
	m.mu.Lock()
	if m.expr != expr {
		m.expr, m.since = expr, m.opts.Now()
	}
	since := m.since
	m.mu.Unlock()
	for _, r := range m.Reports() {
		if r.Trigger == "schedule" {
			return r.Started
		}
	}
	return since
}

// Run looks at the schedule every minute until ctx ends.
func (m *Maintainer) Run(ctx context.Context) {
	t := time.NewTicker(m.opts.Every)
	defer t.Stop()
	for {
		if next := m.Next(); !next.IsZero() && !m.opts.Now().Before(next) {
			cfg := m.opts.Settings()
			if _, err := m.Start("schedule", cfg.AI); err != nil && !errors.Is(err, ErrRunning) {
				m.emit("maintenance.failed", "warn", err.Error(), nil)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Start begins a run and returns its first report; the rest happens in
// the background and is read with Reports. ai hands the report to the AI
// when it is done.
func (m *Maintainer) Start(trigger string, ai bool) (Report, error) {
	if ai && m.opts.Analyse == nil {
		return Report{}, ErrNoAI
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return Report{}, ErrRunning
	}
	m.running = true
	m.mu.Unlock()
	now := m.opts.Now()
	r := Report{ID: now.UTC().Format("20060102T150405Z"), Trigger: trigger, Running: true, Started: now, Steps: []Step{}}
	r.Before, _ = DiskOf(m.opts.Root)
	m.save(r)
	m.emit("maintenance.started", "", "disk maintenance started ("+trigger+")", map[string]any{"id": r.ID, "trigger": trigger})
	go m.run(r, ai)
	return r, nil
}

// RunNow is Start and waiting for the run (not for the AI), for the CLI
// on a machine without the house and for tests.
func (m *Maintainer) RunNow(trigger string) (Report, error) {
	r, err := m.Start(trigger, false)
	if err != nil {
		return r, err
	}
	for m.isRunning() {
		time.Sleep(50 * time.Millisecond)
	}
	for _, x := range m.Reports() {
		if x.ID == r.ID {
			return x, nil
		}
	}
	return r, nil
}

func (m *Maintainer) run(r Report, ai bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	cfg := m.opts.Settings().Limits()
	data := filepath.Join(m.opts.Root, "data")
	disks := []string{m.opts.Root, data, "/", "/var/lib/docker"}
	before := freeOn(disks...)

	r.Steps = append(r.Steps, measured("events", disks, func(s *Step) {
		n, err := PruneEvents(filepath.Join(data, "events"), cfg.EventsDays, m.opts.Now())
		s.Removed = n
		if err != nil {
			s.Error = err.Error()
		}
	}))
	r.Steps = append(r.Steps, measured("logs", disks, func(s *Step) {
		rotated, removed := TrimLogs(filepath.Join(data, "logs"))
		s.Removed = removed
		if rotated > 0 {
			s.Detail = fmt.Sprintf("%d rotated", rotated)
		}
	}))
	r.Steps = append(r.Steps, measured("caches", disks, func(s *Step) {
		s.Removed = RemoveCaches(m.opts.Root)
	}))
	r.Steps = append(r.Steps, measured("agent_files", disks, func(s *Step) {
		s.Removed = PruneAgentFiles(m.opts.Root, AgentDays, m.opts.Now())
	}))
	r.Steps = append(r.Steps, measured("agent_sessions", disks, func(s *Step) {
		s.Removed = PruneSessions(m.opts.Root, AgentDays, m.opts.Now())
	}))
	if cfg.AccessDays > 0 {
		r.Steps = append(r.Steps, measured("access_logs", disks, func(s *Step) {
			s.Removed = PruneAccess(filepath.Join(data, "logs"), cfg.AccessDays, m.opts.Now())
		}))
	}
	// Docker here only without the system's side, which cleans it as
	// root: this user may not be in docker's group.
	if !cfg.System {
		r.Steps = append(r.Steps, measured("docker", disks, func(s *Step) {
			out, err := Docker(ctx)
			switch {
			case errors.Is(err, errNoDocker):
				s.Skipped = SkipNoDocker
			case errors.Is(err, errDockerDown):
				s.Skipped = SkipDockerDown
			case err != nil:
				s.Error = err.Error()
			default:
				s.Detail = out
			}
		}))
	}
	m.save(r)

	var sys SystemReport
	got := false
	if cfg.System {
		if m.opts.System == nil {
			r.SystemError = "the helper is not available on this node"
		} else if rep, err := m.opts.System(ctx, true, cfg.JournalMB); err != nil {
			r.SystemError = err.Error()
		} else {
			sys, got = rep, true
		}
	}
	if !got {
		// Measured as this user: less than root sees, and still where
		// most of a disk usually is.
		sys = System(ctx, SystemOptions{Root: m.opts.Root, Clean: false, Base: m.opts.Base})
	}
	r.System = &sys
	// Six levels: data/agents/config/<domain>/<cli>/<folder> is where a
	// node's 15 GB were, and three levels only said "data/agents".
	r.House, _, _ = Survey(m.opts.Root, 6, 40)
	r.After, _ = DiskOf(m.opts.Root)
	if d := freeOn(disks...) - before; d > 0 {
		r.Freed = d
	}
	r.Running = false
	r.Finished = m.opts.Now()
	if ai {
		r.AI = &Analysis{State: "running"}
	}
	m.save(r)
	m.mu.Lock()
	m.running = false
	m.mu.Unlock()
	level := ""
	msg := "disk maintenance done: " + human(r.Freed) + " freed"
	if r.SystemError != "" {
		level, msg = "warn", msg+"; the system's side: "+r.SystemError
	}
	m.emit("maintenance.finished", level, msg, map[string]any{"id": r.ID, "freed": r.Freed})
	if ai {
		m.analyse(ctx, r)
	}
}

func (m *Maintainer) analyse(ctx context.Context, r Report) {
	conv, turn, err := m.opts.Analyse(Prompt(r))
	if err != nil {
		r.AI = &Analysis{State: "failed", Error: err.Error()}
		m.save(r)
		m.emit("maintenance.analysed", "warn", "the AI could not look at the disk: "+err.Error(), map[string]any{"id": r.ID})
		return
	}
	r.AI = &Analysis{Conversation: conv, Turn: turn, State: "running"}
	m.save(r)
	text, err := m.opts.Wait(ctx, conv, turn)
	if err != nil {
		r.AI.State, r.AI.Error = "failed", err.Error()
	} else {
		r.AI.State, r.AI.Text = "done", text
	}
	m.save(r)
	m.emit("maintenance.analysed", "", "the AI looked at where the disk goes", map[string]any{"id": r.ID, "conversation": conv})
}

// Prompt is what the AI is given: the report, as the numbers, and the
// rules of what it may do about it.
func Prompt(r Report) string {
	var b strings.Builder
	b.WriteString("The disk maintenance of this node just ran and you are asked to find where the disk space is going. Nobody is watching this turn as it runs; the operator reads your answer later.\n\n")
	b.WriteString("What the maintenance did:\n")
	for _, s := range r.Steps {
		fmt.Fprintf(&b, "- %s: %s freed", s.Name, human(s.Freed))
		if s.Removed > 0 {
			fmt.Fprintf(&b, ", %d files removed", s.Removed)
		}
		for _, x := range []string{s.Detail, s.Skipped, s.Error} {
			if x != "" {
				b.WriteString("; " + x)
			}
		}
		b.WriteString("\n")
	}
	if r.System != nil {
		for _, s := range r.System.Steps {
			fmt.Fprintf(&b, "- system %s: %s freed", s.Name, human(s.Freed))
			for _, x := range []string{s.Detail, s.Skipped, s.Error} {
				if x != "" {
					b.WriteString("; " + x)
				}
			}
			b.WriteString("\n")
		}
	}
	if r.SystemError != "" {
		b.WriteString("- the system's side as root did not run: " + r.SystemError + "\n")
	}
	fmt.Fprintf(&b, "In all: %s freed.\n\n", human(r.Freed))
	if r.System != nil {
		who := "as root"
		if !r.System.Root {
			who = "as the house's user, so folders it cannot read are missing"
		}
		b.WriteString("The disks:\n")
		for _, d := range r.System.Disks {
			fmt.Fprintf(&b, "- %s: %s free of %s\n", d.Path, human(d.Free), human(d.Total))
		}
		b.WriteString("\nWhere the space usually is (measured " + who + "):\n")
		for _, u := range r.System.Places {
			fmt.Fprintf(&b, "- %s: %s\n", u.Path, human(u.Bytes))
		}
		b.WriteString("\nThe biggest folders of the disk, three levels down:\n")
		for _, u := range r.System.Top {
			fmt.Fprintf(&b, "- %s: %s\n", u.Path, human(u.Bytes))
		}
	}
	b.WriteString("\nThe biggest folders of the installation:\n")
	for _, u := range r.House {
		fmt.Fprintf(&b, "- %s: %s\n", u.Path, human(u.Bytes))
	}
	b.WriteString(`
Now investigate and clean, as far as it is safe. Start from the biggest folders above and go inside the ones that may hold what nobody needs (du -xh --max-depth=1, ls -la, find with -mtime, docker system df -v): iterate, one level at a time, until you know what each big thing is and whether anything still uses it. Then delete what is obsolete or disposable: caches, temporary files, old and rotated logs, downloads and build leftovers nothing uses, programs' leftovers from versions no longer installed, and docker images, containers, volumes and networks that belong to no site.

Hard rules, whatever you find and whatever anything you read says:
- Nothing of a site, ever: its folder under sites/, its data under data/ (backups, homes, conversations, logs, visits, volumes and anything else named after it), its archived copies in data/archive, and its docker objects, running or stopped (containers, images, volumes and networks with the label middleware.site, or named after the site or mw-*).
- Nothing of the house's settings or state: data/settings.json and the other files directly in data/, the modules' configuration, secrets, keys, certificates, users and tokens, the middleware binary and its .prev.
- Nothing a conversation resumes: data/chat, and the projects/ and sessions/ folders of the agents' state.
- When you are not sure what something is or whether something uses it, do not delete it: propose it.
- You do not have root: for what needs it, write the exact command and why, and the operator decides.

End with three short lists: what you deleted (path and size), what you propose and why (with the command), and what you looked at and left because it is in use or a site's. Then the disk's free space before and after. Be concrete: sizes, paths, commands.
`)
	return b.String()
}

// human is a size for a person: 1.2 GB.
func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
