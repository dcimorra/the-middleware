package chat

import (
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
)

// ErrNoCompact says a conversation cannot be compacted now: its agent has
// no compaction, or there is no session of its to compact yet.
var ErrNoCompact = errors.New("nothing to compact")

// Compact compacts the agent's session of the conversation name, the one
// its last agent answered in, as a turn of its own: the panel used to have
// only "/compact" typed as a message, which worked for Claude Code but
// showed nothing of what it did. The turn's agent side carries what it
// did (Turn.Compact) and agent.done says it too.
func (m *Manager) Compact(name string) (string, error) {
	c := m.load(name)
	return m.SendWith(name, "", SendOptions{Compact: true, Provider: c.Provider})
}

// CompactPlan is what the panel shows before and while a compaction runs.
type CompactPlan struct {
	// Can says the conversation's agent compacts and has a session to;
	// Why says why not.
	Can      bool   `json:"can"`
	Why      string `json:"why,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Before is the session's size as its last turn left it, in tokens,
	// and Window its model's window; 0 when unknown.
	Before int `json:"before"`
	Window int `json:"window,omitempty"`
	// Seconds is how long it should take: from this conversation's own
	// compactions when it has any, from the size otherwise.
	Seconds int `json:"seconds"`
	// Running is a compaction at work now, started at Started.
	Running bool      `json:"running,omitempty"`
	Started time.Time `json:"started,omitzero"`
}

// compactBase and compactRate guess a first compaction's time: the
// summary is a few thousand tokens written whatever the size, and reading
// the session adds a little per token.
const (
	compactBase = 25.0
	compactRate = 1.0 / 4000
)

// PlanCompact says whether name can be compacted and what to expect.
func (m *Manager) PlanCompact(name string) (CompactPlan, error) {
	if _, err := m.workdir(name); err != nil {
		return CompactPlan{}, err
	}
	c := m.load(name)
	p := CompactPlan{Provider: c.Provider, Before: c.Context, Window: c.Window}
	m.mu.Lock()
	if r := m.running[name]; r != nil && r.compact {
		p.Running, p.Started = true, r.started
	}
	m.mu.Unlock()
	if c.Provider == "" {
		p.Why = "the conversation has no agent session yet"
	} else if prov, err := m.opts.Registry.Get(c.Provider); err != nil {
		p.Why = err.Error()
	} else if _, ok := prov.(agent.Compacter); !ok {
		p.Why = c.Provider + " cannot compact a session"
	} else if session, _ := sessionFor(c, c.Provider); session == "" {
		p.Why = "the conversation has no " + c.Provider + " session yet"
	} else {
		p.Can = true
	}
	p.Seconds = estimateCompact(c)
	return p, nil
}

// estimateCompact is the seconds a compaction of c should take: its past
// compactions' pace when it has some, the default guess otherwise.
func estimateCompact(c Conversation) int {
	var secs, tokens float64
	for i, t := range c.Turns {
		// Only the answers to the command: one the CLI did by itself on
		// the way took as long as its whole turn (and turns saved before
		// Compaction.Auto carry that length).
		if i == 0 || c.Turns[i-1].Command != CommandCompact {
			continue
		}
		if t.Compact != nil && t.Compact.Before > 0 && t.Compact.Seconds > 0 {
			secs += t.Compact.Seconds
			tokens += float64(t.Compact.Before)
		}
	}
	size := float64(c.Context)
	if tokens > 0 && size > 0 {
		return int(math.Ceil(max(10, secs/tokens*size)))
	}
	return int(math.Ceil(compactBase + size*compactRate))
}

// Pin marks name a favourite, or takes the mark off.
func (m *Manager) Pin(name string, pinned bool) error {
	if _, err := m.workdir(name); err != nil {
		return err
	}
	if _, err := os.Stat(m.file(name)); err != nil {
		if _, id := split(name); id != "" {
			return fmt.Errorf("%s: no such conversation", name)
		}
	}
	// Under the lock: a turn ending writes the same file.
	m.mu.Lock()
	c := m.load(name)
	c.Pinned = pinned
	err := m.save(c)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.emit("chat.pinned", name, "", "", map[string]any{"pinned": pinned})
	return nil
}

// Clear empties name and keeps what makes it the conversation it is: its
// title, its sites, its mark as a favourite, its agent and model. The
// agent starts a new session at the next message. A group of sites made
// to be used again and again is emptied, not made again.
func (m *Manager) Clear(name string) error {
	if _, err := m.workdir(name); err != nil {
		return err
	}
	m.mu.Lock()
	if _, busy := m.running[name]; busy {
		m.mu.Unlock()
		return ErrBusy
	}
	if _, err := os.Stat(m.file(name)); err != nil {
		m.mu.Unlock()
		if _, id := split(name); id != "" {
			return fmt.Errorf("%s: no such conversation", name)
		}
		return nil
	}
	c := m.load(name)
	c.Turns, c.SessionID, c.Sessions, c.Context = []Turn{}, "", nil, 0
	c.Cleared = time.Now()
	err := m.save(c)
	_ = os.Remove(m.queuePath(name))
	m.removeUploads(name)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.emit("chat.cleared", name, "", "conversation emptied", nil)
	return nil
}

// kept says a conversation stays listed with no message: a favourite, or
// one emptied on purpose.
func kept(c Conversation) bool { return c.Pinned || !c.Cleared.IsZero() }
