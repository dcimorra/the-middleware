package installer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/sysupdate"
)

// Where needrestart is installed the install keeps it off the house's
// units, once; where it is not, nothing is written; the uninstall takes
// the drop-in back.
func TestTheInstallKeepsNeedrestartOffTheHousesUnits(t *testing.T) {
	in, rec, out := testInstaller(t)
	in.Paths.NeedrestartDir = filepath.Join(t.TempDir(), "needrestart")
	file := filepath.Join(in.Paths.NeedrestartDir, "conf.d", "50-middleware.conf")

	if changed, detail, err := in.stepNeedrestart(); err != nil || changed || detail != "not installed" {
		t.Fatalf("without needrestart: %v %q %v", changed, detail, err)
	}
	if slices.Contains(rec.Calls, "write "+file) {
		t.Fatal("wrote a drop-in for a needrestart that is not there")
	}

	os.MkdirAll(in.Paths.NeedrestartDir, 0o755)
	if _, err := in.Install(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(file); string(b) != sysupdate.NeedrestartGuard {
		t.Fatalf("drop-in: %q\n%s", b, out)
	}
	n := len(rec.Calls)
	if changed, _, err := in.stepNeedrestart(); err != nil || changed {
		t.Fatalf("a second run: %v %v", changed, err)
	}
	if len(rec.Calls) != n {
		t.Fatalf("a second run did %v", rec.Calls[n:])
	}

	if _, err := in.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rec.Calls, "remove "+file) {
		t.Fatalf("the uninstall left the drop-in: %v", rec.Calls)
	}
}

// A node made from the cloud-config has the same drop-in from its first
// boot, before the first morning's upgrades run.
func TestTheCloudConfigWritesTheSameNeedrestartDropIn(t *testing.T) {
	for _, l := range strings.Split(strings.TrimSpace(sysupdate.NeedrestartGuard), "\n") {
		if !strings.Contains(cloudConfig, "      "+l+"\n") {
			t.Errorf("the cloud-config lacks %q", l)
		}
	}
	if !strings.Contains(cloudConfig, "- path: /"+sysupdate.NeedrestartConf+"\n") {
		t.Error("the cloud-config writes no " + sysupdate.NeedrestartConf)
	}
}
