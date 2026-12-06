package maintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/settings"
)

func write(t *testing.T, path string, size int, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		os.Chtimes(path, mod, mod)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The events journal kept a file a day forever; the maintenance keeps the
// days asked for and nothing that is not a day of it.
func TestOldDaysOfTheEventsJournalGo(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, n := range []string{"2026-01-01.jsonl", "2026-09-06.jsonl", "2026-09-07.jsonl", "2026-12-06.jsonl", "notes.txt", "2026-01-01.jsonl.bak"} {
		write(t, filepath.Join(dir, n), 10, time.Time{})
	}
	n, err := PruneEvents(dir, 90, now)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, %v; want 2", n, err)
	}
	for name, want := range map[string]bool{"2026-01-01.jsonl": false, "2026-09-06.jsonl": false, "2026-09-07.jsonl": true, "2026-12-06.jsonl": true, "notes.txt": true, "2026-01-01.jsonl.bak": true} {
		if exists(filepath.Join(dir, name)) != want {
			t.Errorf("%s: kept=%v, want %v", name, !want, want)
		}
	}
	if n, err := PruneEvents(filepath.Join(dir, "none"), 90, now); n != 0 || err != nil {
		t.Fatalf("a node without a journal: %d %v", n, err)
	}
}

// Logs over the limit are rotated now, copies beyond the kept number go,
// and the access log, held by the recorder through a buffer, is left to it.
func TestLogsAreTrimmedAndTheAccessLogIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	site := filepath.Join(dir, "shop.example")
	write(t, filepath.Join(site, "site.log"), 11<<20, time.Time{})
	write(t, filepath.Join(site, "access.log"), 11<<20, time.Time{})
	write(t, filepath.Join(site, "site.log.3"), 10, time.Time{})
	write(t, filepath.Join(site, "site.log.7"), 10, time.Time{})
	rotated, removed := TrimLogs(dir)
	if rotated != 1 || removed != 1 {
		t.Fatalf("rotated %d removed %d, want 1 and 1", rotated, removed)
	}
	if fi, _ := os.Stat(filepath.Join(site, "access.log")); fi.Size() != 11<<20 {
		t.Fatal("the access log was touched")
	}
	if fi, _ := os.Stat(filepath.Join(site, "site.log")); fi.Size() != 0 {
		t.Fatal("the big log was not rotated")
	}
	if exists(filepath.Join(site, "site.log.7")) || !exists(filepath.Join(site, "site.log.3")) {
		t.Fatal("the wrong copies went")
	}
}

// Access archives are kept unless the operator chose days, and then only
// the archives older go; the live log never.
func TestAccessArchivesGoOnlyWhenTheOperatorSaysSo(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.AddDate(0, 0, -100)
	site := filepath.Join(dir, "shop.example")
	write(t, filepath.Join(site, "access.log"), 10, old)
	write(t, filepath.Join(site, "access.log.2026-W10.gz"), 10, old)
	write(t, filepath.Join(site, "access.log.2026-W10.2.gz"), 10, old)
	write(t, filepath.Join(site, "access.log.2026-W48.gz"), 10, now)
	write(t, filepath.Join(site, "other.gz"), 10, old)
	if n := PruneAccess(dir, 0, now); n != 0 {
		t.Fatalf("0 days removed %d", n)
	}
	if n := PruneAccess(dir, 30, now); n != 2 {
		t.Fatalf("removed %d, want 2", n)
	}
	for name, want := range map[string]bool{"access.log": true, "access.log.2026-W10.gz": false, "access.log.2026-W10.2.gz": false, "access.log.2026-W48.gz": true, "other.gz": true} {
		if exists(filepath.Join(site, name)) != want {
			t.Errorf("%s: want kept=%v", name, want)
		}
	}
}

type ran struct {
	mu    sync.Mutex
	lines []string
}

func (r *ran) run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	switch name {
	case "journalctl":
		return "Vacuuming done, freed 1.0G of archived journals from /var/log/journal.\n", nil
	case "apt-get":
		return "", nil
	case "snap":
		if len(args) > 0 && args[0] == "list" {
			return "Name  Version  Rev  Tracking  Publisher  Notes\ncore  16  100  latest/stable  canonical  core,disabled\ncore  16  101  latest/stable  canonical  core\nlxd  5  20  latest/stable  canonical  disabled\n", nil
		}
		return "", nil
	case "docker":
		return "Total reclaimed space: 0B\n", nil
	}
	return "", errMissing
}

// The system's side cleans its closed list under the base it is given:
// the journal by journalctl, the packages by the manager there is, old
// rotated logs but not the live ones nor the journal's files nor what a
// link points at, old core dumps; and it measures where the space is.
func TestTheSystemSideCleansItsListAndMeasures(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	old := now.AddDate(0, 0, -30)
	at := func(p string) string { return filepath.Join(base, p) }
	write(t, at("var/log/syslog"), 10, old)
	write(t, at("var/log/syslog.1"), 10, old)
	write(t, at("var/log/syslog.2.gz"), 10, old)
	write(t, at("var/log/auth.log-20261101"), 10, old)
	write(t, at("var/log/kern.log.1"), 10, now)
	write(t, at("var/log/journal/abc/system@x.journal.1"), 10, old)
	write(t, at("var/lib/systemd/coredump/core.x.1"), 10, old)
	write(t, at("var/lib/systemd/coredump/core.y.2"), 10, now)
	write(t, at("var/lib/docker/overlay2/big"), 3<<20, time.Time{})
	write(t, at("root/.npm/_cacache/x"), 10, now)
	write(t, at("home/ubuntu/.cache/pip/y"), 10, now)
	write(t, at("home/ubuntu/.cache/ms-playwright/z"), 10, now)
	write(t, at("home/ubuntu/notes.txt"), 10, old)
	secret := filepath.Join(t.TempDir(), "secret.1")
	write(t, secret, 10, old)
	os.Symlink(secret, at("var/log/link.1"))

	r := &ran{}
	rep := System(context.Background(), SystemOptions{Base: base, Clean: true, JournalMB: 300, Run: r.run, Root: at("srv/middleware")})
	joined := strings.Join(r.lines, "\n")
	for _, want := range []string{"journalctl --vacuum-size=300M", "apt-get clean", "apt-get -y --purge autoremove", "snap remove core --revision=100", "snap remove lxd --revision=20", "docker image prune --force", "docker builder prune --force --filter until=168h"} {
		if !strings.Contains(joined, want) {
			t.Errorf("%q was not run:\n%s", want, joined)
		}
	}
	for path, want := range map[string]bool{
		"var/log/syslog": true, "var/log/syslog.1": false, "var/log/syslog.2.gz": false, "var/log/auth.log-20261101": false,
		"var/log/kern.log.1": true, "var/log/journal/abc/system@x.journal.1": true,
		"var/lib/systemd/coredump/core.x.1": false, "var/lib/systemd/coredump/core.y.2": true,
	} {
		if exists(at(path)) != want {
			t.Errorf("%s: want kept=%v", path, want)
		}
	}
	if !exists(secret) {
		t.Fatal("a link in /var/log made it remove what it points at")
	}
	steps := map[string]Step{}
	for _, s := range rep.Steps {
		steps[s.Name] = s
	}
	if strings.Contains(joined, "revision=101") {
		t.Fatal("the snap revision in use was removed")
	}
	for path, want := range map[string]bool{"root/.npm/_cacache": false, "home/ubuntu/.cache/pip": false, "home/ubuntu/.cache/ms-playwright/z": true, "home/ubuntu/notes.txt": true} {
		if exists(at(path)) != want {
			t.Errorf("%s: want kept=%v", path, want)
		}
	}
	if steps["system_logs"].Removed != 3 || steps["core_dumps"].Removed != 1 || !strings.Contains(steps["journal"].Detail, "freed 1.0G") || steps["packages"].Detail != "apt-get clean; apt-get autoremove --purge" || steps["snaps"].Removed != 2 || steps["user_caches"].Removed != 2 {
		t.Fatalf("steps: %+v", rep.Steps)
	}
	if len(rep.Top) == 0 || !strings.HasSuffix(rep.Top[0].Path, "var") || rep.Top[0].Bytes < 3<<20 {
		t.Fatalf("the biggest folder is not var: %+v", rep.Top)
	}
	found := false
	for _, u := range rep.Places {
		if u.Path == at("var/lib/docker") && u.Bytes >= 3<<20 {
			found = true
		}
	}
	if !found {
		t.Fatalf("docker's folder is not measured: %+v", rep.Places)
	}
	if rep.Finished.IsZero() || len(rep.Disks) == 0 {
		t.Fatalf("report: %+v", rep)
	}

	// Without Clean it only measures.
	r2 := &ran{}
	write(t, at("var/log/syslog.3"), 10, old)
	System(context.Background(), SystemOptions{Base: base, Run: r2.run})
	if len(r2.lines) != 0 || !exists(at("var/log/syslog.3")) {
		t.Fatalf("a survey cleaned: %v", r2.lines)
	}
}

var clockMu sync.Mutex

// locked changes what the maintainer's settings and clock read.
func locked(f func()) { clockMu.Lock(); defer clockMu.Unlock(); f() }

func newMaintainer(t *testing.T, cfg *settings.Maintenance, now *time.Time) (*Maintainer, string) {
	root := t.TempDir()
	base := t.TempDir()
	mu := &clockMu
	m := New(Options{
		Root: root, Base: base,
		Settings: func() settings.Maintenance { mu.Lock(); defer mu.Unlock(); return *cfg },
		Now:      func() time.Time { mu.Lock(); defer mu.Unlock(); return *now },
	})
	return m, root
}

func waitIdle(t *testing.T, m *Maintainer) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); m.Running(); {
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A run by hand cleans the house's side, measures, keeps its report, and
// refuses a second one while it runs; with the system asked for and no
// helper it says so and still measures as this user.
func TestARunCleansMeasuresAndKeepsItsReport(t *testing.T) {
	now := time.Now()
	cfg := settings.Maintenance{System: true}
	m, root := newMaintainer(t, &cfg, &now)
	write(t, filepath.Join(root, "data", "events", "2020-01-01.jsonl"), 1<<20, time.Time{})
	write(t, filepath.Join(root, "data", "events", now.UTC().Format("2006-01-02")+".jsonl"), 10, time.Time{})
	write(t, filepath.Join(root, "sites", "big.example", "blob"), 2<<20, time.Time{})
	write(t, filepath.Join(root, "modules", "node", ".npm", "_cacache", "x"), 10, time.Time{})
	write(t, filepath.Join(root, "modules", "node", "lib", "node_modules", "cli", "package.json"), 10, time.Time{})
	write(t, filepath.Join(root, "data", "audit", ".npm", "y"), 10, time.Time{})

	r, err := m.Start("manual", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start("manual", false); !errors.Is(err, ErrRunning) && m.Running() {
		t.Fatalf("a second run while one runs: %v", err)
	}
	waitIdle(t, m)
	reps := m.Reports()
	if len(reps) != 1 || reps[0].ID != r.ID || reps[0].Running {
		t.Fatalf("reports: %+v", reps)
	}
	got := reps[0]
	if exists(filepath.Join(root, "data", "events", "2020-01-01.jsonl")) {
		t.Fatal("the old day of the journal is still there")
	}
	if exists(filepath.Join(root, "modules", "node", ".npm")) || exists(filepath.Join(root, "data", "audit", ".npm")) {
		t.Fatal("npm's caches are still there")
	}
	if !exists(filepath.Join(root, "modules", "node", "lib", "node_modules", "cli", "package.json")) {
		t.Fatal("the installed CLI went with the cache")
	}
	if got.Steps[0].Name != "events" || got.Steps[0].Removed != 1 {
		t.Fatalf("steps: %+v", got.Steps)
	}
	for _, s := range got.Steps {
		if s.Name == "docker" {
			t.Fatal("docker was cleaned by the house with the system's side asked for")
		}
	}
	if !strings.Contains(got.SystemError, "helper") || got.System == nil {
		t.Fatalf("no helper must be said, and the disk still measured: %+v", got)
	}
	if len(got.House) == 0 || !strings.Contains(got.House[0].Path, "sites") && !strings.Contains(got.House[0].Path, "big.example") {
		t.Fatalf("the installation's biggest folder: %+v", got.House)
	}
	if !strings.Contains(Prompt(got), "big.example") {
		t.Fatal("the prompt does not carry the folders")
	}
}

// The schedule runs once at its time, not when it is switched on, and a
// node that was off at that time runs when it comes back.
func TestTheScheduleRunsAtItsTimeOnce(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, loc)
	cfg := settings.Maintenance{Every: "daily", At: "04:00"}
	m, _ := newMaintainer(t, &cfg, &now)
	if next := m.Next(); !next.Equal(time.Date(2026, 12, 7, 4, 0, 0, 0, loc)) {
		t.Fatalf("next: %v", next)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.opts.Every = 10 * time.Millisecond
	go m.Run(ctx)
	time.Sleep(50 * time.Millisecond)
	if len(m.Reports()) != 0 {
		t.Fatal("it ran when the schedule was switched on")
	}
	locked(func() { now = time.Date(2026, 12, 7, 4, 0, 30, 0, loc) })
	deadline := time.Now().Add(20 * time.Second)
	for len(m.Reports()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("it did not run at 04:00")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitIdle(t, m)
	time.Sleep(50 * time.Millisecond)
	if n := len(m.Reports()); n != 1 {
		t.Fatalf("%d runs at 04:00, want one", n)
	}
	if r := m.Reports()[0]; r.Trigger != "schedule" {
		t.Fatalf("trigger %q", r.Trigger)
	}
	if next := m.Next(); !next.Equal(time.Date(2026, 12, 8, 4, 0, 0, 0, loc)) {
		t.Fatalf("next after the run: %v", next)
	}
	// Off: nothing next.
	locked(func() { cfg.Every = "" })
	if !m.Next().IsZero() {
		t.Fatal("a schedule switched off still has a next run")
	}
}

// With the AI asked for, the report goes to it and its answer is kept with
// the report; without an AI on the node the run is refused, not run
// without what was asked.
func TestTheAIGetsTheReportAndItsAnswerIsKept(t *testing.T) {
	now := time.Now()
	cfg := settings.Maintenance{}
	m, _ := newMaintainer(t, &cfg, &now)
	if _, err := m.Start("manual", true); !errors.Is(err, ErrNoAI) {
		t.Fatalf("no AI: %v", err)
	}
	var prompt string
	m.opts.Analyse = func(p string) (string, string, error) { prompt = p; return "middleware#abc", "t1", nil }
	m.opts.Wait = func(context.Context, string, string) (string, error) { return "Docker holds 9 GB.", nil }
	if _, err := m.Start("manual", true); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		r := m.Reports()[0]
		if r.AI != nil && r.AI.State == "done" {
			if r.AI.Text != "Docker holds 9 GB." || r.AI.Conversation != "middleware#abc" {
				t.Fatalf("analysis: %+v", r.AI)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no analysis: %+v", r.AI)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{"where the disk space is going", "investigate and clean", "Nothing of a site, ever", "label middleware.site", "data/settings.json", "projects/ and sessions/", "events:"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
}

// An agent's scratch folders lose their old files, never the sessions a
// conversation resumes; the sites' homes lose their download caches,
// never what else is in .cache.
func TestAgentScratchGoesAndSessionsStay(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.AddDate(0, 0, -30)
	cfg := filepath.Join(root, "data", "agents", "config", "shop.example", "claude")
	write(t, filepath.Join(cfg, "file-history", "s1", "a.ts"), 10, old)
	write(t, filepath.Join(cfg, "file-history", "s2", "b.ts"), 10, now)
	write(t, filepath.Join(cfg, "debug", "s1.txt"), 10, old)
	write(t, filepath.Join(cfg, "projects", "p", "s1.jsonl"), 10, old)
	write(t, filepath.Join(cfg, "settings.json"), 10, old)
	codex := filepath.Join(root, "data", "agents", "config", "shop.example", "codex")
	write(t, filepath.Join(codex, "log", "codex-tui.log"), 10, old)
	write(t, filepath.Join(codex, "sessions", "2026", "r.jsonl"), 10, old)
	home := filepath.Join(root, "data", "homes", "shop.example")
	write(t, filepath.Join(home, ".npm", "_cacache", "x"), 10, now)
	write(t, filepath.Join(home, ".cache", "pip", "y"), 10, now)
	write(t, filepath.Join(home, ".cache", "ms-playwright", "chrome"), 10, old)
	write(t, filepath.Join(home, ".npmrc"), 10, old)
	if n := PruneAgentFiles(root, 14, now); n != 5 {
		t.Fatalf("removed %d, want 5", n)
	}
	for path, want := range map[string]bool{
		filepath.Join(cfg, "file-history", "s1", "a.ts"):         false,
		filepath.Join(cfg, "file-history", "s2", "b.ts"):         true,
		filepath.Join(cfg, "debug", "s1.txt"):                    false,
		filepath.Join(cfg, "projects", "p", "s1.jsonl"):          true,
		filepath.Join(cfg, "settings.json"):                      true,
		filepath.Join(codex, "log", "codex-tui.log"):             false,
		filepath.Join(codex, "sessions", "2026", "r.jsonl"):      true,
		filepath.Join(home, ".npm", "_cacache"):                  false,
		filepath.Join(home, ".cache", "pip"):                     false,
		filepath.Join(home, ".cache", "ms-playwright", "chrome"): true,
		filepath.Join(home, ".npmrc"):                            true,
	} {
		if exists(path) != want {
			t.Errorf("%s: want kept=%v", path, want)
		}
	}
}

// A transcript no conversation names, old enough, goes; one a
// conversation names stays however old, since its next turn resumes it.
func TestOnlyTranscriptsNoConversationNamesGo(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.AddDate(0, 0, -30)
	named := "11111111-2222-3333-4444-555555555555"
	orphan := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	fresh := "99999999-8888-7777-6666-555555555555"
	crewID := "12121212-3434-5656-7878-909090909090"
	write(t, filepath.Join(root, "data", "chat", "shop.example.json"), 10, time.Time{})
	os.WriteFile(filepath.Join(root, "data", "chat", "shop.example.json"), []byte(`{"turns":[{"session_id":"`+named+`"}]}`), 0o644)
	write(t, filepath.Join(root, "data", "crew", "x", "state.json"), 10, time.Time{})
	os.WriteFile(filepath.Join(root, "data", "crew", "x", "state.json"), []byte(`{"session":"`+crewID+`"}`), 0o644)
	cl := filepath.Join(root, "data", "agents", "config", "shop.example", "claude", "projects", "-srv-sites-shop")
	write(t, filepath.Join(cl, named+".jsonl"), 10, old)
	write(t, filepath.Join(cl, orphan+".jsonl"), 10, old)
	write(t, filepath.Join(cl, orphan, "subagents", "a.jsonl"), 10, old)
	os.Chtimes(filepath.Join(cl, orphan), old, old)
	write(t, filepath.Join(cl, fresh+".jsonl"), 10, now)
	write(t, filepath.Join(cl, crewID+".jsonl"), 10, old)
	write(t, filepath.Join(cl, "notes.md"), 10, old)
	cx := filepath.Join(root, "data", "agents", "config", "shop.example", "codex", "sessions", "2026", "11", "01")
	write(t, filepath.Join(cx, "rollout-2026-11-01T10-00-00-"+orphan+".jsonl"), 10, old)
	write(t, filepath.Join(cx, "rollout-2026-11-01T10-00-00-"+named+".jsonl"), 10, old)
	if n := PruneSessions(root, 14, now); n != 3 {
		t.Fatalf("removed %d, want 3", n)
	}
	for path, want := range map[string]bool{
		filepath.Join(cl, named+".jsonl"): true, filepath.Join(cl, orphan+".jsonl"): false, filepath.Join(cl, orphan): false,
		filepath.Join(cl, fresh+".jsonl"): true, filepath.Join(cl, crewID+".jsonl"): true, filepath.Join(cl, "notes.md"): true,
		filepath.Join(cx, "rollout-2026-11-01T10-00-00-"+orphan+".jsonl"): false, filepath.Join(cx, "rollout-2026-11-01T10-00-00-"+named+".jsonl"): true,
	} {
		if exists(path) != want {
			t.Errorf("%s: want kept=%v", path, want)
		}
	}
	// A conversation folder that cannot be read: nothing goes.
	write(t, filepath.Join(cl, "cccccccc-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl"), 10, old)
	os.MkdirAll(filepath.Join(root, "data", "chat", "locked"), 0o755)
	os.WriteFile(filepath.Join(root, "data", "chat", "locked", "c.json"), []byte("{}"), 0o000)
	if os.Geteuid() != 0 {
		if n := PruneSessions(root, 14, now); n != 0 {
			t.Fatalf("with a conversation unreadable, %d transcripts went", n)
		}
	}
}

// Only the last Keep reports stay.
func TestOnlyTheLastReportsAreKept(t *testing.T) {
	now := time.Now()
	cfg := settings.Maintenance{}
	m, _ := newMaintainer(t, &cfg, &now)
	for i := 0; i < Keep+5; i++ {
		m.save(Report{ID: time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format("20060102T150405Z")})
	}
	reps := m.Reports()
	if len(reps) != Keep || reps[0].ID != "20260101T003400Z" {
		t.Fatalf("%d kept, newest %s", len(reps), reps[0].ID)
	}
}
