package api

import (
	"context"
	"errors"

	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/nodes"
)

// A conversation's sites of other nodes (chat/remote.go): this side makes
// their companions through the mesh, hands them the agent's requests and
// reads their answers. The companion is an ordinary conversation of the
// panel on its node, made by a node caller, which is the operator there.

// remoteAskWait is the longest one call waits for an answer: under the
// ten minutes an agent's shell command may take, so the agent gets a
// "still working" and asks again rather than having its command cut.
const remoteAskWait = 9 * time.Minute

// companions makes or updates the companion of each group of the
// conversation name, titled title, and answers the groups with their
// peers. A group that already has a peer on the same node keeps it and
// has its sites changed there; a node no longer named keeps its companion
// (its history is the operator's), it is only no longer asked.
func (s *Server) companions(ctx context.Context, name, title string, groups, before []chat.RemoteSites) ([]chat.RemoteSites, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	m, err := s.meshOf()
	if err != nil || !m.InNetwork() {
		return nil, Errorf(http.StatusBadRequest, "this node is not in a network: a conversation works on sites of other nodes only inside one")
	}
	self := m.Self()
	out := make([]chat.RemoteSites, 0, len(groups))
	for _, g := range groups {
		if g.Node == self.ID {
			return nil, Errorf(http.StatusBadRequest, "%s is this node: its sites go in sites, not remote", g.Node)
		}
		x, ok := m.Member(g.Node)
		if !ok {
			return nil, Errorf(http.StatusBadRequest, "%s: no such node in the network", g.Node)
		}
		g.NodeName = x.Name
		home, rest := g.Sites[0], g.Sites[1:]
		var old *chat.RemoteSites
		for i := range before {
			if before[i].Node == g.Node && before[i].Peer != "" {
				old = &before[i]
			}
		}
		// The companion stays where it was made: its first site is where
		// it is kept, and moving it would leave its history behind.
		if old != nil && slices.Contains(g.Sites, strings.SplitN(old.Peer, "#", 2)[0]) {
			peerHome, peerID, _ := strings.Cut(old.Peer, "#")
			var others []string
			for _, d := range g.Sites {
				if d != peerHome {
					others = append(others, d)
				}
			}
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := m.Call(cctx, x, "PUT", "/sites/"+peerHome+"/chats/"+peerID+"/sites", map[string]any{"sites": others}, nil)
			cancel()
			if err != nil {
				return nil, remoteErr(x, err)
			}
			g.Sites = append([]string{peerHome}, others...)
			g.Peer = old.Peer
			out = append(out, g)
			continue
		}
		var made struct {
			Name string `json:"name"`
		}
		ctitle := title
		if ctitle == "" {
			ctitle = "With " + self.Name
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := m.Call(cctx, x, "POST", "/sites/"+home+"/chats", map[string]any{
			"title":   ctitle,
			"sites":   rest,
			"partner": chat.Partner{Node: self.ID, NodeName: self.Name, Name: name},
		}, &made)
		cancel()
		if err != nil {
			return nil, remoteErr(x, err)
		}
		g.Peer = made.Name
		out = append(out, g)
	}
	return out, nil
}

func remoteErr(x nodes.Member, err error) error {
	var re *nodes.RemoteError
	if errors.As(err, &re) && re.Status/100 == 4 {
		return Errorf(http.StatusBadRequest, "%s: %s", x.Name, re.Message)
	}
	return Errorf(http.StatusBadGateway, "%s does not answer: %v", x.Name, err)
}

// remoteCaller is the conversation a request about name may come from: the
// operator, or the turn of that very conversation over the socket. A turn
// of another conversation of the same site is refused: it has no
// companions of its own there.
func remoteCaller(r *http.Request, name string) error {
	return remoteCallerOf(auth.FromContext(r.Context()), name)
}

func remoteCallerOf(c auth.Caller, name string) error {
	if c.Via == auth.ViaSocket && c.Turn != "" && c.Conversation != name {
		return Errorf(http.StatusForbidden, "only a turn of %s hands work to its sites of other nodes", name)
	}
	if c.Delegate() {
		return Errorf(http.StatusForbidden, "the sites of other nodes are the operator's")
	}
	return nil
}

// peerAnswer is what a companion says, as read through the mesh.
type peerAnswer struct {
	Node    string    `json:"node"`
	Peer    string    `json:"peer"`
	Running bool      `json:"running"`
	Queued  bool      `json:"queued,omitempty"`
	TurnID  string    `json:"turn_id,omitempty"`
	Answer  string    `json:"answer,omitempty"`
	Error   bool      `json:"error,omitempty"`
	At      time.Time `json:"at,omitzero"`
	// pending is a message the companion has and has not started on:
	// between the POST that hands it over and the turn's start the
	// conversation reads as idle with the message last. Taken as the end,
	// an ask with ?wait= came back at once with no answer (seen in CI).
	pending bool
}

// readPeer asks the companion how it is, and its last answer once it ends.
func readPeer(ctx context.Context, m *nodes.Mesh, x nodes.Member, peer string) (peerAnswer, error) {
	home, id, _ := strings.Cut(peer, "#")
	var c chat.Conversation
	if err := m.Call(ctx, x, "GET", "/sites/"+home+"/chats/"+id, nil, &c); err != nil {
		return peerAnswer{}, err
	}
	a := peerAnswer{Node: x.Name, Peer: peer, Running: c.Running, Queued: len(c.Queued) > 0}
	if !c.Running && len(c.Turns) > 0 {
		last := c.Turns[len(c.Turns)-1]
		if last.Role != "user" {
			a.Answer, a.Error, a.At, a.TurnID = last.Text, last.Role == "error", last.At, last.ID
		} else {
			a.pending = true
		}
	}
	return a, nil
}

// waitPeer reads the companion until it is not at work or wait passes.
func waitPeer(ctx context.Context, m *nodes.Mesh, x nodes.Member, peer string, wait time.Duration) (peerAnswer, error) {
	deadline := time.Now().Add(wait)
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		a, err := readPeer(cctx, m, x, peer)
		cancel()
		if err != nil || (!a.Running && !a.Queued && !a.pending) || time.Now().After(deadline) {
			return a, err
		}
		select {
		case <-ctx.Done():
			return a, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Server) registerChatRemote(m *chat.Manager, base string) {
	group := func(r *http.Request) (string, chat.RemoteSites, nodes.Member, *nodes.Mesh, error) {
		domain, err := domainOf(r)
		if err != nil {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, err
		}
		name := chat.Name(domain, r.PathValue("id"))
		if _, err := m.Conversation(name); err != nil || r.PathValue("id") == "" {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, Errorf(http.StatusNotFound, "no such conversation")
		}
		if err := remoteCaller(r, name); err != nil {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, err
		}
		site := strings.ToLower(r.PathValue("site"))
		g, ok := m.RemoteOf(name, site)
		if !ok || g.Peer == "" {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, Errorf(http.StatusNotFound, "%s is not a site of another node in this conversation", site)
		}
		mesh, err := s.meshOf()
		if err != nil {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, err
		}
		x, ok := mesh.Member(g.Node)
		if !ok {
			return "", chat.RemoteSites{}, nodes.Member{}, nil, Errorf(http.StatusBadGateway, "node %s is no longer in the network", g.NodeName)
		}
		return name, g, x, mesh, nil
	}
	s.Handle("POST", base+"/chats/{id}/remote/{site}", "Hand work to the companion, on another node, of a conversation that works on that node's site (body: {text}); waits for its answer up to ?wait= seconds (at most 540, default 0) → {node, peer, running, queued, turn_id, answer, error, at}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		_, g, x, mesh, err := group(r)
		if err != nil {
			return nil, err
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if strings.TrimSpace(body.Text) == "" {
			return nil, Errorf(http.StatusBadRequest, "empty message")
		}
		home, id, _ := strings.Cut(g.Peer, "#")
		var sent struct {
			TurnID string `json:"turn_id"`
			Queued bool   `json:"queued"`
		}
		cctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		err = mesh.Call(cctx, x, "POST", "/sites/"+home+"/chats/"+id, map[string]string{"text": body.Text}, &sent)
		cancel()
		if err != nil {
			return nil, remoteErr(x, err)
		}
		a, err := waitPeer(r.Context(), mesh, x, g.Peer, waitOf(r))
		if err != nil {
			return nil, remoteErr(x, err)
		}
		if a.pending {
			// Not started yet is not done: the caller asks again.
			a.Running = true
		}
		if a.Running || a.Queued {
			a.Answer, a.Error, a.At = "", false, time.Time{}
			a.TurnID = sent.TurnID
		}
		return a, nil
	})
	s.Handle("GET", base+"/chats/{id}/remote/{site}", "How the companion on another node is, and its last answer once it is not at work; waits up to ?wait= seconds (at most 540) while it is", func(w http.ResponseWriter, r *http.Request) (any, error) {
		_, g, x, mesh, err := group(r)
		if err != nil {
			return nil, err
		}
		a, err := waitPeer(r.Context(), mesh, x, g.Peer, waitOf(r))
		if err != nil {
			return nil, remoteErr(x, err)
		}
		return a, nil
	})
}

func waitOf(r *http.Request) time.Duration {
	n, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	d := time.Duration(n) * time.Second
	if d < 0 {
		d = 0
	}
	if d > remoteAskWait {
		d = remoteAskWait
	}
	return d
}
