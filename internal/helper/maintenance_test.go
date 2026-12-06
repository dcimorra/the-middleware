package helper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The maintenance as root is this binary's own `maintenance system`, for
// the root the installed service names, in a unit of its own; the caller
// chooses whether to clean and a journal size held to a range, nothing
// else.
func TestTheMaintenanceRunIsTheHousesOwnCommandReadFromItsUnit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "middleware")
	os.WriteFile(bin, []byte("binary"), 0o755)
	os.WriteFile(filepath.Join(dir, "middleware.service"), []byte("[Service]\nUser=ubuntu\nEnvironment=MIDDLEWARE_ROOT=/srv/middleware\nExecStart="+bin+" serve\n"), 0o644)
	rec := &Recorder{Outputs: map[string]string{}, Fail: map[string]error{}}
	run := t.TempDir()
	out := filepath.Join(run, "maintenance.json")
	os.WriteFile(out, []byte(`{"old":true}`), 0o644)
	s := &Server{Exec: rec, SystemdDir: dir, Binary: bin, Socket: filepath.Join(run, "helper.sock")}
	call := func(args string) Response {
		return s.Handle(context.Background(), Peer{UID: 1000}, Request{Op: OpMaintenanceRun, Args: json.RawMessage(args)})
	}
	r := call(`{"clean":true,"journal_mb":300}`)
	if !r.OK {
		t.Fatalf("%+v", r)
	}
	var res MaintenanceResult
	json.Unmarshal(r.Result, &res)
	if res.Output != out {
		t.Fatalf("output %q", res.Output)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("the last run's report was left for this one to be read as")
	}
	last, _ := rec.Last()
	line := last.Line()
	for _, want := range []string{"systemd-run", "--unit=middleware-maintenance", "--no-block", "StandardOutput=truncate:" + out, bin + " maintenance system --root /srv/middleware --journal-mb 300 --clean"} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %s", want, line)
		}
	}
	if r := call(`{}`); !r.OK || !strings.Contains(mustLast(rec), "--journal-mb 500") || strings.Contains(mustLast(rec), "--clean") {
		t.Fatalf("defaults: %+v %s", r, mustLast(rec))
	}

	rec.Outputs["systemctl is-active middleware-maintenance"] = "active\n"
	if r := call(`{}`); r.OK || !strings.Contains(r.Error, "already") {
		t.Fatalf("a second run while one is active: %+v", r)
	}
	delete(rec.Outputs, "systemctl is-active middleware-maintenance")

	for args, want := range map[string]string{
		`{"path":"/etc"}`:    "unknown field",
		`{"journal_mb":10}`:  "out of",
		`{"journal_mb":-1}`:  "out of",
		`{"clean":"rm -rf"}`: "invalid",
		`{"journal_mb":1e9}`: "invalid",
	} {
		n := len(rec.Calls)
		r := call(args)
		if r.OK || !strings.Contains(r.Error, want) {
			t.Errorf("%s: %+v, want %q", args, r, want)
		}
		for _, l := range rec.Lines()[n:] {
			if strings.HasPrefix(l, "systemd-run") {
				t.Errorf("%s ran %s", args, l)
			}
		}
	}
}

func mustLast(rec *Recorder) string {
	l, _ := rec.Last()
	return l.Line()
}
