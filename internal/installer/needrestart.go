package installer

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/dcimorra/the-middleware/internal/sysupdate"
)

// needrestart runs after every apt run and restarts the services whose
// processes still map a library the run replaced. The sites are
// processes of middleware.service, so it restarted the supervisor after
// every apt step of the distribution's morning upgrades, cutting what ran;
// the sites, which outlive it, stayed marked for the next step. The drop-in
// keeps it off the house's units (sysupdate.NeedrestartGuard); the house's
// own check writes the same file on a node installed before this step.

func (in *Installer) needrestartDir() string {
	if in.Paths.NeedrestartDir != "" {
		return in.Paths.NeedrestartDir
	}
	return "/etc/needrestart"
}

func (in *Installer) needrestartFile() string {
	return filepath.Join(in.needrestartDir(), strings.TrimPrefix(sysupdate.NeedrestartConf, "etc/needrestart/"))
}

// stepNeedrestart writes the drop-in where needrestart is installed; a
// machine without it has nothing to keep off.
func (in *Installer) stepNeedrestart() (bool, string, error) {
	if _, err := os.Stat(in.needrestartDir()); err != nil {
		return false, "not installed", nil
	}
	p := in.needrestartFile()
	if cur, err := os.ReadFile(p); err == nil && string(cur) == sysupdate.NeedrestartGuard {
		return false, "keeps off the house's units", nil
	}
	if err := in.Exec.WriteRoot(p, []byte(sysupdate.NeedrestartGuard), 0o644); err != nil {
		return false, "", err
	}
	return true, "wrote " + p, nil
}
