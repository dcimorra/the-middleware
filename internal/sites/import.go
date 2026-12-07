package sites

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A site imported from another node's export (internal/bundle) is put
// here as a test copy of it: the same as a copy made on its own node
// (stagingManifest), under a name of its own and behind a password, so
// that it never answers production's names, never takes production's
// fixed ports and never sends its copies to production's storage box.
// What it keeps that a copy made here does not are production's backups:
// the folder came without the databases that live in a container's
// volume, and the copies of them that came in the export are how they
// get filled.

// ImportManifest is production's manifest (domain, on node) made into
// the one of its imported copy called name: see stagingManifest. It
// returns what the copy left out and the copy's password, when the house
// gave it one (production had none).
func ImportManifest(prod *manifest.Manifest, domain, name, node string) (*manifest.Manifest, []string, string, error) {
	if node == "" {
		node = "another node"
	}
	if prod.Staging != nil {
		// A copy of a copy: what it is a copy of is the copy's production.
		// Not refused: an imported copy exported again is still a copy.
		prod.Staging = nil
	}
	return stagingManifest(prod, domain, name, node)
}

// importedBackups keeps production's backups on its imported copy, as
// things this node can run: the destination they were sent to is a
// module of production's node (and the copy must not write into
// production's folder there), and their schedules are off, because a
// scheduled copy prunes the oldest ones, and on a copy those are
// production's, which only the export had.
func importedBackups(mf *manifest.Manifest, notes *[]string) {
	if len(mf.Backups) == 0 {
		return
	}
	var sent, scheduled []string
	for name, b := range mf.Backups {
		if b == nil {
			continue
		}
		if b.Storage != "" {
			sent = append(sent, name)
		}
		b.Storage, b.KeepLocal = "", nil
		if b.Schedule != "" && !b.Disabled {
			scheduled = append(scheduled, name)
		}
		b.Disabled = true
	}
	sort.Strings(sent)
	sort.Strings(scheduled)
	if len(sent) > 0 {
		*notes = append(*notes, "backups "+strings.Join(sent, ", ")+" no longer go to a storage destination: production's box is production's")
	}
	if len(scheduled) > 0 {
		*notes = append(*notes, "the schedule of backups "+strings.Join(scheduled, ", ")+" is off on the copy, so its own copies do not prune production's")
	}
}

// ErrImportExists says the name chosen for an import is taken.
var ErrImportExists = errors.New("a site of that name is already here")

// PlaceImport puts an unpacked export's site folder (dir, its manifest
// already the copy's) in place as name, and the parts the house keeps by
// a site's name with it: backups, a folder of one sub-folder per backup,
// and agents, the site's agent settings. It never writes over anything:
// a name taken, or data of an earlier site of that name, refuses.
func (m *Manager) PlaceImport(ctx context.Context, name, dir, backups, agents string) (Site, error) {
	if !manifest.ValidName(name) {
		return Site{}, ErrBadDomain
	}
	if fsx.Exists(m.Dir(name)) {
		return Site{}, ErrImportExists
	}
	mf, err := manifest.Load(dir)
	if err != nil {
		return Site{}, fmt.Errorf("manifest: %w", err)
	}
	if !mf.Staging.Imported() {
		return Site{}, errors.New("manifest: not the manifest of an imported copy")
	}
	if err := mf.CheckInside(dir); err != nil {
		return Site{}, fmt.Errorf("manifest: %w", err)
	}
	data := filepath.Join(m.Root, "data")
	bdest := filepath.Join(data, "backups", name)
	if backups != "" && fsx.Exists(backups) {
		if ents, _ := os.ReadDir(bdest); len(ents) > 0 {
			return Site{}, fmt.Errorf("%s holds backups of an earlier site called %s: delete them first, they are not mixed with the export's", bdest, name)
		}
	}
	adest := filepath.Join(data, "agents", "config", name+".json")
	if ctx.Err() != nil {
		return Site{}, ctx.Err()
	}
	// The data first, the folder last: the engine sees the site when its
	// folder appears, and a site that comes up finds its backups there.
	if backups != "" && fsx.Exists(backups) {
		_ = os.Remove(bdest) // an empty folder left by an earlier site
		if err := os.MkdirAll(filepath.Dir(bdest), 0o700); err != nil {
			return Site{}, err
		}
		if err := os.Rename(backups, bdest); err != nil {
			return Site{}, err
		}
	}
	if agents != "" && fsx.Exists(agents) && !fsx.Exists(adest) {
		if err := os.MkdirAll(filepath.Dir(adest), 0o755); err == nil {
			_ = os.Rename(agents, adest)
		}
	}
	if fsx.Exists(m.Dir(name)) {
		return Site{}, ErrImportExists
	}
	if err := os.Rename(dir, m.Dir(name)); err != nil {
		return Site{}, err
	}
	m.emit("site.imported", name, "", "imported as a test copy of "+mf.Staging.Of, map[string]any{"of": mf.Staging.Of, "node": mf.Staging.Node})
	return m.describe(name), nil
}
