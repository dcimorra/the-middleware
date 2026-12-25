package sites

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/dcimorra/the-middleware/internal/archive"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A shipment is a folder made somewhere else, by an AI app or a person on
// their own machine, laid over a site's folder in one request: the work
// happens where they are, and the house only takes it and puts it online.
// It merges: what the archive carries replaces what is there under the
// same name, and what it does not carry stays, because a site's folder
// holds what its code wrote at run time (a database, uploads), which a
// folder made elsewhere knows nothing of. Removing a file is a delete of
// its own.

// ShipReport says what a shipment laid down.
type ShipReport struct {
	Files   int      `json:"files"`
	Dirs    int      `json:"dirs"`
	Bytes   int64    `json:"bytes"`
	Skipped []string `json:"skipped,omitempty"`
	// Manifest is the site.json the archive carried at the site's root,
	// not written: the caller checks it as every manifest write is
	// checked, then writes it with WriteFile.
	Manifest []byte `json:"-"`
}

// Ship unpacks a .tar.gz read from r over the site's folder at rel ("" is
// the folder itself). The archive is unpacked apart first, with archive's
// checks (no path out of it, none through its own links), and only then
// moved in, file by file, each through entryPath: a link already in the
// site's folder is never written through. Links the archive carries are
// left out: the static server would follow one out of the folder.
func (m *Manager) Ship(ctx context.Context, domain, rel string, r io.Reader) (ShipReport, error) {
	var rep ShipReport
	if _, err := m.managedDir(domain); err != nil {
		return rep, err
	}
	base := path.Clean("/" + filepath.ToSlash(rel))
	if base != "/" {
		if _, _, err := m.entryPath(domain, base); err != nil {
			return rep, err
		}
	}
	tmpRoot := filepath.Join(m.Root, "data", "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		return rep, err
	}
	work, err := os.MkdirTemp(tmpRoot, "ship-")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(work)
	staged := filepath.Join(work, "x")
	if _, err := archive.UnpackFrom(ctx, r, staged); err != nil {
		return rep, fmt.Errorf("%w: the archive: %v", ErrInvalid, err)
	}
	// The folders above base, made the same careful way as the rest.
	if base != "/" {
		up := ""
		for _, seg := range strings.Split(strings.Trim(base, "/"), "/") {
			up += "/" + seg
			if err := m.shipDir(domain, up, &rep); err != nil {
				return rep, err
			}
		}
	}
	err = filepath.WalkDir(staged, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		inner, _ := filepath.Rel(staged, p)
		if inner == "." {
			return nil
		}
		target := path.Join(base, filepath.ToSlash(inner))
		switch {
		case d.IsDir():
			return m.shipDir(domain, target, &rep)
		case d.Type()&fs.ModeSymlink != 0:
			rep.skip(target + " (a link)")
			return nil
		case !d.Type().IsRegular():
			rep.skip(target)
			return nil
		}
		if target == "/"+manifest.FileName {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rep.Manifest = data
			return nil
		}
		full, _, err := m.entryPath(domain, target)
		if err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
		if st, err := os.Lstat(full); err == nil && st.IsDir() {
			return fmt.Errorf("%w: %s is a folder in the site and a file in the archive", ErrInvalid, target)
		}
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		// A rename replaces in one step, a link included (the link goes,
		// not what it points at), so the site never serves half a file.
		if err := os.Rename(p, full); err != nil {
			return err
		}
		rep.Files++
		rep.Bytes += st.Size()
		return nil
	})
	if err != nil {
		return rep, err
	}
	m.emit("site.shipped", domain, "", fmt.Sprintf("%d files shipped into %s", rep.Files, base), map[string]any{"path": base, "files": rep.Files, "bytes": rep.Bytes})
	return rep, nil
}

// shipDir makes sure target is a real folder of the site: made when
// missing, refused when a file or a link stands there.
func (m *Manager) shipDir(domain, target string, rep *ShipReport) error {
	full, _, err := m.entryPath(domain, target)
	if err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}
	st, err := os.Lstat(full)
	switch {
	case err == nil && st.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%w: %s is a file or a link in the site and a folder in the archive", ErrInvalid, target)
	}
	if err := os.Mkdir(full, 0o755); err != nil {
		return err
	}
	rep.Dirs++
	return nil
}

func (r *ShipReport) skip(what string) {
	if len(r.Skipped) < 20 {
		r.Skipped = append(r.Skipped, what)
	} else if len(r.Skipped) == 20 {
		r.Skipped = append(r.Skipped, "…and more")
	}
}
