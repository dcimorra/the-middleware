package sysupdate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/settings"
)

type fakeSystem struct {
	mu      sync.Mutex
	calls   []string
	reboots []string
	status  Status
	err     error
	now     func() time.Time
}

func (f *fakeSystem) system(_ context.Context, action string, managed, security bool) (Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := action
	if managed {
		line += " managed"
	}
	if security {
		line += " security"
	}
	f.calls = append(f.calls, line)
	if f.err != nil {
		return Report{}, f.err
	}
	st := f.status
	st.Managed = managed
	if f.now != nil {
		st.Checked = f.now()
	}
	return Report{Action: action, OK: true, Status: st}, nil
}

func (f *fakeSystem) reboot(_ context.Context, minutes int, cancel bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cancel {
		f.reboots = append(f.reboots, "cancel")
	} else {
		f.reboots = append(f.reboots, "in "+time.Duration(minutes*int(time.Minute)).String())
	}
	return nil
}

func (f *fakeSystem) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func testManager(t *testing.T, cfg *settings.SystemUpdates) (*Manager, *fakeSystem, *clock) {
	t.Helper()
	root := t.TempDir()
	fs := &fakeSystem{status: Status{Supported: true, Root: true, Pending: []Package{}, History: []Entry{}}}
	c := &clock{t: time.Date(2027, 1, 1, 4, 0, 0, 0, time.Local)}
	fs.now = c.now
	m := New(Options{Root: root, Bus: events.New(""), Settings: func() settings.SystemUpdates { return *cfg }, System: fs.system, Reboot: fs.reboot, Now: c.now, Base: t.TempDir()})
	return m, fs, c
}

func waitIdle(t *testing.T, m *Manager) {
	t.Helper()
	for i := 0; i < 500 && m.Running() != ""; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if m.Running() != "" {
		t.Fatal("the run did not end")
	}
}

// Not handed the updates, the house only looks: a check at once, the next
// six hours later, never an upgrade. Handed them, it installs at its hour
// and the check says the daily run is off.
func TestTheHouseLooksAlwaysAndInstallsOnlyWhenHandedTheUpdates(t *testing.T) {
	cfg := settings.SystemUpdates{}
	m, fs, c := testManager(t, &cfg)
	m.tick()
	waitIdle(t, m)
	if l := fs.lines(); len(l) != 1 || l[0] != "check" {
		t.Fatalf("%v", l)
	}
	if len(m.Runs()) != 0 {
		t.Fatalf("a scheduled check was kept as a run: %+v", m.Runs())
	}
	c.set(c.now().Add(5 * time.Hour))
	m.tick()
	waitIdle(t, m)
	if l := fs.lines(); len(l) != 1 {
		t.Fatalf("looked again before six hours: %v", l)
	}
	c.set(c.now().Add(time.Hour))
	m.tick()
	waitIdle(t, m)
	if l := fs.lines(); len(l) != 2 {
		t.Fatalf("did not look again after six hours: %v", l)
	}
	if !m.Next().IsZero() {
		t.Fatal("an install is scheduled for a house not handed the updates")
	}

	cfg = settings.SystemUpdates{Managed: true, At: "05:00"}
	c.set(c.now().Add(time.Minute))
	m.tick() // the setting and the machine disagree: look again, with managed
	waitIdle(t, m)
	if l := fs.lines(); l[len(l)-1] != "check managed" {
		t.Fatalf("%v", l)
	}
	if n := m.Next(); n.Hour() != 5 || n.Day() != 2 {
		t.Fatalf("next %v", n)
	}
	c.set(time.Date(2027, 1, 2, 5, 0, 30, 0, time.Local))
	m.tick()
	waitIdle(t, m)
	if l := fs.lines(); l[len(l)-1] != "upgrade managed" {
		t.Fatalf("%v", l)
	}
	if n := m.Next(); n.Day() != 3 {
		t.Fatalf("next after today's: %v", n)
	}
	runs := m.Runs()
	if len(runs) != 1 || runs[0].Action != "upgrade" || runs[0].Trigger != "schedule" || !runs[0].OK {
		t.Fatalf("%+v", runs)
	}
}

// The reboot waits for its hour, once, and only when the machine asks
// for one and none is scheduled.
func TestTheRebootWaitsForItsHourAndIsAskedOnce(t *testing.T) {
	cfg := settings.SystemUpdates{Reboot: true, RebootAt: "05:30"}
	m, fs, c := testManager(t, &cfg)
	fs.status.Checked = c.now()
	fs.status.Booted = c.now().Add(-48 * time.Hour)
	fs.status.RebootRequired = true
	fs.status.RebootSince = c.now().Add(-time.Hour)
	m.tick()
	waitIdle(t, m)
	for _, at := range []string{"05:29", "05:30", "05:30", "05:31"} {
		hh, _ := time.Parse("15:04", at)
		c.set(time.Date(2027, 1, 1, hh.Hour(), hh.Minute(), 10, 0, time.Local))
		m.tick()
	}
	if len(fs.reboots) != 1 || fs.reboots[0] != "in 1m0s" {
		t.Fatalf("%v", fs.reboots)
	}

	cfg.Reboot = false
	c.set(time.Date(2027, 1, 2, 5, 30, 0, 0, time.Local))
	m.tick()
	waitIdle(t, m)
	if len(fs.reboots) != 1 {
		t.Fatalf("rebooted with the switch off: %v", fs.reboots)
	}
}

// The supervisor's starts are told apart: the machine's boot, a release
// of the house, an apt run of the morning (with its packages), anything
// else.
func TestTheSupervisorsStartsSayWhatCausedThem(t *testing.T) {
	cfg := settings.SystemUpdates{}
	m, _, c := testManager(t, &cfg)
	c.set(time.Date(2027, 1, 1, 8, 0, 0, 0, time.Local))
	boot := time.Date(2026, 12, 24, 6, 33, 40, 0, time.Local)
	st := Status{Supported: true, Checked: c.now(), Booted: boot, Boots: []time.Time{boot}, History: ParseHistory(strings.NewReader(historyLog))}
	m.saveStatus(st)
	ev := []events.Event{
		{Time: boot.Add(30 * time.Second), Type: "middleware.started"},
		{Time: time.Date(2026, 12, 25, 8, 10, 0, 0, time.Local), Type: "update.installed"},
		{Time: time.Date(2026, 12, 25, 8, 11, 0, 0, time.Local), Type: "middleware.started"},
		{Time: time.Date(2026, 12, 30, 6, 4, 3, 0, time.Local), Type: "middleware.started"},
		{Time: time.Date(2026, 12, 30, 6, 4, 20, 0, time.Local), Type: "middleware.started"},
		{Time: time.Date(2026, 12, 31, 18, 0, 0, 0, time.Local), Type: "middleware.started"},
		{Time: time.Date(2026, 11, 1, 18, 0, 0, 0, time.Local), Type: "middleware.started"},
	}
	dir := filepath.Join(m.opts.Root, "data", "events")
	os.MkdirAll(dir, 0o755)
	for _, e := range ev {
		f, _ := os.OpenFile(filepath.Join(dir, e.Time.UTC().Format("2006-01-02")+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		b, _ := json.Marshal(e)
		f.Write(append(b, '\n'))
		f.Close()
	}
	got := m.Restarts()
	want := []string{"other", "packages", "packages", "house_update", "boot"}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, w := range want {
		if got[i].Cause != w {
			t.Errorf("%d (%v): %s, want %s", i, got[i].At, got[i].Cause, w)
		}
	}
	if got[1].Origin != "unattended" || got[1].Packages[0] != "sudo" || got[2].Packages[0] != "cryptsetup" {
		t.Fatalf("packages: %+v %+v", got[1], got[2])
	}
}

// A run asked for by hand is kept, its failure said; a second one while
// one runs is refused; a check the schedule starts on a node without the
// helper is no alarm.
func TestRunsByHandAreKeptAndOneRunsAtATime(t *testing.T) {
	cfg := settings.SystemUpdates{}
	m, fs, c := testManager(t, &cfg)
	block := make(chan struct{})
	slow := m.opts.System
	m.opts.System = func(ctx context.Context, a string, managed, sec bool) (Report, error) {
		<-block
		return slow(ctx, a, managed, sec)
	}
	if _, err := m.Start("upgrade", "manual", true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start("check", "manual", false); !errors.Is(err, ErrRunning) {
		t.Fatalf("%v", err)
	}
	close(block)
	waitIdle(t, m)
	if l := fs.lines(); len(l) != 1 || l[0] != "upgrade security" {
		t.Fatalf("%v", l)
	}

	m.opts.System = slow
	fs.err = errors.New("the helper is not running on this node")
	sub, cancel := m.opts.Bus.Subscribe()
	defer cancel()
	c.set(c.now().Add(7 * time.Hour))
	m.tick()
	waitIdle(t, m)
	if m.CheckError() == "" {
		t.Fatal("the failed scheduled check was not said")
	}
	select {
	case e := <-sub:
		t.Fatalf("a scheduled check on a node without the helper emitted %s", e.Type)
	default:
	}
	if _, err := m.Wait("check", "manual", false); err != nil {
		t.Fatal(err)
	}
	runs := m.Runs()
	if len(runs) != 2 || runs[0].Action != "check" || runs[0].OK || runs[0].Error == "" {
		t.Fatalf("%+v", runs)
	}
}
