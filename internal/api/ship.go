package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/sites"
)

// A site's code can be made outside the house, by an AI app (Claude
// Code) or a person on their own machine, and only put online here: the
// house takes the folder and serves it, instead of its own agent writing
// every line, so the work happens where the AI already is. Two ways in:
//
//   - POST /sites/{domain}/ship: a .tar.gz laid over the site's folder,
//     with the API's own token (what the MCP tools use, file by file
//     through /upload, or whole through this).
//   - A ship link (POST /sites/{domain}/ship/link): the same, for an
//     hour, with a token of its own in the address, so a shell that has
//     no token of the panel's (Claude Code's Bash, curl on a laptop)
//     sends the folder in one request: `tar czf - . | curl --data-binary
//     @- <link>`. The link opens that site's shipments and nothing else.

// shipLinkLife is how long a ship link works.
const shipLinkLife = time.Hour

type shipLink struct {
	id, token, domain, path string
	restart                 bool
	expires                 time.Time
}

type shipLinks struct {
	mu    sync.Mutex
	links map[string]*shipLink
}

func (s *Server) registerShip() {
	p := Prefix + "/sites"
	s.Handle("POST", p+"/{domain}/ship", "Lay a folder made elsewhere over the site's (raw body: a .tar.gz of it; ?path= a folder of the site to lay it in, the site's own by default; ?restart=1 starts a new generation after): what the archive carries replaces what is there under the same name, the rest stays (a site's runtime data is not in a folder made elsewhere). A site.json at its root is checked as every manifest write is. Links in the archive are left out", s.sitesShip)
	s.Handle("POST", p+"/{domain}/ship/link", "A link that ships a folder into the site for an hour without a session (?path=, ?restart=1 as for /ship): a shell with no token of the panel's sends a folder with `tar czf - . | curl --data-binary @- <link>`", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		m, err := s.sitesManager()
		if err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		if _, err := m.Get(domain); err != nil {
			return nil, err
		}
		var id, tok [16]byte
		_, _ = rand.Read(id[:])
		_, _ = rand.Read(tok[:])
		l := &shipLink{id: hex.EncodeToString(id[:]), token: hex.EncodeToString(tok[:]), domain: domain, path: r.URL.Query().Get("path"), restart: isTrue(r.URL.Query().Get("restart")), expires: time.Now().Add(shipLinkLife)}
		s.ships.mu.Lock()
		if s.ships.links == nil {
			s.ships.links = map[string]*shipLink{}
		}
		for k, v := range s.ships.links {
			if time.Now().After(v.expires) {
				delete(s.ships.links, k)
			}
		}
		s.ships.links[l.id] = l
		s.ships.mu.Unlock()
		return map[string]any{"id": l.id, "domain": domain, "expires": l.expires, "path": Prefix + "/ship/" + l.id + "?token=" + l.token}, nil
	})
	// Public: the token in the address is the key, and it opens one
	// site's shipments for an hour. The link is reused within its hour, since
	// a folder is shipped again after every change.
	lp := Prefix + "/ship/{id}"
	s.Public("POST", lp)
	s.Handle("POST", lp, "Ship a folder into a site with a ship link (?token=), without a session", func(w http.ResponseWriter, r *http.Request) (any, error) {
		s.ships.mu.Lock()
		l := s.ships.links[r.PathValue("id")]
		s.ships.mu.Unlock()
		if l == nil || time.Now().After(l.expires) || subtle.ConstantTimeCompare([]byte(l.token), []byte(r.URL.Query().Get("token"))) != 1 {
			return nil, Errorf(http.StatusNotFound, "no such ship link, or it has expired: ask for another")
		}
		q := url.Values{"path": {l.path}}
		if l.restart {
			q.Set("restart", "1")
		}
		r.URL.RawQuery = q.Encode()
		r.SetPathValue("domain", l.domain)
		return s.sitesShip(w, r)
	})
	// The same link through this node, for a site on another one: the AI
	// reaches this panel, not the other node's.
	rp := Prefix + "/nodes/{node}/ship/{id}"
	s.Public("POST", rp)
	s.Handle("POST", rp, "Ship a folder into a site of another node of the network with its ship link (?token=), through this one, without a session", func(w http.ResponseWriter, r *http.Request) (any, error) {
		m, err := s.meshOf()
		if err != nil {
			return nil, err
		}
		x, ok := m.Member(r.PathValue("node"))
		if !ok {
			return nil, Errorf(http.StatusNotFound, "no such node")
		}
		m.Proxy(x, "ship/"+url.PathEscape(r.PathValue("id"))).ServeHTTP(w, r)
		return Handled, nil
	})
}

func (s *Server) sitesShip(w http.ResponseWriter, r *http.Request) (any, error) {
	m, err := s.sitesManager()
	if err != nil {
		return nil, err
	}
	domain, err := domainOf(r)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	rep, err := m.Ship(r.Context(), domain, q.Get("path"), http.MaxBytesReader(w, r.Body, sites.MaxUpload+1))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"files": rep.Files, "dirs": rep.Dirs, "bytes": rep.Bytes}
	if len(rep.Skipped) > 0 {
		out["skipped"] = rep.Skipped
	}
	if rep.Manifest != nil {
		// Checked here and not before the files go in: the archive is
		// read once, as it streams. A refused manifest leaves the files
		// in and the site on the manifest it had, and says so.
		err := s.checkDelegateManifest(r, domain, rep.Manifest)
		if err == nil {
			err = s.checkPorts(r, domain, rep.Manifest)
		}
		if err == nil {
			err = m.WriteFile(domain, manifest.FileName, rep.Manifest)
		}
		if err != nil {
			return nil, Errorf(http.StatusUnprocessableEntity, "%d files are in, but the site.json the archive carried was refused, and the site keeps the one it had: %v", rep.Files, err)
		}
		s.ownerWrote(r, domain)
		out["manifest"] = true
	}
	if isTrue(q.Get("restart")) {
		if err := m.Restart(r.Context(), domain); err != nil {
			out["restart_error"] = err.Error()
		} else {
			out["restarted"] = true
		}
	}
	return out, nil
}
