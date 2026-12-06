package maintenance

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/logrotate"
)

// Step is one thing a run did, and what it gave back to the disk.
type Step struct {
	Name string `json:"name"`
	// Freed is what the disk had free after the step minus before, never
	// less than zero: what the step's tool says it reclaimed is not
	// believed, a file still open is not space given back.
	Freed   int64  `json:"freed"`
	Removed int    `json:"removed,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
	// Skipped says why the step did nothing on this machine, one of the
	// Skip codes (the panel words them).
	Skipped string `json:"skipped,omitempty"`
}

// Why a step did nothing.
const (
	SkipNoDocker   = "no_docker"
	SkipDockerDown = "docker_down"
	SkipNoJournal  = "no_journal"
	SkipNoPackages = "no_package_manager"
	SkipNoSnap     = "no_snap"
)

// measured runs fn and fills the step's Freed from the disks of paths.
func measured(name string, paths []string, fn func(*Step)) Step {
	st := Step{Name: name}
	before := freeOn(paths...)
	fn(&st)
	if d := freeOn(paths...) - before; d > 0 {
		st.Freed = d
	}
	return st
}

// dayFile is a journal file of one day, data/events/2026-12-06.jsonl.
var dayFile = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.jsonl$`)

// PruneEvents removes the days of the events journal older than days.
// The journal kept every day forever: one line per event, health checks
// and rotations included, on a node nobody used it grew by itself until
// the disk was full. The panel reads it back for a stream that resumes
// and for the events screen, which nobody scrolls three months back.
func PruneEvents(dir string, days int, now time.Time) (removed int, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cut := now.UTC().AddDate(0, 0, -days).Format("2006-01-02")
	for _, e := range ents {
		m := dayFile.FindStringSubmatch(e.Name())
		if m == nil || m[1] >= cut {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

// caches are the house's own download caches, under the root: npm's for
// the agents' CLIs (deps) and for the dependency audit. npm never empties
// them, nothing reads an old tarball again, and the next install or audit
// makes what it needs. Before deps emptied its own after each install,
// a 10 GB node had 4.7 GB in the first one.
var caches = []string{"modules/node/.npm", "data/audit/.npm"}

// RemoveCaches removes the house's download caches and says how many it
// found.
func RemoveCaches(root string) int {
	n := 0
	for _, c := range caches {
		p := filepath.Join(root, c)
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if os.RemoveAll(p) == nil {
			n++
		}
	}
	return n
}

// agentScratch are the folders an agent's CLI fills as it works and never
// reads again in the house's headless turns, under its own state in
// data/agents/config/<domain>/<cli>/: Claude Code's copies of every file
// it edited (file-history, for an interactive rewind), its debug logs,
// shell snapshots, todo lists, pasted text and per-session environments,
// and Codex's logs. Not projects/ nor sessions/: those are the sessions a
// conversation resumes, and a turn whose session is gone fails.
var agentScratch = []string{"file-history", "debug", "shell-snapshots", "todos", "paste-cache", "session-env", "log"}

// homeCaches are download caches in the sites' agent homes
// (data/homes/<domain>), which npm, pip and go fill and never empty.
// Not the rest of .cache: a browser a site's tests installed is there.
var homeCaches = []string{".npm/_cacache", ".cache/pip", ".cache/go-build"}

// PruneAgentFiles removes the files of the agents' scratch folders last
// written more than days ago, and the sites' home download caches. It
// answers how many files and caches went.
func PruneAgentFiles(root string, days int, now time.Time) int {
	n := 0
	cut := now.AddDate(0, 0, -days)
	sites, _ := os.ReadDir(filepath.Join(root, "data", "agents", "config"))
	for _, s := range sites {
		if !s.IsDir() {
			continue
		}
		clis, _ := os.ReadDir(filepath.Join(root, "data", "agents", "config", s.Name()))
		for _, c := range clis {
			if !c.IsDir() {
				continue
			}
			for _, sub := range agentScratch {
				n += pruneOld(filepath.Join(root, "data", "agents", "config", s.Name(), c.Name(), sub), nil, now.Sub(cut), now, "")
			}
		}
	}
	homes, _ := os.ReadDir(filepath.Join(root, "data", "homes"))
	for _, h := range homes {
		if !h.IsDir() {
			continue
		}
		for _, c := range homeCaches {
			p := filepath.Join(root, "data", "homes", h.Name(), c)
			if fi, err := os.Lstat(p); err == nil && fi.IsDir() && os.RemoveAll(p) == nil {
				n++
			}
		}
	}
	return n
}

// oldLog is a rotated copy: site.log.1, worker-x.log.4.
var oldLog = regexp.MustCompile(`\.log\.(\d+)$`)

// TrimLogs rotates the logs under data/logs that are over the limit now
// (not access.log: the traffic recorder holds it through a buffer and
// turns it over itself), and removes rotated copies beyond the number kept: an older build kept
// more, and a copy nothing rotates again stays forever.
func TrimLogs(dir string) (rotated, removed int) {
	sites, _ := os.ReadDir(dir)
	for _, s := range sites {
		if !s.IsDir() {
			continue
		}
		sub := filepath.Join(dir, s.Name())
		files, _ := os.ReadDir(sub)
		for _, f := range files {
			p := filepath.Join(sub, f.Name())
			if f.Name() == "access.log" {
				continue
			}
			if strings.HasSuffix(f.Name(), ".log") {
				if did, _ := logrotate.Rotate(p, logrotate.DefaultMax, logrotate.DefaultKeep); did {
					rotated++
				}
				continue
			}
			if m := oldLog.FindStringSubmatch(f.Name()); m != nil {
				if n, _ := strconv.Atoi(m[1]); n > logrotate.DefaultKeep && os.Remove(p) == nil {
					removed++
				}
			}
		}
	}
	return rotated, removed
}

// accessArchive is a week of a site's access log the recorder turned over:
// access.log.2026-W48, .2026-W48.2, either compressed.
var accessArchive = regexp.MustCompile(`^access\.log\.\d{4}-W\d{2}(\.\d+)?(\.gz)?$`)

// PruneAccess removes the access log archives last written more than days
// ago. The recorder deletes none on purpose (who called may have to be
// handed over by law), so this happens only when the operator chose a
// number of days; the live access.log is never touched.
func PruneAccess(dir string, days int, now time.Time) (removed int) {
	if days <= 0 {
		return 0
	}
	cut := now.AddDate(0, 0, -days)
	sites, _ := os.ReadDir(dir)
	for _, s := range sites {
		if !s.IsDir() {
			continue
		}
		sub := filepath.Join(dir, s.Name())
		files, _ := os.ReadDir(sub)
		for _, f := range files {
			if !accessArchive.MatchString(f.Name()) {
				continue
			}
			if fi, err := f.Info(); err == nil && fi.ModTime().Before(cut) && os.Remove(filepath.Join(sub, f.Name())) == nil {
				removed++
			}
		}
	}
	return removed
}

// Docker removes what docker keeps that nothing uses: images no tag
// points at (each rebuild of a site leaves the last one) and build cache
// older than a week. Never a tagged image, a container or a volume: a
// stopped site's image is how it starts again, and its volume is its data.
func Docker(ctx context.Context) (string, error) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "", errNoDocker
	}
	// A machine with the client and no daemon (or a user outside its
	// group) has nothing to prune here: said as such, not as a failure.
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	err = exec.CommandContext(c, bin, "version", "--format", "{{.Server.Version}}").Run()
	cancel()
	if err != nil {
		return "", errDockerDown
	}
	var out []string
	for _, args := range [][]string{
		{"image", "prune", "--force"},
		{"builder", "prune", "--force", "--filter", "until=168h"},
	} {
		c, cancel := context.WithTimeout(ctx, 10*time.Minute)
		b, err := exec.CommandContext(c, bin, args...).CombinedOutput()
		cancel()
		if err != nil {
			return strings.Join(out, "; "), fmt.Errorf("docker %s: %v: %s", strings.Join(args[:2], " "), err, lastLine(string(b)))
		}
		if l := reclaimed(string(b)); l != "" {
			out = append(out, args[0]+": "+l)
		}
	}
	return strings.Join(out, "; "), nil
}

var (
	errNoDocker   = fmt.Errorf("docker is not installed")
	errDockerDown = fmt.Errorf("docker does not answer")
)

// reclaimed is docker's "Total reclaimed space: 1.2GB" line, or "".
func reclaimed(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Total") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
