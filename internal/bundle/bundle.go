// Package bundle writes a site's export, one .tar.gz that holds what
// another node needs to bring the same site up, and reads one back.
//
// What goes in is the site's definition and its code: its manifest, its
// folder as it is (its git checkout with it, untracked files included:
// the .env and the uploads a repository does not have), the copies of its
// databases (the ones only on a storage destination fetched for it) and
// its agent settings. What stays is what is this node's: its
// conversations, its logs, its visits, its HOME, its containers' volumes,
// and the dependencies a package manager installs, which the importing
// node installs again for its own machine, as a move does.
//
// The importing node makes the site a test copy of production under a
// name of its own (internal/sites, import.go): an export is how a site is
// tried somewhere else without touching the one that serves.
//
// Layout of the archive:
//
//	export.json           Header, always the first entry
//	site/...              the site's folder, site.json included
//	backups/<name>/...    data/backups/<domain>/<name>, one per backup
//	agents.json           data/agents/config/<domain>.json
//	tasks/<name>.json     the house's tasks that run in the site's folder
package bundle

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/archive"
	"github.com/dcimorra/the-middleware/internal/backups"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/relocate"
	"github.com/dcimorra/the-middleware/internal/tasks"
)

// Format is the layout this package writes. A reader refuses a newer one
// rather than import half of it.
const Format = 1

// HeaderName is the first entry of every export.
const HeaderName = "export.json"

// Names of the parts inside the archive.
const (
	SitePart    = "site"
	BackupsPart = "backups"
	AgentsPart  = "agents.json"
	TasksPart   = "tasks"
)

// Header says what an export holds, so a node can show it before it
// unpacks anything.
type Header struct {
	Format  int       `json:"format"`
	Domain  string    `json:"domain"`
	Node    string    `json:"node,omitempty"`
	Version string    `json:"version,omitempty"`
	Created time.Time `json:"created"`
	// Manifest is the site's site.json as it was exported.
	Manifest json.RawMessage `json:"manifest"`
	// Repository and Branch are what the site deploys from
	// (deploy.github), and Commit where its checkout was: the importing
	// node fetches the branch again, so the copy runs the newest code.
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Commit     string `json:"commit,omitempty"`
	// Install are the site's folders whose dependencies were left out,
	// relative to it ("." for its root): the importing node installs them.
	Install []string `json:"install,omitempty"`
	// Backups are the site's backups and the copies of each that came.
	Backups []Backup `json:"backups,omitempty"`
	// Tasks are the scheduled tasks that run in the site's folder.
	Tasks []string `json:"tasks,omitempty"`
	// Notes are what the export did not carry.
	Notes []string `json:"notes,omitempty"`
}

// Backup is one backup in an export.
type Backup struct {
	Name   string    `json:"name"`
	Engine string    `json:"engine,omitempty"`
	Copies int       `json:"copies"`
	Bytes  int64     `json:"bytes"`
	Newest time.Time `json:"newest,omitempty"`
}

// Keeper is what an export needs of the backups: their copies, the ones
// only on a storage destination included, and a way to fetch those.
type Keeper interface {
	List(domain string) ([]backups.Status, error)
	FetchTo(ctx context.Context, domain, name, id, dest string) error
}

// Source is the site to export and where its house is.
type Source struct {
	Root    string
	Domain  string
	Node    string
	Version string
	// Keeper lists the copies of the site's databases; nil leaves the
	// backups out.
	Keeper Keeper
	// Scratch is a folder for the copies fetched from a destination,
	// each removed once it is in the archive.
	Scratch string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

func (s Source) siteDir() string { return filepath.Join(s.Root, "sites", s.Domain) }

// fetchable is a copy only on the backup's destination.
type fetchable struct{ name, id string }

// Plan reads the site and says what its export will hold, and which
// copies of its databases have to be fetched for it.
func Plan(ctx context.Context, s Source) (Header, []fetchable, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	dir := s.siteDir()
	raw, err := os.ReadFile(filepath.Join(dir, manifest.FileName))
	if err != nil {
		return Header{}, nil, fmt.Errorf("%s has no manifest: only a managed site is exported", s.Domain)
	}
	mf, err := manifest.Parse(raw)
	if err != nil {
		return Header{}, nil, fmt.Errorf("manifest: %w", err)
	}
	if mf.Replica != nil {
		return Header{}, nil, errors.New("this is a cluster replica: export the site from its primary")
	}
	h := Header{Format: Format, Domain: s.Domain, Node: s.Node, Version: s.Version, Created: now().UTC(), Manifest: raw}
	if mf.Deploy != nil && mf.Deploy.GitHub != nil {
		h.Repository = mf.Deploy.GitHub.Repository
		h.Branch = mf.Deploy.GitHub.Branch
	}
	h.Commit = headCommit(ctx, dir)
	parts := relocate.Excluding(relocate.MoveParts(s.Root, s.Domain)[:1], dir, mf)
	h.Install = relocate.LeftBehind(dir, parts[0].Skip)
	var fetch []fetchable
	if s.Keeper != nil {
		list, err := s.Keeper.List(s.Domain)
		if err != nil {
			h.Notes = append(h.Notes, "backups: "+err.Error())
		}
		for _, st := range list {
			b := Backup{Name: st.Name}
			if st.Config != nil {
				b.Engine = st.Config.Engine
			}
			for _, c := range st.Copies {
				if !c.Local && !c.Remote {
					continue
				}
				if !c.Local {
					fetch = append(fetch, fetchable{st.Name, c.ID})
				}
				b.Copies++
				b.Bytes += c.Bytes
				if c.At.After(b.Newest) {
					b.Newest = c.At
				}
			}
			if st.StorageError != "" {
				h.Notes = append(h.Notes, fmt.Sprintf("backup %s: its destination could not be listed, only this node's copies went: %s", st.Name, st.StorageError))
			}
			h.Backups = append(h.Backups, b)
		}
	} else if len(mf.Backups) > 0 {
		h.Notes = append(h.Notes, "the copies of its databases were left out")
	}
	if ts, err := tasks.OfSite(s.Root, s.Domain); err != nil {
		h.Notes = append(h.Notes, "tasks: "+err.Error())
	} else {
		for name := range ts {
			h.Tasks = append(h.Tasks, name)
		}
		sort.Strings(h.Tasks)
	}
	if volumes(mf) {
		h.Notes = append(h.Notes, "what its containers keep in named volumes is not in the export: a database there starts empty and is filled from a backup")
	}
	return h, fetch, nil
}

// volumes says the site keeps something in a named docker volume.
func volumes(mf *manifest.Manifest) bool {
	named := func(d *manifest.Docker) bool {
		if d == nil {
			return false
		}
		for _, v := range d.Volumes {
			src, _, ok := strings.Cut(v, ":")
			if ok && src != "" && !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, ".") {
				return true
			}
		}
		return false
	}
	if mf.Run != nil && named(mf.Run.Docker) {
		return true
	}
	for _, sv := range mf.Services {
		if sv != nil && sv.Run != nil && named(sv.Run.Docker) {
			return true
		}
	}
	for _, w := range mf.Workers {
		if w != nil && named(w.Docker) {
			return true
		}
	}
	return false
}

// headCommit is the commit the site's checkout is at, "" for a folder
// that is not one.
func headCommit(ctx context.Context, dir string) string {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// safe.directory: the folder belongs to the site's user, and git
	// refuses to read a repository someone else owns.
	out, err := exec.CommandContext(cctx, "git", "-c", "safe.directory=*", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Write writes the export of s to w: the header first, then the folder,
// then the copies of its databases, fetching those only on a destination
// one by one, so the archive is already flowing while they arrive.
func Write(ctx context.Context, w io.Writer, s Source) (Header, archive.Report, error) {
	h, fetch, err := Plan(ctx, s)
	if err != nil {
		return h, archive.Report{}, err
	}
	head, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return h, archive.Report{}, err
	}
	dir := s.siteDir()
	mf, _ := manifest.Parse(h.Manifest)
	site := relocate.Excluding(relocate.MoveParts(s.Root, s.Domain)[:1], dir, mf)[0]
	site.Name = SitePart
	aw := archive.NewWriter(w)
	if err := aw.AddBytes(HeaderName, head); err != nil {
		return h, aw.Rep, err
	}
	if err := aw.Add(ctx, site); err != nil {
		return h, aw.Rep, fmt.Errorf("the site's folder: %w", err)
	}
	if s.Keeper != nil {
		bdir := filepath.Join(s.Root, "data", "backups", s.Domain)
		names := make([]string, 0, len(h.Backups))
		for _, b := range h.Backups {
			names = append(names, b.Name)
		}
		sort.Strings(names)
		for _, name := range names {
			if err := aw.Add(ctx, archive.Part{Name: BackupsPart + "/" + name, Path: filepath.Join(bdir, name), Skip: func(p string, dir bool) bool {
				return !dir && strings.HasSuffix(p, ".part")
			}}); err != nil {
				return h, aw.Rep, fmt.Errorf("backup %s: %w", name, err)
			}
		}
		if len(fetch) > 0 {
			if err := os.MkdirAll(s.Scratch, 0o700); err != nil {
				return h, aw.Rep, err
			}
		}
		for _, f := range fetch {
			tmp := filepath.Join(s.Scratch, f.name+"-"+f.id)
			if err := s.Keeper.FetchTo(ctx, s.Domain, f.name, f.id, tmp); err != nil {
				return h, aw.Rep, fmt.Errorf("backup %s: %w", f.name, err)
			}
			err := aw.Add(ctx, archive.Part{Name: BackupsPart + "/" + f.name + "/" + f.id, Path: tmp})
			_ = os.Remove(tmp)
			if err != nil {
				return h, aw.Rep, fmt.Errorf("backup %s: %w", f.name, err)
			}
		}
	}
	if len(h.Tasks) > 0 {
		ts, _ := tasks.OfSite(s.Root, s.Domain)
		for _, name := range h.Tasks {
			if raw, ok := ts[name]; ok {
				if err := aw.AddBytes(TasksPart+"/"+name+".json", raw); err != nil {
					return h, aw.Rep, err
				}
			}
		}
	}
	if err := aw.Add(ctx, archive.Part{Name: AgentsPart, Path: filepath.Join(s.Root, "data", "agents", "config", s.Domain+".json")}); err != nil {
		return h, aw.Rep, err
	}
	return h, aw.Rep, aw.Close()
}

// ReadHeader reads an export's header without unpacking the rest.
func ReadHeader(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	defer f.Close()
	return readHeader(f)
}

func readHeader(r io.Reader) (Header, error) {
	notExport := errors.New("this file is not a site's export (a .tar.gz the site's «Export» makes)")
	gz, err := gzip.NewReader(r)
	if err != nil {
		return Header{}, notExport
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != HeaderName {
		return Header{}, notExport
	}
	var h Header
	if err := json.NewDecoder(io.LimitReader(tr, 4<<20)).Decode(&h); err != nil {
		return Header{}, fmt.Errorf("%s: %w", HeaderName, err)
	}
	return h, h.check()
}

func (h Header) check() error {
	switch {
	case h.Format > Format:
		return fmt.Errorf("this export was made by a newer version (format %d; this node reads up to %d): update this node first", h.Format, Format)
	case h.Format < 1 || !manifest.ValidName(h.Domain):
		return fmt.Errorf("%s: not a site's export", HeaderName)
	}
	if _, err := manifest.Parse(h.Manifest); err != nil {
		return fmt.Errorf("the exported manifest: %w", err)
	}
	return nil
}

// Unpacked is an export put back in a folder.
type Unpacked struct {
	Dir    string
	Header Header
}

// Site is the site's folder.
func (u Unpacked) Site() string { return filepath.Join(u.Dir, SitePart) }

// Backups is the folder of the backups' copies.
func (u Unpacked) Backups() string { return filepath.Join(u.Dir, BackupsPart) }

// Task is one of the site's tasks as it was exported, nil when the
// export has none of that name.
func (u Unpacked) Task(name string) []byte {
	if !tasks.ValidName(name) {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(u.Dir, TasksPart, name+".json"))
	if err != nil {
		return nil
	}
	return raw
}

// Agents is the site's agent settings.
func (u Unpacked) Agents() string { return filepath.Join(u.Dir, AgentsPart) }

// Unpack puts the export at path back in dir, which must not exist, with
// the same checks as an archive of this node (no name written outside
// it), and reads its header.
func Unpack(ctx context.Context, path, dir string) (Unpacked, error) {
	h, err := ReadHeader(path)
	if err != nil {
		return Unpacked{}, err
	}
	if _, err := archive.Unpack(ctx, path, dir); err != nil {
		return Unpacked{}, err
	}
	u := Unpacked{Dir: dir, Header: h}
	if _, err := os.Stat(filepath.Join(u.Site(), manifest.FileName)); err != nil {
		os.RemoveAll(dir)
		return Unpacked{}, errors.New("the export has no site folder with its manifest")
	}
	return u, nil
}
