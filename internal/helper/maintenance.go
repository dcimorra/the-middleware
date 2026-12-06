package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maintenance.run: the node's disk maintenance as root (internal/
// maintenance). Like requirements.install, what runs is this binary's own
// `maintenance system`, for the root the installed service names, in a
// transient unit of its own: the helper's sandbox cannot write /var/log
// or run apt, and is not widened for it. Nothing of the command comes
// from the caller but whether to clean and how small the journal may get,
// a number held to a range. What it may delete is the closed list in
// maintenance.System, never a path anyone passes.
//
// Its output, the report as JSON, goes to the helper's runtime directory
// (root's, crossable by the supervisor's group), not to the root's data/:
// systemd opens the file as root and follows links, and a link left in a
// folder the supervisor's user writes would have root overwrite what it
// points at (see requirements.go).

// MaintenanceUnit is the transient unit's name: one run at a time.
const MaintenanceUnit = "middleware-maintenance"

// MaintenanceArgs is the input of maintenance.run.
type MaintenanceArgs struct {
	Clean     bool `json:"clean"`
	JournalMB int  `json:"journal_mb"`
}

// MaintenanceResult says where the report will be.
type MaintenanceResult struct {
	Unit   string `json:"unit"`
	Output string `json:"output"`
}

// MaintenanceOutput is the report's file in the helper's runtime directory.
func MaintenanceOutput(runDir string) string { return filepath.Join(runDir, "maintenance.json") }

func (s *Server) maintenanceRun(ctx context.Context, raw json.RawMessage) (any, error) {
	var a MaintenanceArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.JournalMB == 0 {
		a.JournalMB = 500
	}
	if a.JournalMB < 50 || a.JournalMB > 100000 {
		return nil, fmt.Errorf("%w: journal_mb %d out of 50..100000", errBadArgument, a.JournalMB)
	}
	in, err := readServiceUnit(filepath.Join(s.systemdDir(), "middleware.service"))
	if err != nil {
		return nil, err
	}
	self, err := s.binaryPath()
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(in.Binary); err != nil || real != self {
		return nil, fmt.Errorf("the service runs %s and the helper is %s: run middleware install on the machine once", in.Binary, self)
	}
	if out, _ := s.Exec.Run(ctx, "systemctl", []string{"is-active", MaintenanceUnit}, ""); strings.TrimSpace(out) == "active" || strings.TrimSpace(out) == "activating" {
		return nil, errors.New("the maintenance is already running")
	}
	out := MaintenanceOutput(filepath.Dir(s.Socket))
	if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	args := []string{
		"--unit=" + MaintenanceUnit, "--collect", "--no-block",
		"--description=middleware disk maintenance",
		// Below everything else: it walks the whole disk.
		"--nice=10", "--property=IOSchedulingClass=idle",
		"--property=StandardOutput=truncate:" + out,
		"--property=StandardError=journal",
		"--setenv=MIDDLEWARE_ROOT=" + in.Root,
		in.Binary, "maintenance", "system", "--root", in.Root, "--journal-mb", strconv.Itoa(a.JournalMB),
	}
	if a.Clean {
		args = append(args, "--clean")
	}
	if o, err := s.Exec.Run(ctx, "systemd-run", args, ""); err != nil {
		return nil, fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(o))
	}
	return MaintenanceResult{Unit: MaintenanceUnit, Output: out}, nil
}

// MaintenanceRun asks the helper to start the maintenance as root; it
// returns once started, the report going to MaintenanceOutput.
func (c *Client) MaintenanceRun(ctx context.Context, clean bool, journalMB int) (MaintenanceResult, error) {
	var r MaintenanceResult
	err := c.Call(ctx, OpMaintenanceRun, MaintenanceArgs{Clean: clean, JournalMB: journalMB}, &r)
	return r, err
}
