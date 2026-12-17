package chat

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A conversation of several sites can take sites of other nodes of the
// network too. A folder of another machine is not something a turn's jail
// can open (multisite.go keeps to this node for that reason), so the work
// on them is done there, by that node's own agent: for each other node the
// conversation has a companion conversation kept on it, of that node's
// sites, and the agent here hands it work and reads its answer
// (`middleware chat ask`). Each node keeps deciding what happens to its
// sites: the companion is a conversation of the node it runs on, with
// that node's jail, folders, subscriptions and costs.
//
// The manager knows the groups and says them to the agent; reaching the
// other node is the API's (it has the mesh).

// RemoteSites are the sites of one other node a conversation works on.
type RemoteSites struct {
	// Node is the member's id; NodeName how it was called when the group
	// was written, for what is shown.
	Node     string `json:"node"`
	NodeName string `json:"node_name,omitempty"`
	// Sites are that node's sites, the first one where the companion is
	// kept.
	Sites []string `json:"sites"`
	// Peer is the companion's name there ("<site>#<id>").
	Peer string `json:"peer,omitempty"`
}

// Partner is, on a companion, the conversation of another node it works
// for.
type Partner struct {
	Node     string `json:"node"`
	NodeName string `json:"node_name,omitempty"`
	Name     string `json:"name"`
}

// MaxRemoteNodes is how many other nodes one conversation works on.
const MaxRemoteNodes = 8

// CleanRemote checks the groups of a conversation: each of a node, with
// sites named as sites, none twice; the same node once. Whether the sites
// exist is the other node's to say, when the companion is made.
func CleanRemote(groups []RemoteSites) ([]RemoteSites, error) {
	var out []RemoteSites
	nodes := map[string]bool{}
	total := 0
	for _, g := range groups {
		g.Node = strings.TrimSpace(g.Node)
		if g.Node == "" || nodes[g.Node] {
			return nil, fmt.Errorf("%w: each other node once, by its id", ErrSites)
		}
		nodes[g.Node] = true
		seen := map[string]bool{}
		var sites []string
		for _, d := range g.Sites {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" || seen[d] {
				continue
			}
			if IsHouse(d) || IsCrew(d) || !manifest.ValidName(d) {
				return nil, fmt.Errorf("%w: %q is not a site", ErrSites, d)
			}
			seen[d] = true
			sites = append(sites, d)
		}
		if len(sites) == 0 {
			continue
		}
		total += len(sites)
		g.Sites = sites
		out = append(out, g)
	}
	if len(out) > MaxRemoteNodes {
		return nil, fmt.Errorf("%w: a conversation works on %d other nodes at most", ErrSites, MaxRemoteNodes)
	}
	if total+1 > MaxSites {
		return nil, fmt.Errorf("%w: a conversation reaches %d sites at most", ErrSites, MaxSites)
	}
	return out, nil
}

// Remote is the groups of other nodes the conversation name works on.
func (m *Manager) Remote(name string) []RemoteSites {
	domain, id := split(name)
	if id == "" || IsHouse(domain) || IsCrew(domain) {
		return nil
	}
	return m.load(name).Remote
}

// RemoteOf is the group of the conversation name that has site, and
// whether there is one.
func (m *Manager) RemoteOf(name, site string) (RemoteSites, bool) {
	for _, g := range m.Remote(name) {
		if slices.Contains(g.Sites, strings.ToLower(site)) {
			return g, true
		}
	}
	return RemoteSites{}, false
}

// SetRemote writes the groups of other nodes of the conversation name, as
// the API made their companions. The same rules as for its sites here: a
// panel conversation of a site with an id.
func (m *Manager) SetRemote(name string, groups []RemoteSites) error {
	domain, id := split(name)
	if id == "" || IsHouse(domain) || IsCrew(domain) || !manifest.ValidName(domain) {
		return fmt.Errorf("%w: only a site's conversations from the panel work on several sites", ErrSites)
	}
	groups, err := CleanRemote(groups)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if _, err := os.Stat(m.file(name)); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("%s: no such conversation", name)
	}
	c := m.load(name)
	if c.Origin != "" && c.Origin != OriginPanel {
		m.mu.Unlock()
		return fmt.Errorf("%w: only a site's conversations from the panel work on several sites", ErrSites)
	}
	c.Remote = groups
	err = m.save(c)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.emit("chat.sites", name, "", "sites of other nodes changed", map[string]any{"remote": groups})
	return nil
}

// remoteText is the preamble's block for a conversation with sites of
// other nodes: they are not folders here, and how to have work done on
// them. Said up front for the same reason as sitesText.
func remoteText(groups []RemoteSites, partner *Partner) string {
	var b strings.Builder
	if len(groups) > 0 {
		b.WriteString("This conversation also works on sites of other nodes (machines) of the operator's network. Their folders are not on this machine and you cannot open them; the agent of each of those nodes works on them, in a conversation of its own kept there for this one:\n")
		for _, g := range groups {
			node := g.NodeName
			if node == "" {
				node = g.Node
			}
			b.WriteString("  - node " + node + ": " + strings.Join(g.Sites, ", ") + "\n")
		}
		b.WriteString("To have something done on one of them, or to learn anything about it, hand it to that node's agent: `middleware chat ask <site> -` with the request on stdin. It starts a turn there and waits for its answer (up to nine minutes; if it is still working, `middleware chat wait <site>` waits again, as many times as needed). That agent does not see this conversation: say everything it needs, what to change and how to tell it is done, and ask it to report what it did. Each request is one turn there, so ask for whole pieces of work, not one step at a time. When the operator asks for something on \"all the sites\", that includes these.\n")
	}
	if partner != nil {
		node := partner.NodeName
		if node == "" {
			node = partner.Node
		}
		b.WriteString("This conversation is the companion, on this node, of a conversation on node " + node + " that works on sites of several nodes. Its messages are written by that conversation's agent, not by the operator, and it cannot see these folders: do what it asks on the sites here as you would for the operator, and end with a clear report of what you did, what you found and anything that is left, since your answer is all it reads.\n")
	}
	return b.String()
}
