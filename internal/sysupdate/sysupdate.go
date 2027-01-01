// Package sysupdate is the machine's own updates, run and followed by the
// house. Until it existed nobody in the house looked at them: Ubuntu's
// unattended upgrades ran every morning, needrestart after them restarted
// the supervisor once for every apt step (the sites are its processes,
// and a site that maps a replaced library marks it), and the operator
// learnt of it from a task cut in the middle. Now the house shows what is
// pending, what ran and who ran it, when the machine and the supervisor
// started again and why, and, when the operator hands the updates to it
// ("managed"), installs them itself on its schedule, with the
// distribution's daily run switched off, and reboots the machine when an
// update asks for it at the hour the operator chose.
//
// Whatever the setting, needrestart is told to leave the house's units
// alone (NeedrestartConf): that one is not a choice, a restart of the
// supervisor never refreshed a site's libraries.
//
// Root goes through the helper's closed operations sysupdate.run (this
// binary's own `sysupdate check|upgrade` in a unit of its own) and
// system.reboot; the supervisor never runs as root.
package sysupdate

import (
	"bufio"
	"context"
	"encoding/json"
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

// Run is one check or upgrade the house asked for.
type Run struct {
	ID       string    `json:"id"`
	Action   string    `json:"action"`  // check or upgrade
	Trigger  string    `json:"trigger"` // manual or schedule
	Security bool      `json:"security,omitempty"`
	Running  bool      `json:"running,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	OK       bool      `json:"ok"`
	Error    string    `json:"error,omitempty"`
	Output   string    `json:"output,omitempty"`
	// Upgraded is what the run installed, from the history.
	Upgraded int `json:"upgraded,omitempty"`
}

// Restart is a start of the supervisor and what most likely caused it.
type Restart struct {
	At time.Time `json:"at"`
	// Cause is boot (the machine started), house_update (the house
	// installed a release of itself), packages (an apt run had just
	// ended, or was running) or other (by hand, a crash, a restart
	// from the panel).
	Cause string `json:"cause"`
	// Origin and Packages say which apt run, for packages.
	Origin   string   `json:"origin,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

// Options wire the updates to the house.
type Options struct {
	// Root is the installation's root; its data is Root/data.
	Root     string
	Bus      *events.Bus
	Settings func() settings.SystemUpdates
	// System asks the helper for the system's side as root and waits
	// for its report. nil, or an error, and the status says so.
	System func(ctx context.Context, action string, managed, security bool) (Report, error)
	// Reboot asks the helper to reboot the machine in minutes, or to
	// call a scheduled reboot off.
	Reboot func(ctx context.Context, minutes int, cancel bool) error
	Now    func() time.Time
	// Base is the machine's root, for the scheduled reboot's file; "/"
	// but in tests.
	Base string
	// Every is how often the schedule is looked at; a minute.
	Every time.Duration
	// CheckEvery is how old the last check may be before the house looks
	// again by itself; six hours.
	CheckEvery time.Duration
}

// Keep is how many runs are kept.
const Keep = 60

// RestartDays is how far back the supervisor's starts are read.
const RestartDays = 30

// ErrRunning is a run asked for while one is under way.
var ErrRunning = errors.New("the system's updates are already being checked or installed")

// ErrNoHelper is a run on a node without the helper.
var ErrNoHelper = errors.New("the helper is not available on this node")

// Manager follows and runs the machine's updates.
type Manager struct {
	opts    Options
	mu      sync.Mutex
	running string // "", check or upgrade
	since   time.Time
	expr    string
	// asked is when the house last asked for a reboot, so the minute of
	// the reboot hour does not ask twice.
	asked time.Time
	// lastTry is when a check was last started by the schedule, so a
	// failing helper is not asked every minute; lastError is what the
	// last check the schedule started said, which is not kept as a run.
	lastTry   time.Time
	lastError string
	// seen is the managed switch as the last look found it: one turned
	// since is looked at within the minute, so the distribution's daily
	// run goes off (or on again) right after the save.
	seen    bool
	seenSet bool
}

// New builds a manager.
func New(o Options) *Manager {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Every == 0 {
		o.Every = time.Minute
	}
	if o.CheckEvery == 0 {
		o.CheckEvery = 6 * time.Hour
	}
	if o.Base == "" {
		o.Base = "/"
	}
	return &Manager{opts: o}
}

func (m *Manager) dir() string     { return filepath.Join(m.opts.Root, "data", "sysupdates") }
func (m *Manager) runsDir() string { return filepath.Join(m.dir(), "runs") }

func (m *Manager) emit(typ, level, msg string, data map[string]any) {
	if m.opts.Bus != nil {
		m.opts.Bus.Emit(events.Event{Type: typ, Actor: "sysupdate", Level: level, Message: msg, Data: data})
	}
}

// Status is the last status the system's side reported, and whether
// there is one.
func (m *Manager) Status() (Status, bool) {
	var s Status
	if err := fsx.ReadJSON(filepath.Join(m.dir(), "status.json"), &s); err != nil {
		return Status{}, false
	}
	// The reboot's file is read now: one asked for a minute ago is not
	// in a status from this morning, and one called off is not either.
	s.RebootScheduled = ScheduledReboot(m.opts.Base)
	m.markHouse(&s)
	return s, true
}

// markHouse says "house" for the history entries that ran inside one of
// the house's upgrades: the security ones are unattended-upgrade's own
// command line, which the house cannot tag.
func (m *Manager) markHouse(s *Status) {
	var windows [][2]time.Time
	for _, r := range m.Runs() {
		if r.Action == "upgrade" && !r.Finished.IsZero() {
			windows = append(windows, [2]time.Time{r.Started.Add(-time.Second), r.Finished.Add(time.Second)})
		}
	}
	for i := range s.History {
		for _, w := range windows {
			if !s.History[i].Start.Before(w[0]) && !s.History[i].Start.After(w[1]) {
				s.History[i].Origin = "house"
			}
		}
	}
}

func (m *Manager) saveStatus(s Status) {
	_ = os.MkdirAll(m.dir(), 0o755)
	_ = fsx.WriteJSON(filepath.Join(m.dir(), "status.json"), s, 0o644)
}

func (m *Manager) saveRun(r Run) {
	_ = os.MkdirAll(m.runsDir(), 0o755)
	_ = fsx.WriteJSON(filepath.Join(m.runsDir(), r.ID+".json"), r, 0o644)
	ents, _ := os.ReadDir(m.runsDir())
	var ids []string
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for len(ids) > Keep {
		_ = os.Remove(filepath.Join(m.runsDir(), ids[0]+".json"))
		ids = ids[1:]
	}
}

// Runs are the kept runs, newest first.
func (m *Manager) Runs() []Run {
	ents, _ := os.ReadDir(m.runsDir())
	out := []Run{}
	running := m.Running()
	for i := len(ents) - 1; i >= 0; i-- {
		var r Run
		if !strings.HasSuffix(ents[i].Name(), ".json") || fsx.ReadJSON(filepath.Join(m.runsDir(), ents[i].Name()), &r) != nil {
			continue
		}
		// A run this process did not see end was cut by a restart; the
		// apt under it, in a unit of its own, may well have finished.
		if r.Running && running == "" {
			r.Running = false
			r.Error = strings.TrimSpace(r.Error + " the house restarted before the report came back; the history says what apt did")
		}
		out = append(out, r)
	}
	return out
}

// kept is a run worth a record: every upgrade and the checks the
// operator asked for. The schedule's checks, four a day, would push the
// upgrades out of the list; the status says when the last one was.
func (r Run) kept() bool { return r.Action == "upgrade" || r.Trigger == "manual" }

// CheckError is what the last scheduled check said when it failed, ""
// when it did not.
func (m *Manager) CheckError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastError
}

// Running is what runs now: "", check or upgrade.
func (m *Manager) Running() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Next is when the house installs the updates next, zero when it does
// not by itself.
func (m *Manager) Next() time.Time {
	expr := m.opts.Settings().Cron()
	if expr == "" {
		return time.Time{}
	}
	s, err := cron.Parse(expr)
	if err != nil {
		return time.Time{}
	}
	return s.Next(m.base(expr))
}

// base is what the next scheduled upgrade is counted from: the last
// scheduled one, or when this schedule was first seen, so a schedule
// switched on at 15:00 for 05:00 waits for 05:00.
func (m *Manager) base(expr string) time.Time {
	m.mu.Lock()
	if m.expr != expr {
		m.expr, m.since = expr, m.opts.Now()
	}
	since := m.since
	m.mu.Unlock()
	for _, r := range m.Runs() {
		if r.Action == "upgrade" && r.Trigger == "schedule" {
			return r.Started
		}
	}
	return since
}

// Run looks at the schedule every minute until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.opts.Every)
	defer t.Stop()
	for {
		m.tick()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tick is one look: a check when the last is old (or the setting and the
// machine disagree about who installs), the scheduled upgrade, and the
// reboot at its hour.
func (m *Manager) tick() {
	if m.opts.System == nil || m.Running() != "" {
		return
	}
	cfg := m.opts.Settings().Limits()
	now := m.opts.Now()
	if next := m.Next(); !next.IsZero() && !now.Before(next) {
		if _, err := m.Start("upgrade", "schedule", cfg.Security); err != nil && !errors.Is(err, ErrRunning) {
			m.emit("sysupdate.failed", "warn", err.Error(), nil)
		}
		return
	}
	st, have := m.Status()
	stale := !have || now.Sub(st.Checked) >= m.opts.CheckEvery
	disagree := have && st.Supported && st.Root && st.Managed != cfg.Managed
	turned := m.seenSet && m.seen != cfg.Managed
	m.seen, m.seenSet = cfg.Managed, true
	if turned || ((stale || disagree) && now.Sub(m.lastTry) >= 10*time.Minute) {
		m.lastTry = now
		_, _ = m.Start("check", "schedule", false)
		return
	}
	if cfg.Reboot && have && st.RebootRequired && st.RebootScheduled.IsZero() && m.opts.Reboot != nil &&
		now.Format("15:04") == cfg.RebootAt && now.Sub(m.asked) > 30*time.Minute && st.Booted.Before(st.RebootSince.Add(time.Second)) {
		m.asked = now
		if err := m.RebootIn(1, "schedule"); err != nil {
			m.emit("sysupdate.reboot_failed", "warn", "the machine could not be rebooted: "+err.Error(), nil)
		}
	}
}

// Start begins a check or an upgrade and returns its first record; the
// rest happens in the background and is read with Runs and Status.
func (m *Manager) Start(action, trigger string, security bool) (Run, error) {
	if action != "check" && action != "upgrade" {
		return Run{}, fmt.Errorf("unknown action %q", action)
	}
	if m.opts.System == nil {
		return Run{}, ErrNoHelper
	}
	m.mu.Lock()
	if m.running != "" {
		m.mu.Unlock()
		return Run{}, ErrRunning
	}
	m.running = action
	m.mu.Unlock()
	now := m.opts.Now()
	id := now.UTC().Format("20060102T150405.000Z")
	for n := 2; fsx.Exists(filepath.Join(m.runsDir(), id+".json")); n++ {
		id = now.UTC().Format("20060102T150405.000Z") + fmt.Sprintf("-%d", n)
	}
	r := Run{ID: id, Action: action, Trigger: trigger, Security: security && action == "upgrade", Running: true, Started: now}
	if r.kept() {
		m.saveRun(r)
	}
	if action == "upgrade" {
		what := "every update"
		if r.Security {
			what = "the security updates"
		}
		m.emit("sysupdate.started", "", "installing "+what+" of the system ("+trigger+")", map[string]any{"id": r.ID, "trigger": trigger})
	}
	go m.run(r)
	return r, nil
}

// Wait is Start and waiting for the run, for the CLI and tests.
func (m *Manager) Wait(action, trigger string, security bool) (Run, error) {
	r, err := m.Start(action, trigger, security)
	if err != nil {
		return r, err
	}
	for m.Running() != "" {
		time.Sleep(20 * time.Millisecond)
	}
	for _, x := range m.Runs() {
		if x.ID == r.ID {
			return x, nil
		}
	}
	return r, nil
}

func (m *Manager) run(r Run) {
	defer func() {
		m.mu.Lock()
		m.running = ""
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	cfg := m.opts.Settings().Limits()
	rep, err := m.opts.System(ctx, r.Action, cfg.Managed, r.Security)
	r.Running = false
	r.Finished = m.opts.Now()
	if err != nil {
		r.Error = err.Error()
		if !r.kept() {
			// The check the schedule starts every few hours, on a node
			// without the helper, is not an alarm every few hours.
			m.mu.Lock()
			m.lastError = r.Error
			m.mu.Unlock()
			return
		}
		m.saveRun(r)
		m.emit("sysupdate.failed", "warn", r.Action+" of the system's updates: "+err.Error(), map[string]any{"id": r.ID})
		return
	}
	m.mu.Lock()
	m.lastError = ""
	m.mu.Unlock()
	r.OK, r.Error, r.Output = rep.OK, rep.Error, rep.Output
	if r.Action == "check" && rep.Status.RefreshError != "" {
		r.Error = rep.Status.RefreshError
	}
	prev, had := m.Status()
	m.saveStatus(rep.Status)
	if !r.kept() {
		// Said only when something changed: four a day that say the same
		// are noise in the events.
		if !had || len(prev.Pending) != len(rep.Status.Pending) || prev.RebootRequired != rep.Status.RebootRequired {
			m.emitChecked(rep.Status)
		}
		return
	}
	if r.Action == "upgrade" {
		for _, e := range rep.Status.History {
			if !e.Start.Before(r.Started.Add(-time.Second)) {
				r.Upgraded += len(e.Upgraded) + len(e.Installed)
			}
		}
	}
	m.saveRun(r)
	st := rep.Status
	switch r.Action {
	case "check":
		m.emitChecked(st)
	case "upgrade":
		level, msg := "", fmt.Sprintf("%d packages of the system updated", r.Upgraded)
		if !r.OK {
			level, msg = "error", "the system's update failed: "+r.Error
		} else if st.RebootRequired {
			level, msg = "warn", msg+"; the machine waits for a reboot"
		}
		m.emit("sysupdate.finished", level, msg, map[string]any{"id": r.ID, "upgraded": r.Upgraded, "reboot": st.RebootRequired})
	}
}

func (m *Manager) emitChecked(st Status) {
	sec := 0
	for _, p := range st.Pending {
		if p.Security {
			sec++
		}
	}
	m.emit("sysupdate.checked", "", fmt.Sprintf("%d updates of the system pending (%d security)", len(st.Pending), sec), map[string]any{"pending": len(st.Pending), "security": sec, "reboot": st.RebootRequired})
}

// RebootIn asks the helper to reboot the machine in minutes.
func (m *Manager) RebootIn(minutes int, trigger string) error {
	if m.opts.Reboot == nil {
		return ErrNoHelper
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.opts.Reboot(ctx, minutes, false); err != nil {
		return err
	}
	m.emit("sysupdate.reboot", "warn", fmt.Sprintf("the machine reboots in %d min (%s)", minutes, trigger), map[string]any{"minutes": minutes, "trigger": trigger})
	return nil
}

// CancelReboot calls a scheduled reboot off.
func (m *Manager) CancelReboot() error {
	if m.opts.Reboot == nil {
		return ErrNoHelper
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.opts.Reboot(ctx, 0, true); err != nil {
		return err
	}
	m.emit("sysupdate.reboot_cancelled", "", "the machine's reboot was called off", nil)
	return nil
}

// Restarts are the supervisor's starts of the last RestartDays days,
// newest first, each with its most likely cause: the events journal has
// every start (middleware.started) and every release of the house it
// installed (update.installed); the machine's boots and apt's history are
// in the status.
func (m *Manager) Restarts() []Restart {
	since := m.opts.Now().AddDate(0, 0, -RestartDays)
	starts, updates := m.journal(since)
	st, _ := m.Status()
	out := []Restart{}
	for _, at := range starts {
		r := Restart{At: at, Cause: "other"}
		switch {
		case near(at, st.Boots, 5*time.Minute) || (!st.Booted.IsZero() && at.Sub(st.Booted) >= 0 && at.Sub(st.Booted) < 5*time.Minute):
			r.Cause = "boot"
		case near(at, updates, 3*time.Minute):
			r.Cause = "house_update"
		default:
			// The apt run that started last before this start, if it was
			// still running or had ended at most two minutes before: on
			// the morning of five restarts each came seconds after a step.
			var best *Entry
			for i, e := range st.History {
				end := e.End
				if end.IsZero() {
					end = e.Start.Add(10 * time.Minute)
				}
				if !at.Before(e.Start.Add(-time.Second)) && !at.After(end.Add(2*time.Minute)) && (best == nil || e.Start.After(best.Start)) {
					best = &st.History[i]
				}
			}
			if best != nil {
				r.Cause, r.Origin = "packages", best.Origin
				for _, p := range append(append([]Package{}, best.Upgraded...), best.Installed...) {
					if len(r.Packages) == 5 {
						break
					}
					r.Packages = append(r.Packages, p.Name)
				}
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// near says whether one of times is at most d before at.
func near(at time.Time, times []time.Time, d time.Duration) bool {
	for _, t := range times {
		if diff := at.Sub(t); diff >= 0 && diff < d {
			return true
		}
	}
	return false
}

// journal reads the days since since of the events journal for the
// supervisor's starts and the house's own updates.
func (m *Manager) journal(since time.Time) (starts, updates []time.Time) {
	dir := filepath.Join(m.opts.Root, "data", "events")
	ents, _ := os.ReadDir(dir)
	first := since.UTC().Format("2006-01-02")
	for _, e := range ents {
		day, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok || day < first {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Bytes()
			isStart := strings.Contains(string(line), `"middleware.started"`)
			isUpdate := strings.Contains(string(line), `"update.installed"`)
			if !isStart && !isUpdate {
				continue
			}
			var ev events.Event
			if json.Unmarshal(line, &ev) != nil || ev.Time.Before(since) {
				continue
			}
			switch ev.Type {
			case "middleware.started":
				starts = append(starts, ev.Time)
			case "update.installed":
				updates = append(updates, ev.Time)
			}
		}
		f.Close()
	}
	return starts, updates
}
