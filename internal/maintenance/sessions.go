package maintenance

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// An agent CLI writes every session it runs to a transcript under its own
// state (Claude Code projects/<folder>/<id>.jsonl and a <id>/ folder for
// its subagents, Codex sessions/YYYY/MM/DD/rollout-…-<id>.jsonl) and
// never removes one. A conversation resumes only its last session, and a
// session nobody names any more is never read again: the house's
// conversations, the autonomous agent's and the crew's are where the
// names are. A transcript whose id appears in none of them, and that was
// not written for two weeks, goes. One that is named stays, however old:
// the next turn of that conversation resumes it, and fails without it.

// sessionID is how both CLIs name a session.
var sessionID = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// namedSessions are the session ids any conversation of the house names,
// read from data/chat, data/autopilot and data/crew. Any id-shaped string
// counts, wherever it is in the file: keeping one transcript too many is
// the cheap mistake. ok is false when a folder could not be read, and
// then nothing may be removed.
func namedSessions(root string) (map[string]bool, bool) {
	named := map[string]bool{}
	ok := true
	for _, d := range []string{"chat", "autopilot", "crew"} {
		err := filepath.WalkDir(filepath.Join(root, "data", d), func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p == filepath.Join(root, "data", d) {
					return filepath.SkipDir
				}
				ok = false
				return nil
			}
			if e.IsDir() || !(strings.HasSuffix(p, ".json") || strings.HasSuffix(p, ".jsonl")) {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				ok = false
				return nil
			}
			for _, id := range sessionID.FindAll(b, -1) {
				named[string(id)] = true
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			ok = false
		}
	}
	return named, ok
}

// PruneSessions removes the transcripts no conversation names that were
// last written more than days ago, under data/agents/config. It answers
// how many went.
func PruneSessions(root string, days int, now time.Time) int {
	named, ok := namedSessions(root)
	if !ok {
		return 0
	}
	cut := now.AddDate(0, 0, -days)
	stale := func(p string, fi fs.FileInfo) bool {
		if fi.ModTime().After(cut) {
			return false
		}
		ids := sessionID.FindAllString(filepath.Base(p), -1)
		if len(ids) == 0 {
			return false
		}
		for _, id := range ids {
			if named[id] {
				return false
			}
		}
		return true
	}
	n := 0
	base := filepath.Join(root, "data", "agents", "config")
	sites, _ := os.ReadDir(base)
	for _, s := range sites {
		clis, _ := os.ReadDir(filepath.Join(base, s.Name()))
		for _, c := range clis {
			dir := filepath.Join(base, s.Name(), c.Name())
			// Claude Code: projects/<folder>/<id>.jsonl and <id>/.
			folders, _ := os.ReadDir(filepath.Join(dir, "projects"))
			for _, f := range folders {
				fdir := filepath.Join(dir, "projects", f.Name())
				ents, _ := os.ReadDir(fdir)
				for _, e := range ents {
					p := filepath.Join(fdir, e.Name())
					fi, err := os.Lstat(p)
					if err != nil || fi.Mode()&os.ModeSymlink != 0 {
						continue
					}
					if fi.IsDir() && !sessionID.MatchString(e.Name()) {
						continue
					}
					if !fi.IsDir() && !strings.HasSuffix(e.Name(), ".jsonl") {
						continue
					}
					if stale(p, fi) && os.RemoveAll(p) == nil {
						n++
					}
				}
			}
			// Codex: sessions/**/rollout-…-<id>.jsonl.
			_ = filepath.WalkDir(filepath.Join(dir, "sessions"), func(p string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() || !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".jsonl") {
					return nil
				}
				if fi, err := e.Info(); err == nil && stale(p, fi) && os.Remove(p) == nil {
					n++
				}
				return nil
			})
		}
	}
	return n
}
