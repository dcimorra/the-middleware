package helper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The system's updates as root are this binary's own `sysupdate`, for the
// binary the installed service names, in a unit of its own; the caller
// chooses the action among two and three booleans, nothing else.
func TestTheSystemUpdateRunIsTheHousesOwnCommandInAUnitOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "middleware")
	os.WriteFile(bin, []byte("binary"), 0o755)
	os.WriteFile(filepath.Join(dir, "middleware.service"), []byte("[Service]\nUser=ubuntu\nEnvironment=MIDDLEWARE_ROOT=/srv/middleware\nExecStart="+bin+" serve\n"), 0o644)
	rec := &Recorder{Outputs: map[string]string{}, Fail: map[string]error{}}
	run := t.TempDir()
	out := filepath.Join(run, "sysupdate.json")
	os.WriteFile(out, []byte(`{"old":true}`), 0o644)
	s := &Server{Exec: rec, SystemdDir: dir, Binary: bin, Socket: filepath.Join(run, "helper.sock")}
	call := func(op, args string) Response {
		return s.Handle(context.Background(), Peer{UID: 1000}, Request{Op: op, Args: json.RawMessage(args)})
	}
	r := call(OpSysupdateRun, `{"action":"upgrade","managed":true,"security":true}`)
	if !r.OK {
		t.Fatalf("%+v", r)
	}
	var res SysupdateResult
	json.Unmarshal(r.Result, &res)
	if res.Output != out {
		t.Fatalf("output %q", res.Output)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("the last run's report was left for this one to be read as")
	}
	for _, want := range []string{"systemd-run", "--unit=middleware-sysupdate", "--no-block", "StandardOutput=truncate:" + out, bin + " sysupdate upgrade --managed --security"} {
		if !strings.Contains(mustLast(rec), want) {
			t.Fatalf("missing %q in %s", want, mustLast(rec))
		}
	}
	// A check never installs, whatever security says.
	if r := call(OpSysupdateRun, `{"action":"check","security":true}`); !r.OK || !strings.HasSuffix(mustLast(rec), bin+" sysupdate check") {
		t.Fatalf("check: %+v %s", r, mustLast(rec))
	}

	rec.Outputs["systemctl is-active middleware-sysupdate"] = "active\n"
	if r := call(OpSysupdateRun, `{"action":"check"}`); r.OK || !strings.Contains(r.Error, "already") {
		t.Fatalf("a second run while one is active: %+v", r)
	}
	delete(rec.Outputs, "systemctl is-active middleware-sysupdate")

	for args, want := range map[string]string{
		`{"action":"install vim"}`: "not check or upgrade",
		`{}`:                       "not check or upgrade",
		`{"action":"upgrade","packages":["curl"]}`:  "unknown field",
		`{"action":"upgrade","managed":"rm -rf /"}`: "invalid",
	} {
		n := len(rec.Calls)
		r := call(OpSysupdateRun, args)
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

// The reboot takes a number of minutes held to a day, or a cancel, and
// nothing reaches shutdown but those and the house's fixed message.
func TestTheRebootIsInMinutesHeldToADayOrCalledOff(t *testing.T) {
	rec := &Recorder{Outputs: map[string]string{}, Fail: map[string]error{}}
	s := &Server{Exec: rec, SystemdDir: t.TempDir(), Socket: filepath.Join(t.TempDir(), "helper.sock")}
	call := func(args string) Response {
		return s.Handle(context.Background(), Peer{UID: 1000}, Request{Op: OpSystemReboot, Args: json.RawMessage(args)})
	}
	if r := call(`{"minutes":5}`); !r.OK || mustLast(rec) != "shutdown -r +5 "+RebootMessage {
		t.Fatalf("%+v %q", r, mustLast(rec))
	}
	if r := call(`{"cancel":true}`); !r.OK || mustLast(rec) != "shutdown -c" {
		t.Fatalf("%+v %q", r, mustLast(rec))
	}
	for _, args := range []string{`{}`, `{"minutes":0}`, `{"minutes":1441}`, `{"minutes":-3}`, `{"minutes":1,"message":"hi"}`, `{"minutes":"now"}`} {
		n := len(rec.Calls)
		if r := call(args); r.OK {
			t.Errorf("%s was accepted", args)
		}
		if len(rec.Calls) != n {
			t.Errorf("%s ran %v", args, rec.Lines()[n:])
		}
	}
}
