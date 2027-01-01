package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/dcimorra/the-middleware/internal/cli"
	"github.com/dcimorra/the-middleware/internal/helper"
	"github.com/dcimorra/the-middleware/internal/settings"
	"github.com/dcimorra/the-middleware/internal/sysupdate"
)

func init() {
	subcommands["sysupdate"] = sysupdateCommand
	extraUsage += `  sysupdate status
               the machine's own updates: pending, the last apt runs, the reboot
  sysupdate check|upgrade [--managed] [--security]
               the system's side, as root: what the helper's sysupdate.run starts
`
}

func sysupdateCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: middleware sysupdate status | check | upgrade [--managed] [--security]")
	}
	switch args[0] {
	case "check", "upgrade":
		return sysupdateSystem(args[0], args[1:])
	case "status":
		return sysupdateStatus(args[1:])
	}
	return fmt.Errorf("unknown sysupdate command %q", args[0])
}

// sysupdateSystem is what runs as root, in the helper's unit: the report
// as one JSON document on stdout, which the unit writes to the helper's
// runtime directory.
func sysupdateSystem(action string, args []string) error {
	fs := flag.NewFlagSet("sysupdate "+action, flag.ContinueOnError)
	managed := fs.Bool("managed", false, "the house installs the updates: switch the distribution's daily run off")
	security := fs.Bool("security", false, "install only the security updates")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o := sysupdate.SystemOptions{Managed: *managed, Security: *security}
	var r sysupdate.Report
	if action == "upgrade" {
		r = sysupdate.Upgrade(context.Background(), o)
	} else {
		r = sysupdate.Check(context.Background(), o)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func sysupdateStatus(args []string) error {
	fs := flag.NewFlagSet("sysupdate status", flag.ContinueOnError)
	root := fs.String("root", "", "installation root (default $MIDDLEWARE_ROOT or /srv/middleware)")
	asJSON := fs.Bool("json", false, "print the API's answer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := cli.Connect(settings.Root(*root))
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := cl.Do("GET", "/api/v1/system/os-updates", nil, &raw); err != nil {
		return err
	}
	if *asJSON {
		os.Stdout.Write(append(raw, '\n'))
		return nil
	}
	var st struct {
		Status   *sysupdate.Status   `json:"status"`
		Restarts []sysupdate.Restart `json:"restarts"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.Status == nil {
		fmt.Println("not checked yet")
		return nil
	}
	s := st.Status
	fmt.Printf("%s, kernel %s, checked %s\n", s.Distro, s.Kernel, s.Checked.Local().Format("2006-01-02 15:04"))
	fmt.Printf("%d pending\n", len(s.Pending))
	if s.RebootRequired {
		fmt.Println("the machine waits for a reboot")
	}
	for _, e := range s.History {
		fmt.Printf("%s  %-10s  %d upgraded, %d installed, %d removed\n", e.Start.Local().Format("2006-01-02 15:04"), e.Origin, len(e.Upgraded), len(e.Installed), len(e.Removed))
	}
	for _, r := range st.Restarts {
		fmt.Printf("supervisor started %s  %s %v\n", r.At.Local().Format("2006-01-02 15:04:05"), r.Cause, r.Packages)
	}
	return nil
}

// systemUpdates asks the helper for the system's side and waits for its
// report, as systemMaintenance does.
func systemUpdates(ctx context.Context, action string, managed, security bool) (sysupdate.Report, error) {
	hc := helper.Dial("")
	if !hc.Available() {
		return sysupdate.Report{}, fmt.Errorf("the helper is not running on this node")
	}
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, err := hc.SysupdateRun(c, action, managed, security)
	cancel()
	if err != nil {
		return sysupdate.Report{}, fmt.Errorf("the helper: %v (an older helper does not know sysupdate.run: restart it, or update)", err)
	}
	limit := 10 * time.Minute
	if action == "upgrade" {
		limit = 100 * time.Minute
	}
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		var r sysupdate.Report
		if b, err := os.ReadFile(res.Output); err == nil && json.Unmarshal(b, &r) == nil && !r.Finished.IsZero() {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return sysupdate.Report{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return sysupdate.Report{}, fmt.Errorf("the system's side wrote no report in %s (journalctl -u %s)", limit, helper.SysupdateUnit)
}

// rebootMachine asks the helper for the machine's reboot.
func rebootMachine(ctx context.Context, minutes int, cancel bool) error {
	hc := helper.Dial("")
	if !hc.Available() {
		return fmt.Errorf("the helper is not running on this node")
	}
	if err := hc.Reboot(ctx, minutes, cancel); err != nil {
		return fmt.Errorf("the helper: %v (an older helper does not know system.reboot: restart it, or update)", err)
	}
	return nil
}
