package chat

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A conversation of several sites can have several threads: the operator
// kept one going on a change to a site, its API and two verticals of it,
// and wanted to start something else on the same four sites without
// losing that one or choosing the four again. A thread is an ordinary
// conversation of the panel, with its own turns, session and costs, kept
// in the same site and working on the same sites; what makes them one
// conversation is Thread, the id of the group's first one, written on
// every other.
//
// The sites belong to the group, not to a thread: changing them from any
// thread changes them for all of them (the API makes a new companion on
// each other node for each thread, since a companion follows one
// conversation's turns). The first thread can be deleted like any other:
// the group keeps its id as its name, it is only a key.

// ErrThread is a thread that cannot be opened or closed.
var ErrThread = errors.New("thread")

// groupOf is the id that names the group of c: its Thread, or its own id
// on the first one.
func groupOf(c Conversation) string {
	if c.Thread != "" {
		return c.Thread
	}
	return c.ID
}

// threadable says whether c can have threads: a panel conversation of a
// site, with an id, that works on other sites, and not a companion (its
// threads are made by the conversation it works for, on its node).
func threadable(c Conversation) bool {
	if c.ID == "" || c.Partner != nil || IsHouse(c.Domain) || IsCrew(c.Domain) || !manifest.ValidName(c.Domain) {
		return false
	}
	if c.Origin != "" && c.Origin != OriginPanel {
		return false
	}
	return len(c.Sites) > 0 || len(c.Remote) > 0
}

// NewThread opens another thread of the conversation name: a conversation
// of the same site, the same sites of this node and the same agent and
// model, with no turns. Its sites of other nodes are the API's to add
// (SetRemote), each through a companion of its own. title may be empty:
// the first message names it then.
func (m *Manager) NewThread(name, title string) (string, error) {
	domain, id := split(name)
	if id == "" {
		return "", fmt.Errorf("%w: only a conversation of several sites has threads", ErrThread)
	}
	m.mu.Lock()
	_, err := os.Stat(m.file(name))
	c := m.load(name)
	m.mu.Unlock()
	if err != nil {
		return "", fmt.Errorf("%s: no such conversation", name)
	}
	if !threadable(c) {
		return "", fmt.Errorf("%w: only a conversation of several sites has threads", ErrThread)
	}
	sites, err := m.cleanSites(domain, m.Reach(name))
	if err != nil {
		return "", err
	}
	nid := newID()
	t := Conversation{Domain: domain, ID: nid, Origin: OriginPanel, Title: strings.TrimSpace(title), Sites: sites, Thread: groupOf(c), Provider: c.Provider, Model: c.Model, Created: time.Now(), Turns: []Turn{}}
	if err := os.MkdirAll(filepath.Dir(m.file(Name(domain, nid))), 0o700); err != nil {
		return "", err
	}
	if err := m.save(t); err != nil {
		return "", err
	}
	out := Name(domain, nid)
	m.emit("chat.thread", name, "", "new thread "+out, map[string]any{"thread": out})
	return out, nil
}

// ThreadNames is every conversation of the group of name, its own name
// included, with or without messages: what a change of the group's sites
// reaches.
func (m *Manager) ThreadNames(name string) []string {
	domain, id := split(name)
	if id == "" {
		return []string{name}
	}
	g := groupOf(m.load(name))
	dir := filepath.Join(m.opts.Root, "data", "chat", domain)
	ents, _ := os.ReadDir(dir)
	out := []string{}
	for _, e := range ents {
		tid, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || tid == "" || !validID(tid) {
			continue
		}
		// From the lists' cache: a site whose code opens a conversation
		// per visitor has hundreds of them, and this is asked on every
		// read of a conversation of several sites.
		sm, ok := m.listed(filepath.Join(dir, e.Name()), Name(domain, tid))
		if !ok || sm.Partner != nil || (sm.Origin != OriginPanel && sm.Origin != "") {
			continue
		}
		sg := sm.Thread
		if sg == "" {
			sg = tid
		}
		if sg == g {
			out = append(out, Name(domain, tid))
		}
	}
	if len(out) == 0 {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Threads is the threads of the group of name as the panel shows them
// beside the conversation, the oldest first so each keeps its place: the
// ones with messages, at work or kept, and name itself even when it has
// none yet (it was opened a moment ago).
func (m *Manager) Threads(name string) []Summary {
	domain, id := split(name)
	if id == "" {
		return nil
	}
	dir := filepath.Join(m.opts.Root, "data", "chat", domain)
	var out []Summary
	for _, tn := range m.ThreadNames(name) {
		_, tid := split(tn)
		sm, ok := m.listed(filepath.Join(dir, tid+".json"), tn)
		if !ok {
			continue
		}
		sm.Running = m.Running(tn)
		if tn != name && sm.Turns == 0 && !sm.Running && !sm.Pinned && sm.Cleared.IsZero() {
			continue
		}
		out = append(out, sm)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// DeleteThread forgets one thread of a group that has others: the group
// goes on in them. The last one is deleted as any conversation is, from
// its own menu, not as a thread.
func (m *Manager) DeleteThread(name string) error {
	_, id := split(name)
	if id == "" {
		return fmt.Errorf("%w: only a conversation of several sites has threads", ErrThread)
	}
	if len(m.ThreadNames(name)) < 2 {
		return fmt.Errorf("%w: it is the conversation's only thread", ErrThread)
	}
	if m.Running(name) {
		return ErrBusy
	}
	m.mu.Lock()
	err := os.Remove(m.file(name))
	m.mu.Unlock()
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s: no such conversation", name)
		}
		return err
	}
	m.removeUploads(name)
	m.emit("chat.thread", name, "", "thread deleted", map[string]any{"deleted": true})
	return nil
}
