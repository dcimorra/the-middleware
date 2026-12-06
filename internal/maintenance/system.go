package maintenance

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The system's side of the maintenance: what only root may measure and
// clean. It is `middleware maintenance system`, which the helper starts
// as root in a unit of its own (helper's maintenance.run) with nothing of
// it chosen by the caller but whether to clean and how small the journal
// may be; it prints a SystemReport as JSON and the house reads it.

// SystemReport is what the system's side found and did.
type SystemReport struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	// Root is whether it ran as root; a run by hand as another user
	// measures what that user can read.
	Root  bool   `json:"root"`
	Disks []Disk `json:"disks"`
	// Places are the folders that usually explain a full disk, measured.
	Places []Usage `json:"places"`
	// Top are the biggest folders of the root filesystem, three levels
	// down, biggest first.
	Top        []Usage `json:"top"`
	Unreadable int     `json:"unreadable,omitempty"`
	Steps      []Step  `json:"steps"`
}

// SystemOptions are what the system's side may be told. Base is "/" but
// in tests, where the folders it cleans are made under a temporary one.
type SystemOptions struct {
	Root      string // the installation's root, measured too
	Clean     bool
	JournalMB int
	Base      string
	Now       func() time.Time
	// Run runs a command and returns its output; nil runs it for real.
	Run func(ctx context.Context, name string, args ...string) (string, error)
}

// places are where a full disk usually is, under Base.
var places = []string{
	"var/log", "var/log/journal", "var/lib/docker", "var/lib/containerd",
	"var/cache", "var/cache/apt", "var/lib/snapd", "var/tmp", "tmp", "boot", "usr/lib/modules", "var/crash",
	"home", "root", "opt", "usr", "snap", "var/lib/systemd/coredump",
}

func runReal(ctx context.Context, name string, args ...string) (string, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return "", errMissing
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(c, bin, args...)
	// apt asks nothing of a run nobody watches.
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	b, err := cmd.CombinedOutput()
	return string(b), err
}

var errMissing = errors.New("not installed")

// System measures the machine and, with Clean, cleans it.
func System(ctx context.Context, o SystemOptions) SystemReport {
	if o.Base == "" {
		o.Base = "/"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Run == nil {
		o.Run = runReal
	}
	if o.JournalMB <= 0 {
		o.JournalMB = 500
	}
	r := SystemReport{Started: o.Now(), Root: os.Geteuid() == 0, Steps: []Step{}}
	at := func(p string) string { return filepath.Join(o.Base, p) }
	disks := []string{o.Base, at("var"), at("var/lib/docker"), at("home")}
	if o.Root != "" {
		disks = append(disks, o.Root)
	}
	if o.Clean {
		r.Steps = append(r.Steps,
			measured("journal", disks, func(s *Step) {
				out, err := o.Run(ctx, "journalctl", "--vacuum-size="+strconv.Itoa(o.JournalMB)+"M")
				switch {
				case errors.Is(err, errMissing):
					s.Skipped = SkipNoJournal
				case err != nil:
					s.Error = err.Error() + ": " + lastLine(out)
				default:
					s.Detail = vacuumed(out)
				}
			}),
			measured("packages", disks, func(s *Step) {
				for _, c := range [][]string{{"apt-get", "clean"}, {"dnf", "clean", "all"}, {"yum", "clean", "all"}, {"apk", "cache", "clean"}} {
					out, err := o.Run(ctx, c[0], c[1:]...)
					if errors.Is(err, errMissing) {
						continue
					}
					s.Detail = strings.Join(c, " ")
					if err != nil {
						s.Error = err.Error() + ": " + lastLine(out)
						return
					}
					// The packages nothing needs any more, old kernels
					// first: on a small disk each is a few hundred MB
					// in /boot and /usr/lib/modules.
					if c[0] == "apt-get" {
						if out, err := o.Run(ctx, "apt-get", "-y", "--purge", "autoremove"); err != nil {
							s.Error = "apt-get autoremove: " + err.Error() + ": " + lastLine(out)
						} else {
							s.Detail += "; apt-get autoremove --purge"
						}
					}
					return
				}
				s.Skipped = SkipNoPackages
			}),
			measured("system_logs", disks, func(s *Step) {
				s.Removed = pruneOld(at("var/log"), rotatedLog, 7*24*time.Hour, o.Now(), at("var/log/journal"))
			}),
			measured("core_dumps", disks, func(s *Step) {
				s.Removed = pruneOld(at("var/lib/systemd/coredump"), nil, 3*24*time.Hour, o.Now(), "") +
					pruneOld(at("var/crash"), nil, 3*24*time.Hour, o.Now(), "")
			}),
			measured("snaps", disks, func(s *Step) {
				out, err := o.Run(ctx, "snap", "list", "--all")
				if errors.Is(err, errMissing) {
					s.Skipped = SkipNoSnap
					return
				}
				if err != nil {
					s.Error = err.Error() + ": " + lastLine(out)
					return
				}
				// The revisions snapd keeps beside the one in use, two
				// by default, each the size of the whole snap.
				for _, l := range strings.Split(out, "\n") {
					f := strings.Fields(l)
					if len(f) < 3 || !strings.Contains(l, "disabled") {
						continue
					}
					if _, err := o.Run(ctx, "snap", "remove", f[0], "--revision="+f[2]); err == nil {
						s.Removed++
					}
				}
			}),
			measured("user_caches", disks, func(s *Step) {
				s.Removed = removeUserCaches(at("root"), at("home"))
			}),
			measured("docker", disks, func(s *Step) {
				if _, err := o.Run(ctx, "docker", "version", "--format", "{{.Server.Version}}"); errors.Is(err, errMissing) {
					s.Skipped = SkipNoDocker
					return
				} else if err != nil {
					s.Skipped = SkipDockerDown
					return
				}
				for _, args := range [][]string{{"image", "prune", "--force"}, {"builder", "prune", "--force", "--filter", "until=168h"}} {
					out, err := o.Run(ctx, "docker", args...)
					if err != nil {
						s.Error = "docker " + args[0] + " prune: " + err.Error() + ": " + lastLine(out)
						return
					}
					if l := reclaimed(out); l != "" {
						s.Detail = strings.TrimSpace(s.Detail + "; " + args[0] + ": " + l)
						s.Detail = strings.TrimPrefix(s.Detail, "; ")
					}
				}
			}),
		)
	}
	seen := map[string]bool{}
	for _, p := range disks {
		if d, ok := DiskOf(p); ok {
			key := strconv.FormatInt(d.Total, 10) + "/" + strconv.FormatInt(d.Free, 10)
			if !seen[key] {
				seen[key] = true
				r.Disks = append(r.Disks, d)
			}
		}
	}
	var ps []string
	for _, p := range places {
		ps = append(ps, at(p))
	}
	if o.Root != "" {
		ps = append(ps, o.Root, filepath.Join(o.Root, "data"), filepath.Join(o.Root, "sites"))
	}
	r.Places = Sizes(ps)
	r.Top, _, r.Unreadable = Survey(o.Base, 3, 25)
	r.Finished = o.Now()
	return r
}

// userCaches are the download caches in the users' homes: npm's, pip's,
// go's and yarn's, which their tools fill and never empty. Nothing else
// of a home.
var userCaches = []string{".npm/_cacache", ".cache/pip", ".cache/go-build", ".cache/yarn"}

// removeUserCaches empties them in root's home and every home under home.
func removeUserCaches(rootHome, home string) int {
	homes := []string{rootHome}
	if ents, err := os.ReadDir(home); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				homes = append(homes, filepath.Join(home, e.Name()))
			}
		}
	}
	n := 0
	for _, h := range homes {
		for _, c := range userCaches {
			p := filepath.Join(h, c)
			if fi, err := os.Lstat(p); err == nil && fi.IsDir() && os.RemoveAll(p) == nil {
				n++
			}
		}
	}
	return n
}

// rotatedLog is a log the system's logrotate already turned over:
// syslog.1, syslog.2.gz, auth.log-20261201, kern.log.old.
var rotatedLog = regexp.MustCompile(`(\.\d+|\.gz|\.xz|\.bz2|\.zst|\.old|-\d{8})$`)

// pruneOld removes the regular files under dir last written more than age
// ago whose name match (nil is any), leaving skip's tree alone. It never
// follows a link: a link in /var/log is someone's, and what it points at
// is not a log.
func pruneOld(dir string, match *regexp.Regexp, age time.Duration, now time.Time, skip string) int {
	n := 0
	cut := now.Add(-age)
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skip != "" && p == skip {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || (match != nil && !match.MatchString(d.Name())) {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().Before(cut) && os.Remove(p) == nil {
			n++
		}
		return nil
	})
	return n
}

// vacuumed is journalctl's "Vacuuming done, freed 1.2G of archived
// journals…" line, or "".
func vacuumed(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "freed") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}
