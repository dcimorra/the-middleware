package backups

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/storage"
)

// A backup that names a storage destination (manifest backups.<name>.
// storage) sends every copy there once it is written here, under
// <domain>/<backup>/<copy>, and keeps the newest keep there; keep_local
// says how many stay here too. The copy is always written here first:
// the dump streams into a file that is renamed once whole, the same for
// every protocol, and a copy the destination refused is still a copy.
//
// What the destination holds is listed from it (a minute's cache), so a
// copy on the box and not here can be downloaded or restored: it is
// fetched back first. A copy is deleted from both places at once.

// RemoteFunc opens a node's destination by name, or says why it cannot
// (the module is off, no destination has that name).
type RemoteFunc func(name string) (storage.Backend, error)

// Upload is how sending a copy to its destination ended.
type Upload struct {
	Storage string  `json:"storage"`
	OK      bool    `json:"ok"`
	Error   string  `json:"error,omitempty"`
	Seconds float64 `json:"seconds"`
}

// remoteTimeout bounds one listing or one delete; a put and a get take
// the backup's own timeout.
const remoteTimeout = 2 * time.Minute

// remoteListTTL is how long a destination's listing is believed: the
// panel lists every backup of a site each time the tab is drawn.
const remoteListTTL = time.Minute

type remoteList struct {
	at      time.Time
	entries []storage.Entry
	err     error
}

func remoteDir(domain, name string) string { return domain + "/" + name }

func (k *Keeper) remote(b *manifest.Backup) (storage.Backend, error) {
	if b == nil || b.Storage == "" {
		return nil, nil
	}
	if k.opts.Remote == nil {
		return nil, fmt.Errorf("the storage module is not on in this node, and %q is one of its destinations", b.Storage)
	}
	be, err := k.opts.Remote(b.Storage)
	if err != nil {
		return nil, fmt.Errorf("destination %q: %w", b.Storage, err)
	}
	return be, nil
}

// remoteCopies are the copies the backup's destination holds, newest
// first; none when it names none.
func (k *Keeper) remoteCopies(ctx context.Context, domain, name string, b *manifest.Backup, fresh bool) ([]Copy, error) {
	be, err := k.remote(b)
	if be == nil {
		return nil, err
	}
	key := domain + "/" + name + "@" + b.Storage
	k.mu.Lock()
	cached, ok := k.lists[key]
	k.mu.Unlock()
	if !ok || fresh || time.Since(cached.at) > remoteListTTL {
		cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
		es, err := be.List(cctx, remoteDir(domain, name))
		cancel()
		cached = remoteList{at: time.Now(), entries: es, err: err}
		k.mu.Lock()
		k.lists[key] = cached
		k.mu.Unlock()
	}
	if cached.err != nil {
		return nil, cached.err
	}
	out := []Copy{}
	for _, e := range cached.entries {
		m := copyRe.FindStringSubmatch(e.Name)
		if m == nil {
			continue
		}
		at, err := time.ParseInLocation("20060102-150405", m[1], time.UTC)
		if err != nil {
			continue
		}
		out = append(out, Copy{ID: e.Name, At: at, Bytes: e.Size, Kind: m[2], Remote: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (k *Keeper) forgetList(domain, name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key := range k.lists {
		if len(key) > len(domain+"/"+name+"@") && key[:len(domain+"/"+name+"@")] == domain+"/"+name+"@" {
			delete(k.lists, key)
		}
	}
}

// merged is the copies here and there, one line per copy, newest first.
func merged(local, remote []Copy) []Copy {
	by := map[string]*Copy{}
	out := []Copy{}
	for _, c := range local {
		c.Local = true
		out = append(out, c)
	}
	for i := range out {
		by[out[i].ID] = &out[i]
	}
	for _, c := range remote {
		if l, ok := by[c.ID]; ok {
			l.Remote = true
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// send puts a copy on the backup's destination and keeps there the
// newest keep.
func (k *Keeper) send(ctx context.Context, domain, name string, b *manifest.Backup, c Copy) *Upload {
	up := &Upload{Storage: b.Storage}
	start := time.Now()
	log, _ := k.openLog(domain, name, "send "+c.ID+" to "+b.Storage)
	say := func(f string, a ...any) {
		if log != nil {
			fmt.Fprintf(log, f+"\n", a...)
		}
	}
	defer func() {
		up.Seconds = time.Since(start).Seconds()
		if log != nil {
			log.Close()
		}
	}()
	be, err := k.remote(b)
	if err == nil {
		cctx, cancel := context.WithTimeout(ctx, b.TimeoutOrDefault())
		err = be.Put(cctx, remoteDir(domain, name), c.ID, filepath.Join(k.Dir(domain, name), c.ID))
		cancel()
	}
	k.forgetList(domain, name)
	if err != nil {
		up.Error = err.Error()
		say("failed: %v", err)
		k.emit("backup.upload_failed", domain, "house", "error", fmt.Sprintf("%s: %s was not sent to %s: %v", name, c.ID, b.Storage, err), map[string]any{"backup": name, "copy": c.ID, "storage": b.Storage})
		return up
	}
	up.OK = true
	say("ok: sent to %s in %s", b.Storage, time.Since(start).Round(time.Millisecond))
	k.emit("backup.uploaded", domain, "house", "", fmt.Sprintf("%s: %s sent to %s", name, c.ID, b.Storage), map[string]any{"backup": name, "copy": c.ID, "storage": b.Storage})
	k.pruneRemote(ctx, domain, name, b, be)
	return up
}

// pruneRemote keeps the newest keep copies on the destination.
func (k *Keeper) pruneRemote(ctx context.Context, domain, name string, b *manifest.Backup, be storage.Backend) {
	list, err := k.remoteCopies(ctx, domain, name, b, true)
	if err != nil {
		return
	}
	kept := 0
	for _, c := range list {
		if c.Kind == KindPreRestore {
			continue // never sent; one put there by hand is the operator's
		}
		kept++
		if kept <= b.KeepCopies() {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
		_ = be.Delete(cctx, remoteDir(domain, name), c.ID)
		cancel()
	}
	k.forgetList(domain, name)
}

// pruneLocal keeps here the newest few copies: keep, or keep_local with
// a destination. A copy the destination does not hold is never removed
// for keep_local's sake, only past keep: a box that has been refusing
// copies for a week must not leave the site with none.
func (k *Keeper) pruneLocal(ctx context.Context, domain, name string, b *manifest.Backup) {
	keep, local := b.KeepCopies(), b.LocalCopies()
	var there map[string]bool
	if local < keep {
		if rc, err := k.remoteCopies(ctx, domain, name, b, false); err == nil {
			there = map[string]bool{}
			for _, c := range rc {
				there[c.ID] = true
			}
		}
	}
	kept, pre := 0, 0
	for _, c := range k.Copies(domain, name) {
		if c.Kind == KindPreRestore {
			pre++
			if pre <= preRestoreKept {
				continue
			}
		} else {
			kept++
			if kept <= local || (kept <= keep && !there[c.ID]) {
				continue
			}
		}
		_ = os.Remove(filepath.Join(k.Dir(domain, name), c.ID))
	}
}

// fetch brings a copy that is only on the destination back here, under
// its own name, and says where.
func (k *Keeper) fetch(ctx context.Context, domain, name, id string, b *manifest.Backup) (string, error) {
	dir := k.Dir(domain, name)
	p := filepath.Join(dir, id)
	if fsx.Exists(p) {
		return p, nil
	}
	rc, err := k.remoteCopies(ctx, domain, name, b, false)
	if err != nil {
		return "", err
	}
	found := false
	for _, c := range rc {
		found = found || c.ID == id
	}
	if !found {
		return "", fmt.Errorf("%w: no copy %s", ErrNotFound, id)
	}
	be, err := k.remote(b)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	part := p + ".part"
	cctx, cancel := context.WithTimeout(ctx, b.TimeoutOrDefault())
	defer cancel()
	if err := be.Get(cctx, remoteDir(domain, name), id, part); err != nil {
		_ = os.Remove(part)
		return "", fmt.Errorf("fetching %s from %s: %w", id, b.Storage, err)
	}
	_ = os.Chmod(part, 0o600)
	if err := os.Rename(part, p); err != nil {
		_ = os.Remove(part)
		return "", err
	}
	return p, nil
}

// Fetch is a copy's file here, brought back from the destination when it
// is only there: what a download serves.
func (k *Keeper) Fetch(ctx context.Context, domain, name, id string) (string, error) {
	if !manifest.ValidName(domain) || !manifest.ValidBackupName(name) || !ValidCopy(id) {
		return "", ErrNotFound
	}
	if p, err := k.Path(domain, name, id); err == nil {
		return p, nil
	}
	_, b, err := k.load(domain, name)
	if err != nil {
		return "", err
	}
	if b.Storage == "" {
		return "", fmt.Errorf("%w: no copy %s", ErrNotFound, id)
	}
	return k.fetch(ctx, domain, name, id, b)
}

// deleteRemote removes a copy from the destination; a backup that names
// none has nothing there.
func (k *Keeper) deleteRemote(ctx context.Context, domain, name, id string) (bool, error) {
	_, b, err := k.load(domain, name)
	if err != nil || b.Storage == "" {
		return false, nil
	}
	be, err := k.remote(b)
	if err != nil {
		return false, err
	}
	rc, err := k.remoteCopies(ctx, domain, name, b, true)
	if err != nil {
		return false, err
	}
	for _, c := range rc {
		if c.ID == id {
			cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
			defer cancel()
			err := be.Delete(cctx, remoteDir(domain, name), id)
			k.forgetList(domain, name)
			return err == nil, err
		}
	}
	return false, nil
}

// SendAgain sends a copy that is only here to the backup's destination:
// for the copies taken while the box was refusing them.
func (k *Keeper) SendAgain(ctx context.Context, domain, name, id string) (*Upload, error) {
	_, b, err := k.load(domain, name)
	if err != nil {
		return nil, err
	}
	if b.Storage == "" {
		return nil, fmt.Errorf("%w: %s sends its copies nowhere", ErrInvalid, name)
	}
	p, err := k.Path(domain, name, id)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	up := k.send(ctx, domain, name, b, Copy{ID: id, Bytes: info.Size()})
	if !up.OK {
		return up, errors.New(up.Error)
	}
	return up, nil
}

// FetchTo writes a copy that is only on the backup's destination to dest,
// without keeping it among this machine's copies: what a site's export
// carries, so the copies kept only on a storage box travel with it, and
// keep_local still says what stays here.
func (k *Keeper) FetchTo(ctx context.Context, domain, name, id, dest string) error {
	if !manifest.ValidName(domain) || !manifest.ValidBackupName(name) || !ValidCopy(id) {
		return ErrNotFound
	}
	_, b, err := k.load(domain, name)
	if err != nil {
		return err
	}
	be, err := k.remote(b)
	if err != nil {
		return err
	}
	if be == nil {
		return fmt.Errorf("%w: %s keeps no copies on a destination", ErrNotFound, name)
	}
	cctx, cancel := context.WithTimeout(ctx, b.TimeoutOrDefault())
	defer cancel()
	if err := be.Get(cctx, remoteDir(domain, name), id, dest); err != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("fetching %s from %s: %w", id, b.Storage, err)
	}
	return nil
}
