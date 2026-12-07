package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/bundle"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/nodes"
	"github.com/dcimorra/the-middleware/internal/sites"
	"github.com/dcimorra/the-middleware/internal/tasks"
)

// A site's export is one .tar.gz (internal/bundle) that another node
// imports as a test copy of the site under a name of its own. It reaches
// the other node in one of two ways: the browser downloads it here and
// uploads it there, or this node streams it there over the mesh.
//
// The upload is in pieces, each a PUT at its offset: a panel behind a
// proxy that takes at most 100 MB a request (Cloudflare's free plan) sent
// the first exports whole and got a 413 for any site with a database. The
// mesh has no such limit and sends the export in one piece, as it is
// packed.
//
// An import runs on its own, not inside a request, for the reason a
// received site's install does (prepare.go): unpacking and installing a
// large site takes longer than any request between two machines lives.

// importJob is one import on this node, from the first byte received to
// the site in place.
type importJob struct {
	ID string `json:"id"`
	// Size is the export's size when the uploader said it (the browser
	// does); 0 is unknown (the mesh streams).
	Size     int64          `json:"size,omitempty"`
	Received int64          `json:"received"`
	Header   *bundle.Header `json:"header,omitempty"`
	// Step is where it is: upload, unpack, install, place, deploy, done.
	Step    string    `json:"step"`
	Started bool      `json:"started"`
	Done    bool      `json:"done"`
	Error   string    `json:"error,omitempty"`
	Name    string    `json:"name,omitempty"`
	Created time.Time `json:"created"`
	// Password is the copy's own, when the house gave it one: shown to
	// whoever reads the job, as a new test copy's is once.
	Password   string   `json:"password,omitempty"`
	Notes      []string `json:"notes,omitempty"`
	Publishing bool     `json:"publishing,omitempty"`
	Deploying  bool     `json:"deploying,omitempty"`
	Installed  string   `json:"installed,omitempty"`

	mu sync.Mutex
	// up is held by the piece being written, so two do not interleave,
	// while mu stays free for whoever asks how the upload goes.
	up sync.Mutex
}

func (j *importJob) view() importJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	return importJob{ID: j.ID, Size: j.Size, Received: j.Received, Header: j.Header, Step: j.Step, Started: j.Started, Done: j.Done, Error: j.Error,
		Name: j.Name, Created: j.Created, Password: j.Password, Notes: j.Notes, Publishing: j.Publishing, Deploying: j.Deploying, Installed: j.Installed}
}

func (j *importJob) set(f func(*importJob)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f(j)
}

// exportSend is this node streaming one of its sites to another.
type exportSend struct {
	Node    string    `json:"node"`
	Name    string    `json:"name,omitempty"`
	Step    string    `json:"step"` // pack, start, done
	Done    bool      `json:"done"`
	Error   string    `json:"error,omitempty"`
	Import  string    `json:"import,omitempty"`
	Bytes   int64     `json:"bytes"`
	Started time.Time `json:"started"`
}

type exportJobs struct {
	// install installs a folder's dependencies; nil is installDeps (a
	// test has no npm to wait for).
	install func(ctx context.Context, dir string) (string, error)
	mu      sync.Mutex
	imports map[string]*importJob
	sends   map[string]*exportSend
	// prepared are the exports packed into a file for a link, by site.
	prepared map[string]*preparedExport
}

var importIDRe = regexp.MustCompile(`^[a-f0-9]{16}$`)

// importsDir is where uploads and their unpacking are kept.
func (s *Server) importsDir() string {
	return filepath.Join(s.opts.Root, "data", "imports")
}

// keepImports is how long an import nobody finished keeps its files.
const keepImports = 24 * time.Hour

// operatorOrNode refuses everyone but the operator and another node of
// the network: an export holds the site's secrets and its databases, and
// an import makes a site.
func operatorOrNode(r *http.Request) error {
	c := auth.FromContext(r.Context())
	if c.Delegate() || len(c.Scopes) > 0 || c.Turn != "" || c.Autopilot || c.Crew != "" {
		return Errorf(http.StatusForbidden, "only the operator exports and imports sites")
	}
	return nil
}

// nodeName is how this node signs its exports.
func (s *Server) nodeName() string {
	if m, err := s.meshOf(); err == nil {
		if n := m.Self().Name; n != "" {
			return n
		}
	}
	h, _ := os.Hostname()
	return h
}

// RegisterExports mounts a site's export and the imports of other
// nodes' exports. keeper lists and fetches the copies of the site's
// databases (bundle.Keeper); nil leaves them out.
func (s *Server) RegisterExports(keeper bundle.Keeper) {
	s.exports.mu.Lock()
	if s.exports.imports == nil {
		s.exports.imports = map[string]*importJob{}
		s.exports.sends = map[string]*exportSend{}
	}
	s.exports.mu.Unlock()
	s.registerExportLinks(keeper)
	s.Handle("GET", Prefix+"/sites/{domain}/export", "The site's export, a .tar.gz another node imports as a test copy: its manifest, its folder (its git checkout and untracked files included, not the dependencies a package manager installs), the copies of its databases (those only on a storage destination fetched for it) and its agent settings. Holds the site's secrets", func(w http.ResponseWriter, r *http.Request) (any, error) {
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
		defer os.RemoveAll(src.Scratch)
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+exportFileName(domain, time.Now())+`"`)
		w.Header().Set("Cache-Control", "no-store")
		// The headers go now: a browser shows a download only once they
		// arrive, and the first bytes wait for the packing.
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// Once the first byte is out a failure can only cut the
		// download short: a broken archive the import refuses.
		if _, _, err := bundle.Write(r.Context(), w, src); err != nil {
			s.emitMove("site.export_failed", domain, "error", "export: "+err.Error(), nil)
			panic(http.ErrAbortHandler)
		}
		s.emitMove("site.exported", domain, "", "exported (downloaded)", nil)
		return Handled, nil
	})
	s.Handle("POST", Prefix+"/sites/{domain}/export/send", "Send the site's export to another node of the network (body: node, name: what the copy is called there, publish) and import it there as a test copy; GET says how it goes, and then the import's own GET on that node (/imports/{id})", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		var body struct {
			Node    string `json:"node"`
			Name    string `json:"name"`
			Publish *bool  `json:"publish"`
		}
		if err := ReadJSON(r, &body); err != nil {
			return nil, err
		}
		m, err := s.meshOf()
		if err != nil {
			return nil, err
		}
		x, ok := memberNamed(m, body.Node)
		if !ok {
			return nil, Errorf(http.StatusNotFound, "no node of the network is called %q", body.Node)
		}
		name := strings.ToLower(strings.TrimSpace(body.Name))
		if name != "" && !manifest.ValidName(name) {
			return nil, Errorf(http.StatusBadRequest, "%q is not a site's name", body.Name)
		}
		src := s.exportSource(domain, keeper)
		if _, _, err := bundle.Plan(r.Context(), src); err != nil {
			return nil, Errorf(http.StatusConflict, "%v", err)
		}
		s.exports.mu.Lock()
		if j := s.exports.sends[domain]; j != nil && !j.Done {
			s.exports.mu.Unlock()
			return nil, Errorf(http.StatusConflict, "%s is already being sent to %s", domain, j.Node)
		}
		job := &exportSend{Node: x.Name, Name: name, Step: "pack", Started: time.Now()}
		s.exports.sends[domain] = job
		s.exports.mu.Unlock()
		go s.sendExport(m, x, domain, name, body.Publish, src, job)
		return s.sendView(domain), nil
	})
	s.Handle("GET", Prefix+"/sites/{domain}/export/send", "How the last sending of the site's export to another node went: step, bytes sent, the import's id there, or why it failed", func(w http.ResponseWriter, r *http.Request) (any, error) {
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		if v := s.sendView(domain); v != nil {
			return v, nil
		}
		return nil, Errorf(http.StatusNotFound, "%s was not sent anywhere since this node started", domain)
	})

	p := Prefix + "/imports"
	s.Handle("POST", p, "Start receiving a site's export (body: size, in bytes, when known) → {id}; the export then goes in pieces with PUT /imports/{id}?offset=N", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		var body struct {
			Size int64 `json:"size"`
		}
		if err := optionalJSON(r, &body); err != nil {
			return nil, err
		}
		if body.Size < 0 {
			return nil, Errorf(http.StatusBadRequest, "size: not a size")
		}
		s.pruneImports()
		dir := s.importsDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if body.Size > 0 {
			// The export, then the folder it is unpacked into: twice
			// its size, and a margin for the rest of the machine.
			if free := freeBytes(dir); free >= 0 && free < 2*body.Size+512<<20 {
				return nil, Errorf(http.StatusInsufficientStorage, "this node has %s free and the import needs about %s", sizeText(free), sizeText(2*body.Size+512<<20))
			}
		}
		id := newImportID()
		if err := os.MkdirAll(filepath.Join(dir, id), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(s.importFile(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
		job := &importJob{ID: id, Size: body.Size, Step: "upload", Created: time.Now()}
		s.exports.mu.Lock()
		s.exports.imports[id] = job
		s.exports.mu.Unlock()
		WriteJSON(w, http.StatusCreated, job.view())
		return Handled, nil
	})
	s.Handle("PUT", p+"/{id}", "One piece of an export being received, the raw body, written at ?offset= (what was received so far: a piece sent again after a cut is refused with what there is)", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		job, err := s.importJobOf(r)
		if err != nil {
			return nil, err
		}
		off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if err != nil {
			return nil, Errorf(http.StatusBadRequest, "offset: want a number of bytes")
		}
		// One piece at a time: two at once would interleave.
		job.up.Lock()
		defer job.up.Unlock()
		v := job.view()
		if v.Started {
			return nil, Errorf(http.StatusConflict, "this import has started: nothing more is received")
		}
		if off != v.Received {
			return nil, Errorf(http.StatusConflict, "offset %d: %d bytes are here, send from there", off, v.Received)
		}
		f, err := os.OpenFile(s.importFile(job.ID), os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
		var src io.Reader = r.Body
		if v.Size > 0 {
			src = io.LimitReader(r.Body, v.Size-off+1)
		}
		n, err := io.Copy(f, src)
		if err == nil {
			err = f.Sync()
		}
		if err != nil {
			// What a cut piece wrote is thrown away: the next one goes
			// from what was here before it.
			_ = f.Truncate(off)
			return nil, Errorf(http.StatusBadRequest, "the piece was cut: %v", err)
		}
		if v.Size > 0 && off+n > v.Size {
			_ = f.Truncate(off)
			return nil, Errorf(http.StatusBadRequest, "more than the %d bytes announced", v.Size)
		}
		job.set(func(j *importJob) { j.Received = off + n })
		return map[string]any{"id": job.ID, "received": off + n, "size": v.Size}, nil
	})
	s.Handle("GET", p+"/{id}", "An import: bytes received, what the export holds once read, its step, and how it ended (the copy's name, its password when the house gave it one, notes)", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		job, err := s.importJobOf(r)
		if err != nil {
			return nil, err
		}
		return job.view(), nil
	})
	s.Handle("POST", p+"/{id}/inspect", "Read what a received export holds: its site, its node, its repository, its backups, what it left out; and the name the copy would get here and whether it is free", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		job, err := s.importJobOf(r)
		if err != nil {
			return nil, err
		}
		v := job.view()
		if v.Size > 0 && v.Received != v.Size {
			return nil, Errorf(http.StatusConflict, "%d of %d bytes are here", v.Received, v.Size)
		}
		h, err := bundle.ReadHeader(s.importFile(job.ID))
		if err != nil {
			return nil, Errorf(http.StatusBadRequest, "%v", err)
		}
		job.set(func(j *importJob) { j.Header = &h })
		name := suggestedCopyName(h.Domain)
		return map[string]any{"header": h, "name": name, "taken": s.siteHere(name), "github": s.githubOn()}, nil
	})
	s.Handle("POST", p+"/{id}/start", "Make the received export a site here (body: name, the copy's; publish): unpacked, its dependencies installed for this machine, put in place as a test copy behind a password, its repository fetched again and built; GET /imports/{id} says how it goes", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		job, err := s.importJobOf(r)
		if err != nil {
			return nil, err
		}
		var body struct {
			Name    string `json:"name"`
			Publish *bool  `json:"publish"`
		}
		if err := optionalJSON(r, &body); err != nil {
			return nil, err
		}
		m, err := s.sitesManager()
		if err != nil {
			return nil, err
		}
		h, err := bundle.ReadHeader(s.importFile(job.ID))
		if err != nil {
			return nil, Errorf(http.StatusBadRequest, "%v", err)
		}
		name := strings.ToLower(strings.TrimSpace(body.Name))
		if name == "" {
			name = suggestedCopyName(h.Domain)
		}
		if err := copyNameFits(h.Domain, name); err != nil {
			return nil, err
		}
		if s.siteHere(name) {
			return nil, Errorf(http.StatusConflict, "%s is already a site here: choose another name", name)
		}
		// Not while a piece is still being written.
		job.up.Lock()
		defer job.up.Unlock()
		job.mu.Lock()
		if job.Started {
			job.mu.Unlock()
			return nil, Errorf(http.StatusConflict, "this import has already started")
		}
		if job.Size > 0 && job.Received != job.Size {
			job.mu.Unlock()
			return nil, Errorf(http.StatusConflict, "%d of %d bytes are here", job.Received, job.Size)
		}
		job.Started, job.Done, job.Step, job.Name, job.Header, job.Error = true, false, "unpack", name, &h, ""
		job.mu.Unlock()
		publish := s.dnsEnabled != nil && s.dnsEnabled()
		if body.Publish != nil {
			publish = *body.Publish
		}
		go s.runImport(m, job, name, publish && manifest.ValidDomain(name))
		return job.view(), nil
	})
	s.Handle("DELETE", p+"/{id}", "Throw a received export away (not the site an import made of it)", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operatorOrNode(r); err != nil {
			return nil, err
		}
		job, err := s.importJobOf(r)
		if err != nil {
			return nil, err
		}
		v := job.view()
		if v.Started && !v.Done {
			return nil, Errorf(http.StatusConflict, "this import is running")
		}
		s.exports.mu.Lock()
		delete(s.exports.imports, job.ID)
		s.exports.mu.Unlock()
		_ = os.RemoveAll(filepath.Join(s.importsDir(), job.ID))
		return OK, nil
	})
}

func (s *Server) exportSource(domain string, keeper bundle.Keeper) bundle.Source {
	return bundle.Source{
		Root: s.opts.Root, Domain: domain, Node: s.nodeName(), Version: s.opts.Version, Keeper: keeper,
		Scratch: filepath.Join(s.opts.Root, "data", "exports", domain+"-"+newImportID()),
	}
}

// exportFileName is what the browser saves an export as.
func exportFileName(domain string, at time.Time) string {
	return domain + "-" + at.UTC().Format("20060102-150405") + ".export.tar.gz"
}

func (s *Server) importFile(id string) string {
	return filepath.Join(s.importsDir(), id, "export.tar.gz")
}

func (s *Server) importJobOf(r *http.Request) (*importJob, error) {
	id := r.PathValue("id")
	if !importIDRe.MatchString(id) {
		return nil, Errorf(http.StatusNotFound, "no import %q", id)
	}
	s.exports.mu.Lock()
	job := s.exports.imports[id]
	s.exports.mu.Unlock()
	if job == nil {
		return nil, Errorf(http.StatusNotFound, "no import %s here since this node started", id)
	}
	return job, nil
}

func newImportID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// suggestedCopyName is the name a copy gets when none is chosen: under
// production's own, so it is plain whose copy it is and a DNS zone that
// has production has it too.
func suggestedCopyName(domain string) string {
	if manifest.IsProject(domain) {
		if n := domain + "-copy"; len(n) <= 63 {
			return n
		}
		return "copy"
	}
	return "test." + domain
}

// copyNameFits says name can be the copy of domain: never production's own
// name (a copy that answers it would take its visitors the day it is
// published), and a project's copy is a project.
func copyNameFits(domain, name string) error {
	switch {
	case !manifest.ValidName(name):
		return Errorf(http.StatusBadRequest, "%q is not a site's name", name)
	case name == domain:
		return Errorf(http.StatusBadRequest, "the copy cannot be called %s, production's own name: choose another, such as %s", domain, suggestedCopyName(domain))
	case manifest.IsProject(domain) != manifest.IsProject(name):
		if manifest.IsProject(domain) {
			return Errorf(http.StatusBadRequest, "%s is a project: its copy is a project too, a name without dots", domain)
		}
		return Errorf(http.StatusBadRequest, "%s answers a name: its copy needs one too, with a dot", domain)
	}
	return nil
}

func (s *Server) siteHere(name string) bool {
	_, err := os.Stat(filepath.Join(s.opts.Root, "sites", name))
	return err == nil
}

func (s *Server) githubOn() bool {
	s.mu.Lock()
	src := s.repos
	s.mu.Unlock()
	return src != nil && src.Enabled()
}

// pruneImports throws away the files of imports older than keepImports
// that are not running, this node's own records or not (a restart
// forgets the records, not the files).
func (s *Server) pruneImports() {
	ents, _ := os.ReadDir(s.importsDir())
	for _, e := range ents {
		if !e.IsDir() || !importIDRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < keepImports {
			continue
		}
		s.exports.mu.Lock()
		job := s.exports.imports[e.Name()]
		if job != nil {
			if v := job.view(); v.Started && !v.Done {
				s.exports.mu.Unlock()
				continue
			}
			delete(s.exports.imports, e.Name())
		}
		s.exports.mu.Unlock()
		_ = os.RemoveAll(filepath.Join(s.importsDir(), e.Name()))
	}
}

// importTime bounds an import, its install and its unpacking.
const importTime = 2 * time.Hour

// runImport makes the export a site: unpacked beside the others, its
// manifest made the copy's, its dependencies installed, put in place,
// its repository fetched again and built.
func (s *Server) runImport(m *sites.Manager, job *importJob, name string, publish bool) {
	ctx, cancel := context.WithTimeout(context.Background(), importTime)
	defer cancel()
	dir := filepath.Join(s.importsDir(), job.ID)
	work := filepath.Join(dir, "unpacked")
	fail := func(err error) {
		_ = os.RemoveAll(work)
		// A failed import can be started again, under another name: the
		// export it was made from stays until it is thrown away.
		job.set(func(j *importJob) { j.Done, j.Started, j.Error = true, false, err.Error() })
		s.emitMove("site.import_failed", name, "error", "import: "+err.Error(), map[string]any{"import": job.ID})
	}
	_ = os.RemoveAll(work)
	u, err := bundle.Unpack(ctx, s.importFile(job.ID), work)
	if err != nil {
		fail(fmt.Errorf("unpacking: %w", err))
		return
	}
	h := u.Header
	prod, err := manifest.Parse(h.Manifest)
	if err != nil {
		fail(fmt.Errorf("the exported manifest: %w", err))
		return
	}
	mf, notes, password, err := sites.ImportManifest(prod, h.Domain, name, h.Node)
	if err != nil {
		fail(err)
		return
	}
	notes = append(append([]string(nil), h.Notes...), notes...)
	// The site's folder is checked against its name: the copy's.
	site := filepath.Join(work, name)
	if err := os.Rename(u.Site(), site); err != nil {
		fail(err)
		return
	}
	if err := manifest.Save(site, mf); err != nil {
		fail(err)
		return
	}
	if len(h.Install) > 0 {
		job.set(func(j *importJob) { j.Step = "install" })
		var said []string
		for _, d := range h.Install {
			c := filepath.Clean(filepath.FromSlash(d))
			if filepath.IsAbs(c) || c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) {
				fail(fmt.Errorf("install: %q is not inside the site", d))
				return
			}
			install := s.exports.install
			if install == nil {
				install = installDeps
			}
			out, err := install(ctx, filepath.Join(site, c))
			if c != "." {
				out = filepath.ToSlash(c) + ": " + out
			}
			if err != nil {
				fail(fmt.Errorf("installing its dependencies: %s: %w", filepath.ToSlash(c), err))
				return
			}
			said = append(said, out)
		}
		job.set(func(j *importJob) { j.Installed = strings.Join(said, " · ") })
	}
	job.set(func(j *importJob) { j.Step = "place" })
	// Written before the site appears, so the scheduler never sees one
	// of them on, even for a moment: production runs them where it is,
	// and the copy running them too would send the same mail twice.
	if made := s.importTasks(u, name); len(made) > 0 {
		notes = append(notes, "its tasks came turned off, so they do not run twice: "+strings.Join(made, ", "))
	}
	if _, err := m.PlaceImport(ctx, name, site, u.Backups(), u.Agents()); err != nil {
		fail(err)
		return
	}
	_ = os.RemoveAll(dir)
	deploying := false
	if mf.Deploy != nil && mf.Deploy.GitHub != nil {
		s.mu.Lock()
		deployer := s.deployer
		s.mu.Unlock()
		if deployer != nil && s.githubOn() {
			job.set(func(j *importJob) { j.Step = "deploy" })
			if _, handled, err := deployer(name); handled && err == nil {
				deploying = true
			} else if err != nil {
				notes = append(notes, "fetching "+mf.Deploy.GitHub.Repository+" again did not start: "+err.Error())
			}
		}
		if !deploying {
			notes = append(notes, "the GitHub module is off on this node: the copy runs the code as it was exported; turn it on and press Deploy to fetch "+mf.Deploy.GitHub.Repository+" again")
		}
	}
	if publish && s.publisher != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if _, err := s.publisher.Publish(ctx, name, ""); err != nil {
				s.opts.Bus.Emit(events.Event{Type: "publish.failed", Subject: name, Actor: "operator", Level: "error", Message: err.Error()})
			}
		}()
	}
	job.set(func(j *importJob) {
		j.Step, j.Done, j.Password, j.Notes = "done", true, password, notes
		j.Publishing, j.Deploying = publish && s.publisher != nil, deploying
	})
	s.emitMove("site.imported", name, "", fmt.Sprintf("imported from %s's export (%s)", h.Domain, h.Node), map[string]any{"of": h.Domain, "node": h.Node})
}

// importTasks writes the export's tasks as the copy's, off, each under
// its own name or, where that is taken here, under one with the copy's
// name in it; it says the names they got.
func (s *Server) importTasks(u bundle.Unpacked, name string) []string {
	var made []string
	for _, tn := range u.Header.Tasks {
		raw := u.Task(tn)
		if raw == nil {
			continue
		}
		t, err := tasks.Parse(raw)
		if err != nil {
			continue
		}
		t.Site, t.Disabled = name, true
		target := tn
		for i := 1; fileThere(tasks.Path(s.opts.Root, target)); i++ {
			target = copyTaskName(tn, name, i)
			if target == "" {
				break
			}
		}
		if target == "" || tasks.Save(s.opts.Root, target, t) != nil {
			continue
		}
		made = append(made, target)
	}
	return made
}

// copyTaskName is the i-th name tried for a task of the copy whose own is
// taken: its name and the copy's, as a task's name may be written.
func copyTaskName(task, site string, i int) string {
	base := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, task+"-"+site)
	if i > 1 {
		base += "-" + strconv.Itoa(i)
	}
	if len(base) > 63 {
		base = strings.Trim(base[len(base)-63:], "-")
	}
	if !tasks.ValidName(base) || i > 20 {
		return ""
	}
	return base
}

// sendExport streams the site's export to x and starts its import there.
func (s *Server) sendExport(m *nodes.Mesh, x nodes.Member, domain, name string, publish *bool, src bundle.Source, job *exportSend) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	packed := make(chan struct{})
	defer func() {
		// The packing may still be fetching a copy into the scratch
		// folder when the sending failed: it ends on its closed pipe.
		<-packed
		os.RemoveAll(src.Scratch)
	}()
	set := func(f func(*exportSend)) {
		s.exports.mu.Lock()
		f(job)
		s.exports.mu.Unlock()
	}
	fail := func(err error) {
		set(func(j *exportSend) { j.Done, j.Error = true, err.Error() })
		s.emitMove("site.export_failed", domain, "error", fmt.Sprintf("sending the export to %s: %v", x.Name, err), map[string]any{"node": x.Name})
	}
	var created importJob
	if err := m.Call(ctx, x, "POST", "/imports", map[string]any{}, &created); err != nil {
		close(packed)
		fail(fmt.Errorf("%s did not take it: %w", x.Name, err))
		return
	}
	set(func(j *exportSend) { j.Import = created.ID })
	// What the other node received of an export that failed is of no use
	// to anyone, and it is the size of the site.
	drop := func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dcancel()
		_ = m.Call(dctx, x, "DELETE", "/imports/"+created.ID, nil, nil)
	}
	pr, pw := io.Pipe()
	counted := &countingWriter{w: pw, n: func(n int) { set(func(j *exportSend) { j.Bytes += int64(n) }) }}
	go func() {
		defer close(packed)
		_, _, err := bundle.Write(ctx, counted, src)
		pw.CloseWithError(err)
	}()
	var got struct {
		Received int64 `json:"received"`
	}
	if err := m.Stream(ctx, x, "PUT", "/imports/"+created.ID+"?offset=0", "application/gzip", pr, &got); err != nil {
		pr.CloseWithError(err)
		drop()
		fail(fmt.Errorf("sending it to %s: %w", x.Name, err))
		return
	}
	set(func(j *exportSend) { j.Step = "start" })
	body := map[string]any{"name": name}
	if publish != nil {
		body["publish"] = *publish
	}
	var started importJob
	if err := m.Call(ctx, x, "POST", "/imports/"+created.ID+"/start", body, &started); err != nil {
		drop()
		fail(fmt.Errorf("%s received it and did not import it: %w", x.Name, err))
		return
	}
	set(func(j *exportSend) { j.Step, j.Done, j.Name = "done", true, started.Name })
	s.emitMove("site.exported", domain, "", fmt.Sprintf("export sent to %s, imported there as %s", x.Name, started.Name), map[string]any{"node": x.Name, "import": created.ID})
}

func (s *Server) sendView(domain string) *exportSend {
	s.exports.mu.Lock()
	defer s.exports.mu.Unlock()
	j := s.exports.sends[domain]
	if j == nil {
		return nil
	}
	v := *j
	return &v
}

type countingWriter struct {
	w io.Writer
	n func(int)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n(n)
	return n, err
}

// freeBytes is what the file system holding dir has free for this
// process, -1 when it cannot be read.
func freeBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d bytes", n)
}
