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

// sysupdate.run: the machine's own updates as root (internal/sysupdate).
// As maintenance.run, what runs is this binary's own `sysupdate check` or
// `sysupdate upgrade`, in a transient unit of its own: apt writes all
// over /var and /etc, which the helper's sandbox does not reach and is
// not widened for. The caller chooses the action among two and three
// booleans, nothing else: which packages, which files and which commands
// are the closed list in sysupdate.Upgrade.
//
// system.reboot: the machine's reboot, in 1 to 1440 minutes, or calling
// one off. shutdown's own wall message, fixed here.

// SysupdateUnit is the transient unit's name: one run at a time.
const SysupdateUnit = "middleware-sysupdate"

// SysupdateArgs is the input of sysupdate.run.
type SysupdateArgs struct {
	Action   string `json:"action"` // check or upgrade
	Managed  bool   `json:"managed,omitempty"`
	Security bool   `json:"security,omitempty"`
}

// SysupdateResult says where the report will be.
type SysupdateResult struct {
	Unit   string `json:"unit"`
	Output string `json:"output"`
}

// RebootArgs is the input of system.reboot.
type RebootArgs struct {
	Minutes int  `json:"minutes,omitempty"`
	Cancel  bool `json:"cancel,omitempty"`
}

// SysupdateOutput is the report's file in the helper's runtime directory
// (see maintenance.go for why there and not under the root).
func SysupdateOutput(runDir string) string { return filepath.Join(runDir, "sysupdate.json") }

// RebootMessage is what the users logged in read before the reboot.
const RebootMessage = "middleware: rebooting the machine for the system's updates"

func (s *Server) sysupdateRun(ctx context.Context, raw json.RawMessage) (any, error) {
	var a SysupdateArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.Action != "check" && a.Action != "upgrade" {
		return nil, fmt.Errorf("%w: action %q is not check or upgrade", errBadArgument, a.Action)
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
	if out, _ := s.Exec.Run(ctx, "systemctl", []string{"is-active", SysupdateUnit}, ""); strings.TrimSpace(out) == "active" || strings.TrimSpace(out) == "activating" {
		return nil, errors.New("the system's updates are already being checked or installed")
	}
	out := SysupdateOutput(filepath.Dir(s.Socket))
	if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	args := []string{
		"--unit=" + SysupdateUnit, "--collect", "--no-block",
		"--description=middleware system updates",
		"--property=StandardOutput=truncate:" + out,
		"--property=StandardError=journal",
		in.Binary, "sysupdate", a.Action,
	}
	if a.Managed {
		args = append(args, "--managed")
	}
	if a.Security && a.Action == "upgrade" {
		args = append(args, "--security")
	}
	if o, err := s.Exec.Run(ctx, "systemd-run", args, ""); err != nil {
		return nil, fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(o))
	}
	return SysupdateResult{Unit: SysupdateUnit, Output: out}, nil
}

func (s *Server) systemReboot(ctx context.Context, raw json.RawMessage) (any, error) {
	var a RebootArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.Cancel {
		if o, err := s.Exec.Run(ctx, "shutdown", []string{"-c"}, ""); err != nil {
			return nil, fmt.Errorf("shutdown -c: %v: %s", err, strings.TrimSpace(o))
		}
		return map[string]any{"ok": true, "cancelled": true}, nil
	}
	if a.Minutes < 1 || a.Minutes > 1440 {
		return nil, fmt.Errorf("%w: minutes %d out of 1..1440", errBadArgument, a.Minutes)
	}
	if o, err := s.Exec.Run(ctx, "shutdown", []string{"-r", "+" + strconv.Itoa(a.Minutes), RebootMessage}, ""); err != nil {
		return nil, fmt.Errorf("shutdown: %v: %s", err, strings.TrimSpace(o))
	}
	s.Log.Printf("reboot in %d min", a.Minutes)
	return map[string]any{"ok": true, "minutes": a.Minutes}, nil
}

// SysupdateRun asks the helper to start a check or an upgrade as root; it
// returns once started, the report going to SysupdateOutput.
func (c *Client) SysupdateRun(ctx context.Context, action string, managed, security bool) (SysupdateResult, error) {
	var r SysupdateResult
	err := c.Call(ctx, OpSysupdateRun, SysupdateArgs{Action: action, Managed: managed, Security: security}, &r)
	return r, err
}

// Reboot asks the helper to reboot the machine in minutes, or, with
// cancel, to call a scheduled reboot off.
func (c *Client) Reboot(ctx context.Context, minutes int, cancel bool) error {
	return c.Call(ctx, OpSystemReboot, RebootArgs{Minutes: minutes, Cancel: cancel}, nil)
}
