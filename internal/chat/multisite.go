package chat

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A conversation of several sites is one of the panel's conversations of
// a site (its first site: where it is kept, listed, costed and run) that
// also reaches the other sites the operator chose when opening it: their
// folders are open in its jail to read and write like its own, and the
// house's commands take their names as they take its own. An operator
// with a site, its API and two verticals of it wrote the same thing four
// times in four conversations; here it is written once.
//
// It is the operator's decision, not a site's: the list is in the
// conversation's file, under data/chat, which no site's agent can reach,
// and only the panel's own conversations take one. A site's code opening
// a conversation through its door never names other sites, and no
// manifest field does either (guests is the way a site lets another in,
// decided by the site that is entered).
//
// The sites are of the node the conversation runs on: a folder of another
// machine is not a mount, and the turn's commands talk to this node's
// supervisor only.

// MaxSites is how many sites one conversation reaches, its first included.
const MaxSites = 20

// ErrSites is a list of sites a conversation cannot take.
var ErrSites = errors.New("sites")

// cleanSites checks the other sites of a conversation of domain: each a
// site of this node, none twice and none the first.
func (m *Manager) cleanSites(domain string, sites []string) ([]string, error) {
	var out []string
	seen := map[string]bool{domain: true}
	for _, d := range sites {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		if IsHouse(d) || IsCrew(d) || !manifest.ValidName(d) {
			return nil, fmt.Errorf("%w: %q is not a site", ErrSites, d)
		}
		if _, err := m.workdir(d); err != nil {
			return nil, fmt.Errorf("%w: %s is not a site of this node", ErrSites, d)
		}
		out = append(out, d)
	}
	if len(out)+1 > MaxSites {
		return nil, fmt.Errorf("%w: a conversation reaches %d sites at most", ErrSites, MaxSites)
	}
	sort.Strings(out)
	return out, nil
}

// Reach is the other sites the conversation name reaches now, beside its
// first: the ones it was opened with that are still sites of this node.
// One deleted or moved away since is left out, not an error: the rest of
// the conversation still works.
func (m *Manager) Reach(name string) []string {
	domain, id := split(name)
	if id == "" || IsHouse(domain) || IsCrew(domain) || !manifest.ValidName(domain) {
		return nil
	}
	c := m.load(name)
	if c.Origin == OriginSingularity {
		// Not a list in its file: the copies its mission names today,
		// one it made a moment ago included.
		m.mu.Lock()
		copies := m.opts.Copies
		m.mu.Unlock()
		if copies == nil {
			return nil
		}
		var out []string
		for _, d := range copies(domain) {
			if d == domain || !manifest.ValidName(d) {
				continue
			}
			if _, err := m.workdir(d); err == nil {
				out = append(out, d)
			}
		}
		return out
	}
	if c.Origin != "" && c.Origin != OriginPanel {
		return nil
	}
	var out []string
	for _, d := range c.Sites {
		if d == domain || !manifest.ValidName(d) {
			continue
		}
		if _, err := m.workdir(d); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// Sites is every site the conversation name works on, its first one
// first; a conversation of one site is that site alone.
func (m *Manager) Sites(name string) []string {
	domain, _ := split(name)
	return append([]string{domain}, m.Reach(name)...)
}

// openSites opens the other sites' folders in a turn's jail, writable,
// and lends it their logs to read, as its own site's are.
func (m *Manager) openSites(j *agent.Jail, sites []string) {
	for _, d := range sites {
		j.Share(filepath.Join(m.opts.Root, "sites", d))
		if logs := agent.OwnLogs(m.opts.Root, d); logs != "" {
			j.Lend(logs)
		}
	}
}

// sitesText is the preamble's block for a conversation that reaches other
// sites. Said by name and up front: the paragraph before tells the agent
// every other site is off limits, and without this an agent asked to
// change the API beside the site answered that it could not see it.
func sitesText(root, domain string, sites []string) string {
	if len(sites) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("This conversation works on several sites of this machine at once: the operator opened it for " + domain + " and also for " + strings.Join(sites, ", ") + ". They are the exception to \"other sites are off limits\", and each is yours as " + domain + " is:\n")
	for _, d := range sites {
		dir := filepath.Join(root, "sites", d)
		line := "  - " + d + ": its folder " + dir + " (its manifest is " + filepath.Join(dir, manifest.FileName) + ") is yours to read and edit"
		if logs := agent.OwnLogs(root, d); logs != "" {
			line += ", its logs are in " + logs + " to read"
		}
		b.WriteString(line + ", and every `middleware` command listed above takes its name in place of " + domain + ".\n")
	}
	b.WriteString("Your working directory is " + domain + "'s folder; use absolute paths, or cd, for the others. A change asked for \"every site\" or \"all of them\" means each of these. Each site keeps its own manifest, process, deployments and repositories: a deployment or a restart is of the site it names. When the manifest of one of them names its GitHub repository, `git push` from its folder works as it does from " + domain + "'s.\n")
	return b.String()
}

// SetSites changes the other sites the conversation name works on: the
// operator found, halfway through a conversation of a site and its API,
// that the change also needed a vertical, and a new conversation meant
// telling the agent everything again. The same rules as when it was
// opened (cleanSites); an empty list makes it a conversation of its first
// site alone. A turn at work keeps the folders it started with: the jail
// is made when a turn starts, so the change reaches the next message,
// whose preamble names the sites anew.
func (m *Manager) SetSites(name string, sites []string) ([]string, error) {
	domain, id := split(name)
	if id == "" || IsHouse(domain) || IsCrew(domain) || !manifest.ValidName(domain) {
		return nil, fmt.Errorf("%w: only a site's conversations from the panel work on several sites", ErrSites)
	}
	clean, err := m.cleanSites(domain, sites)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if _, err := os.Stat(m.file(name)); err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("%s: no such conversation", name)
	}
	c := m.load(name)
	if c.Origin != "" && c.Origin != OriginPanel {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: only a site's conversations from the panel work on several sites", ErrSites)
	}
	before := c.Sites
	c.Sites = clean
	err = m.save(c)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if clean == nil {
		clean = []string{}
	}
	m.emit("chat.sites", name, "", "sites: "+strings.Join(append([]string{domain}, clean...), ", "), map[string]any{"sites": clean, "before": before})
	return clean, nil
}
