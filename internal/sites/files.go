package sites

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// Entry is one item of a folder listing.
type Entry struct {
	Name  string    `json:"name"`
	Dir   bool      `json:"dir"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
}

// MaxFileSize bounds what ReadFile and WriteFile carry: the file endpoint
// is an editor, not a transfer tool, and a 2 GB upload through it would
// be held in memory twice.
const MaxFileSize = 16 << 20

// ErrTooLarge says the file exceeds MaxFileSize.
var ErrTooLarge = fmt.Errorf("file larger than %d bytes", MaxFileSize)

// Resolve maps a path relative to the site folder onto the filesystem and
// proves it stays inside. Symlinks are followed on the deepest existing
// ancestor and the result is compared with the folder's own resolved path,
// so neither "../" nor a link planted inside the folder can reach out. The
// path need not exist yet: WriteFile creates files.
func (m *Manager) Resolve(domain, rel string) (string, error) {
	dir, err := m.managedDirOrFolder(domain)
	if err != nil {
		return "", err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	slashed := strings.ReplaceAll(rel, "\\", "/")
	// Clean would root "../x" to "/x" and quietly serve the wrong file; a
	// caller that says ".." meant to leave and is told so.
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", ErrOutside
		}
	}
	clean := path.Clean("/" + slashed)
	if strings.ContainsRune(clean, 0) {
		return "", ErrOutside
	}
	full := filepath.Join(realDir, filepath.FromSlash(clean))
	// Walk up to the first ancestor that exists, resolve that, and append
	// what is left unresolved.
	probe, rest := full, ""
	for {
		real, err := filepath.EvalSymlinks(probe)
		if err == nil {
			resolved := real
			if rest != "" {
				resolved = filepath.Join(real, rest)
			}
			if resolved != realDir && !strings.HasPrefix(resolved, realDir+string(filepath.Separator)) {
				return "", ErrOutside
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return "", ErrOutside
		}
		rest = filepath.Join(filepath.Base(probe), rest)
		probe = parent
	}
}

// managedDirOrFolder is managedDir for files: an unmanaged folder can be
// browsed, that is how an operator adds the manifest it lacks.
func (m *Manager) managedDirOrFolder(domain string) (string, error) {
	if !manifest.ValidName(domain) {
		return "", ErrNotFound
	}
	dir := m.Dir(domain)
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return "", ErrNotFound
	}
	return dir, nil
}

// Files lists a folder inside the site.
func (m *Manager) Files(domain, rel string) ([]Entry, error) {
	full, err := m.Resolve(domain, rel)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(entries))
	for _, ent := range entries {
		e := Entry{Name: ent.Name(), Dir: ent.IsDir()}
		if info, err := ent.Info(); err == nil {
			e.Size, e.Mtime = info.Size(), info.ModTime()
			if ent.Type()&os.ModeSymlink != 0 {
				if st, err := os.Stat(filepath.Join(full, ent.Name())); err == nil {
					e.Dir, e.Size = st.IsDir(), st.Size()
				}
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ReadFile returns a file's content.
func (m *Manager) ReadFile(domain, rel string) ([]byte, error) {
	full, err := m.Resolve(domain, rel)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a folder", rel)
	}
	if st.Size() > MaxFileSize {
		return nil, ErrTooLarge
	}
	return os.ReadFile(full)
}

// WriteFile replaces a file's content atomically, creating parents. The
// manifest gets the same validation as the API's own endpoints: an
// invalid site.json saved through the editor would otherwise sit there
// while the engine keeps the previous one in force, which is a state that
// looks fine from every screen.
func (m *Manager) WriteFile(domain, rel string, data []byte) error {
	if len(data) > MaxFileSize {
		return ErrTooLarge
	}
	full, err := m.Resolve(domain, rel)
	if err != nil {
		return err
	}
	if st, err := os.Stat(full); err == nil && st.IsDir() {
		return fmt.Errorf("%s is a folder", rel)
	}
	if filepath.Base(full) == manifest.FileName && filepath.Dir(full) == mustReal(m.Dir(domain)) {
		if _, err := manifest.Parse(data); err != nil {
			return fmt.Errorf("manifest: %w", err)
		}
	}
	perm := os.FileMode(0o644)
	if st, err := os.Stat(full); err == nil {
		perm = st.Mode().Perm()
	}
	if err := fsx.WriteAtomic(full, data, perm); err != nil {
		return err
	}
	m.emit("file.written", domain, "", rel, map[string]any{"path": rel, "bytes": len(data)})
	return nil
}

func mustReal(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// MaxUpload bounds one file sent into the site folder from the panel. It
// is far above MaxFileSize because an upload never sits in memory: it is
// copied to disk as it arrives, piece by piece.
const MaxUpload = 8 << 30

// ErrBadOffset says an upload piece does not start where the file being
// received ends: a piece was lost or sent twice, and appending it anyway
// would leave a file that looks whole and is not.
var ErrBadOffset = errors.New("the piece does not start where the upload ends")

// errManifestHere refuses the operations below on the site's own manifest:
// it is written through the editor or the manifest endpoints, which check
// it, and deleting it would turn a running site into a bare folder.
var errManifestHere = fmt.Errorf("%w: the site's %s is changed from its editor, not here", ErrForbidden, manifest.FileName)

// entryPath resolves the parent of rel and joins rel's last name to it
// without following it. Resolve follows links, which is right for reading
// through one and wrong for deleting or replacing one: removing a link
// planted in the folder must remove the link, not what it points at.
func (m *Manager) entryPath(domain, rel string) (full, clean string, err error) {
	slashed := strings.ReplaceAll(rel, "\\", "/")
	// Checked before Clean, which would fold "a/../b" into "b" and hide
	// that the caller meant to climb.
	if slices.Contains(strings.Split(slashed, "/"), "..") {
		return "", "", ErrOutside
	}
	clean = path.Clean("/" + slashed)
	if clean == "/" {
		return "", "", fmt.Errorf("%w: the site folder itself", ErrForbidden)
	}
	parent, err := m.Resolve(domain, path.Dir(clean))
	if err != nil {
		return "", "", err
	}
	if clean == "/"+manifest.FileName {
		return "", "", errManifestHere
	}
	return filepath.Join(parent, path.Base(clean)), clean, nil
}

// Mkdir creates a folder inside the site, and the folders above it that
// are missing.
func (m *Manager) Mkdir(domain, rel string) error {
	full, clean, err := m.entryPath(domain, rel)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(full); err == nil {
		return fmt.Errorf("%s: %w", clean, ErrExists)
	}
	if err := os.MkdirAll(full, 0o755); err != nil {
		return err
	}
	m.emit("file.mkdir", domain, "", clean, map[string]any{"path": clean})
	return nil
}

// Remove deletes a file or a folder with everything in it. A link is
// removed as a link.
func (m *Manager) Remove(domain, rel string) error {
	full, clean, err := m.entryPath(domain, rel)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(full); err != nil {
		return err
	}
	if err := os.RemoveAll(full); err != nil {
		return err
	}
	m.emit("file.removed", domain, "", clean, map[string]any{"path": clean})
	return nil
}

// Upload receives a file into the site, in pieces when it is large: a
// tunnel in front of the panel refuses a request over 100 MB. Each piece
// says where it starts (offset 0 starts the file anew) and the last one
// says done. Until then the bytes go to a hidden file beside the target,
// so a site never sees half a file under the real name, and the rename at
// the end replaces what was there in one step.
func (m *Manager) Upload(domain, rel string, offset int64, r io.Reader, done bool) (Entry, error) {
	if offset < 0 || offset > MaxUpload {
		return Entry{}, ErrBadOffset
	}
	full, clean, err := m.entryPath(domain, rel)
	if err != nil {
		return Entry{}, err
	}
	if st, err := os.Lstat(full); err == nil && st.IsDir() {
		return Entry{}, fmt.Errorf("%w: %s is a folder", ErrInvalid, clean)
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Entry{}, err
	}
	part := filepath.Join(dir, ".~"+filepath.Base(full)+".upload")
	var f *os.File
	if offset == 0 {
		// Whatever is there goes first, a link included: written through,
		// a link would put the bytes wherever it points.
		_ = os.Remove(part)
		f, err = os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	} else {
		st, lerr := os.Lstat(part)
		if lerr != nil || !st.Mode().IsRegular() {
			return Entry{}, ErrBadOffset
		}
		if st.Size() != offset {
			return Entry{}, fmt.Errorf("%w (it has %d bytes, the piece starts at %d)", ErrBadOffset, st.Size(), offset)
		}
		f, err = os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0)
	}
	if err != nil {
		return Entry{}, err
	}
	n, err := io.Copy(f, io.LimitReader(r, MaxUpload-offset+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && offset+n > MaxUpload {
		err = fmt.Errorf("%w: a file sent here is at most %d GB", ErrTooLarge, MaxUpload>>30)
	}
	if err != nil {
		_ = os.Remove(part)
		return Entry{}, err
	}
	if !done {
		return Entry{Name: path.Base(clean), Size: offset + n}, nil
	}
	if st, err := os.Stat(full); err == nil && st.Mode().IsRegular() {
		_ = os.Chmod(part, st.Mode().Perm())
	}
	if err := os.Rename(part, full); err != nil {
		_ = os.Remove(part)
		return Entry{}, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return Entry{}, err
	}
	m.emit("file.uploaded", domain, "", clean, map[string]any{"path": clean, "bytes": st.Size()})
	return Entry{Name: st.Name(), Size: st.Size(), Mtime: st.ModTime()}, nil
}

// OpenFile opens a file of the site for a download, whatever its size.
func (m *Manager) OpenFile(domain, rel string) (*os.File, os.FileInfo, error) {
	full, err := m.Resolve(domain, rel)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s is not a file", ErrInvalid, rel)
	}
	return f, st, nil
}
