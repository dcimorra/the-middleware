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
	"github.com/dcimorra/the-middleware/internal/maintenance"
	"github.com/dcimorra/the-middleware/internal/settings"
)

func init() {
	subcommands["maintenance"] = maintenanceCommand
	extraUsage += `  maintenance run [--ai] | status
               the node's disk maintenance: run it now (with --ai the house's AI says where
               the space goes), or the last runs
  maintenance system [--clean] [--journal-mb n]
               the system's side, as root: what the helper's maintenance.run starts
`
}

func maintenanceCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: middleware maintenance run [--ai] | status | system [--clean]")
	}
	switch args[0] {
	case "system":
		return maintenanceSystem(args[1:])
	case "run":
		return maintenanceRun(args[1:])
	case "status":
		return maintenanceStatus(args[1:])
	}
	return fmt.Errorf("unknown maintenance command %q", args[0])
}

// maintenanceSystem is what runs as root, in the helper's unit: the report
// as one JSON document on stdout, which the unit writes to the helper's
// runtime directory.
func maintenanceSystem(args []string) error {
	fs := flag.NewFlagSet("maintenance system", flag.ContinueOnError)
	root := fs.String("root", "", "installation root (default $MIDDLEWARE_ROOT or /srv/middleware)")
	clean := fs.Bool("clean", false, "clean, not only measure")
	journal := fs.Int("journal-mb", settings.DefaultJournalMB, "vacuum systemd's journal down to this many MB")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *journal < 50 || *journal > 100000 {
		return fmt.Errorf("--journal-mb: want 50 to 100000")
	}
	r := maintenance.System(context.Background(), maintenance.SystemOptions{Root: settings.Root(*root), Clean: *clean, JournalMB: *journal})
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func maintenanceRun(args []string) error {
	fs := flag.NewFlagSet("maintenance run", flag.ContinueOnError)
	root := fs.String("root", "", "installation root (default $MIDDLEWARE_ROOT or /srv/middleware)")
	ai := fs.Bool("ai", false, "hand the report to the house's AI")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := cli.Connect(settings.Root(*root))
	if err != nil {
		return err
	}
	var r maintenance.Report
	if err := cl.Do("POST", "/api/v1/maintenance/run", map[string]any{"ai": *ai}, &r); err != nil {
		return err
	}
	fmt.Printf("maintenance %s started; follow it with `middleware maintenance status`\n", r.ID)
	return nil
}

func maintenanceStatus(args []string) error {
	fs := flag.NewFlagSet("maintenance status", flag.ContinueOnError)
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
	if err := cl.Do("GET", "/api/v1/maintenance", nil, &raw); err != nil {
		return err
	}
	if *asJSON {
		os.Stdout.Write(append(raw, '\n'))
		return nil
	}
	var st struct {
		Running bool                 `json:"running"`
		Next    time.Time            `json:"next"`
		Reports []maintenance.Report `json:"reports"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.Running {
		fmt.Println("running now")
	}
	if !st.Next.IsZero() {
		fmt.Println("next run:", st.Next.Local().Format("2006-01-02 15:04"))
	} else {
		fmt.Println("no schedule: runs by hand")
	}
	for _, r := range st.Reports {
		fmt.Printf("%s  %-8s  freed %s  %d%% free after\n", r.Started.Local().Format("2006-01-02 15:04"), r.Trigger, size(r.Freed), pct(r.After))
	}
	return nil
}

func pct(d maintenance.Disk) int {
	if d.Total == 0 {
		return 0
	}
	return int(100 * d.Free / d.Total)
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", n>>10)
}

// systemMaintenance asks the helper for the system's side and waits for
// its report: the helper answers at once and the unit writes the report
// when it is done, which on a big disk takes minutes.
func systemMaintenance(ctx context.Context, clean bool, journalMB int) (maintenance.SystemReport, error) {
	hc := helper.Dial("")
	if !hc.Available() {
		return maintenance.SystemReport{}, fmt.Errorf("the helper is not running on this node")
	}
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, err := hc.MaintenanceRun(c, clean, journalMB)
	cancel()
	if err != nil {
		return maintenance.SystemReport{}, fmt.Errorf("the helper: %v (an older helper does not know maintenance.run: restart it, or update)", err)
	}
	return waitSystemReport(ctx, res.Output, 90*time.Minute)
}

// waitSystemReport reads the report once the unit wrote all of it: until
// then the file is missing, empty or half a document.
func waitSystemReport(ctx context.Context, path string, limit time.Duration) (maintenance.SystemReport, error) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		var r maintenance.SystemReport
		if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &r) == nil && !r.Finished.IsZero() {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return maintenance.SystemReport{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return maintenance.SystemReport{}, fmt.Errorf("the system's side wrote no report in %s (journalctl -u %s)", limit, helper.MaintenanceUnit)
}
