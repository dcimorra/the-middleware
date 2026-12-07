package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/bundle"
)

// A prepared export is packed into a file on the site's node first and
// then downloaded through a link that carries its own token. The plain
// GET /sites/{domain}/export streams to whoever asks, which is what a
// script wants and what a browser tab handles; the panel installed on a
// phone did nothing with it. An app on the home screen does not download
// a link (an iPhone's does not at all), and until the first bytes were
// packed it had nothing to show either. So the panel asks the node to
// pack, shows how it goes, and offers a link that works without the
// panel's cookie: in the phone's own browser, or copied to another
// machine. The link lives an hour, then the file goes.

// exportLinkLife is how long a prepared export and its link last.
const exportLinkLife = time.Hour

// preparedExport is one site's export being packed into a file, or
// packed and waiting to be downloaded.
type preparedExport struct {
	ID      string    `json:"id"`
	Domain  string    `json:"domain"`
	Step    string    `json:"step"` // pack, ready
	Done    bool      `json:"done"`
	Error   string    `json:"error,omitempty"`
	Bytes   int64     `json:"bytes"`
	File    string    `json:"file,omitempty"`
	Started time.Time `json:"started"`
	Expires time.Time `json:"expires,omitempty"`
	// Path is the download's address on this node, under /api/v1, token
	// included; the panel puts the relay to this node in front of it.
	Path  string `json:"path,omitempty"`
	token string
}

func (s *Server) exportsFileDir() string {
	return filepath.Join(s.opts.Root, "data", "exports")
}

// registerExportLinks mounts the prepared exports.
func (s *Server) registerExportLinks(keeper bundle.Keeper) {
	s.Handle("POST", Prefix+"/sites/{domain}/export/prepare", "Pack the site's export into a file on this node and give a link to download it that needs no session (an hour): what the panel uses, since an app on a phone's home screen does not download a streamed link. GET says how it goes", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		src := s.exportSource(domain, keeper)
		if _, _, err := bundle.Plan(r.Context(), src); err != nil {
			return nil, Errorf(http.StatusConflict, "%v", err)
		}
		s.prunePrepared()
		s.exports.mu.Lock()
		if j := s.exports.prepared[domain]; j != nil && !j.Done {
			v := *j
			s.exports.mu.Unlock()
			return v, nil
		}
		var tok [24]byte
		_, _ = rand.Read(tok[:])
		job := &preparedExport{ID: newImportID(), Domain: domain, Step: "pack", Started: time.Now(), token: hex.EncodeToString(tok[:])}
		if s.exports.prepared == nil {
			s.exports.prepared = map[string]*preparedExport{}
		}
		if old := s.exports.prepared[domain]; old != nil {
			_ = os.RemoveAll(filepath.Join(s.exportsFileDir(), old.ID))
		}
		s.exports.prepared[domain] = job
		v := *job
		s.exports.mu.Unlock()
		go s.prepareExport(job, src)
		return v, nil
	})
	s.Handle("GET", Prefix+"/sites/{domain}/export/prepare", "How the site's prepared export goes: bytes packed, and once ready its file, its size and the path of its link", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		s.exports.mu.Lock()
		defer s.exports.mu.Unlock()
		j := s.exports.prepared[domain]
		if j == nil {
			return nil, Errorf(http.StatusNotFound, "no export of %s prepared here since this node started", domain)
		}
		return *j, nil
	})
	// Public: the token is the key, and it is the whole of it. It opens
	// one file for an hour, and nothing else.
	p := Prefix + "/exports/{id}/file"
	s.Public("GET", p)
	s.Handle("GET", p, "Download a prepared export with its link (?token=), without a session", func(w http.ResponseWriter, r *http.Request) (any, error) {
		path, name, err := s.preparedFile(r.PathValue("id"), r.URL.Query().Get("token"))
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.ServeFile(w, r, path)
		return Handled, nil
	})
	// The same link through this node, for an export prepared on another
	// one: the panel is this node's, and the phone's browser that opens
	// the link has no session to go through /nodes/{id}/api with.
	rp := Prefix + "/nodes/{node}/exports/{id}/file"
	s.Public("GET", rp)
	s.Handle("GET", rp, "Download an export prepared on another node of the network with its link (?token=), through this one, without a session", func(w http.ResponseWriter, r *http.Request) (any, error) {
		m, err := s.meshOf()
		if err != nil {
			return nil, err
		}
		x, ok := m.Member(r.PathValue("node"))
		if !ok || !importIDRe.MatchString(r.PathValue("id")) {
			return nil, Errorf(http.StatusNotFound, "no such export")
		}
		m.Proxy(x, "exports/"+r.PathValue("id")+"/file").ServeHTTP(w, r)
		return Handled, nil
	})
}

// preparedFile is a ready export's file, if token is its link's.
func (s *Server) preparedFile(id, token string) (string, string, error) {
	notFound := Errorf(http.StatusNotFound, "this export link is not valid (any more): prepare the export again")
	if !importIDRe.MatchString(id) || token == "" {
		return "", "", notFound
	}
	s.exports.mu.Lock()
	var job *preparedExport
	for _, j := range s.exports.prepared {
		if j.ID == id {
			job = j
		}
	}
	var v preparedExport
	if job != nil {
		v = *job
	}
	s.exports.mu.Unlock()
	if job == nil || !v.Done || v.Error != "" || time.Now().After(v.Expires) || subtle.ConstantTimeCompare([]byte(token), []byte(v.token)) != 1 {
		return "", "", notFound
	}
	return filepath.Join(s.exportsFileDir(), v.ID, v.File), v.File, nil
}

func (s *Server) prepareExport(job *preparedExport, src bundle.Source) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	defer os.RemoveAll(src.Scratch)
	set := func(f func(*preparedExport)) {
		s.exports.mu.Lock()
		f(job)
		s.exports.mu.Unlock()
	}
	dir := filepath.Join(s.exportsFileDir(), job.ID)
	name := exportFileName(job.Domain, job.Started)
	fail := func(err error) {
		_ = os.RemoveAll(dir)
		set(func(j *preparedExport) { j.Done, j.Error = true, err.Error() })
		s.emitMove("site.export_failed", job.Domain, "error", "export: "+err.Error(), nil)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(err)
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fail(err)
		return
	}
	counted := &countingWriter{w: f, n: func(n int) { set(func(j *preparedExport) { j.Bytes += int64(n) }) }}
	_, _, err = bundle.Write(ctx, counted, src)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fail(err)
		return
	}
	set(func(j *preparedExport) {
		j.Done, j.Step, j.File, j.Expires = true, "ready", name, time.Now().Add(exportLinkLife)
		j.Path = fmt.Sprintf("/exports/%s/file?token=%s", j.ID, j.token)
	})
	s.emitMove("site.exported", job.Domain, "", "export prepared for download", nil)
	time.AfterFunc(exportLinkLife+time.Minute, s.prunePrepared)
}

// prunePrepared throws away the prepared exports whose link expired, and
// files of earlier runs of this node that nothing knows of.
func (s *Server) prunePrepared() {
	now := time.Now()
	known := map[string]bool{}
	s.exports.mu.Lock()
	for d, j := range s.exports.prepared {
		if j.Done && (j.Error != "" || now.After(j.Expires)) {
			delete(s.exports.prepared, d)
			continue
		}
		known[j.ID] = true
	}
	s.exports.mu.Unlock()
	ents, _ := os.ReadDir(s.exportsFileDir())
	for _, e := range ents {
		if !e.IsDir() || known[e.Name()] {
			continue
		}
		info, err := e.Info()
		// A scratch folder of an export being written is named after
		// its site; it is the export's to remove, unless a crash left it.
		if err != nil || (!importIDRe.MatchString(e.Name()) && now.Sub(info.ModTime()) < 24*time.Hour) {
			continue
		}
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(s.exportsFileDir(), e.Name()))
	}
}
