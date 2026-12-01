package backups

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/dcimorra/the-middleware/internal/storage"
)

// folderRemote is a storage destination that is a folder: what a box
// would hold, readable by the test.
type folderRemote struct {
	root string
	mu   sync.Mutex
	down error // every call fails with it while set
	puts int
}

func (r *folderRemote) fail() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.down
}

func (r *folderRemote) Put(_ context.Context, dir, name, src string) error {
	if err := r.fail(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(r.root, dir), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(r.root, dir, name))
	if err != nil {
		return err
	}
	defer out.Close()
	r.mu.Lock()
	r.puts++
	r.mu.Unlock()
	_, err = io.Copy(out, in)
	return err
}

func (r *folderRemote) Get(_ context.Context, dir, name, dst string) error {
	if err := r.fail(); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(r.root, dir, name))
	if err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o600)
}

func (r *folderRemote) List(_ context.Context, dir string) ([]storage.Entry, error) {
	if err := r.fail(); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(filepath.Join(r.root, dir))
	if errors.Is(err, os.ErrNotExist) {
		return []storage.Entry{}, nil
	}
	var out []storage.Entry
	for _, e := range ents {
		info, _ := e.Info()
		out = append(out, storage.Entry{Name: e.Name(), Size: info.Size()})
	}
	return out, err
}

func (r *folderRemote) Delete(_ context.Context, dir, name string) error {
	if err := r.fail(); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(r.root, dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (r *folderRemote) names(t *testing.T) []string {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Join(r.root, "shop.example", "data"))
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

const remoteSite = `{
  "version": 2,
  "backups": {
    "data": {
      "engine": "command",
      "dump": ["sh", "-c", "cat data.txt"],
      "restore": ["sh", "-c", "cat > data.txt"],
      "keep": 3,
      "storage": "box",
      "keep_local": 1
    }
  }
}`

func newRemoteFixture(t *testing.T) (*fixture, *folderRemote) {
	f := newFixture(t, remoteSite)
	box := &folderRemote{root: t.TempDir()}
	f.k.opts.Remote = func(name string) (storage.Backend, error) {
		if name != "box" {
			return nil, storage.ErrNotFound
		}
		return box, nil
	}
	return f, box
}

func localIDs(f *fixture) []string {
	var out []string
	for _, c := range f.k.Copies("shop.example", "data") {
		out = append(out, c.ID)
	}
	sort.Strings(out)
	return out
}

// A backup that names a destination sends each copy there, keeps keep
// there and keep_local here, and a copy only the box holds is listed,
// downloaded and restored from it.
func TestCopiesGoToTheirDestination(t *testing.T) {
	f, box := newRemoteFixture(t)
	ctx := context.Background()
	var ids []string
	for _, v := range []string{"one", "two", "three", "four"} {
		f.write(t, "data.txt", v)
		c, err := f.k.Backup(ctx, "shop.example", "data", "manual")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	if got := box.names(t); strings.Join(got, ",") != strings.Join(ids[1:], ",") {
		t.Fatalf("the box holds %v, want the newest 3 %v", got, ids[1:])
	}
	if got := localIDs(f); len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("here %v, want only the newest (keep_local 1)", got)
	}
	list, err := f.k.List("shop.example")
	if err != nil {
		t.Fatal(err)
	}
	st := list[0]
	if len(st.Copies) != 3 || !st.Copies[0].Local || !st.Copies[0].Remote || st.Copies[1].Local || !st.Copies[1].Remote {
		t.Fatalf("copies %+v", st.Copies)
	}
	if st.Last == nil || st.Last.Upload == nil || !st.Last.Upload.OK || st.Last.Upload.Storage != "box" {
		t.Fatalf("last %+v", st.Last)
	}

	// The oldest on the box is not here: a restore fetches it first.
	f.write(t, "data.txt", "now")
	if err := f.k.Check("shop.example", "data", ids[1]); err != nil {
		t.Fatalf("check of a copy only the box holds: %v", err)
	}
	if _, err := f.k.Restore(ctx, "shop.example", "data", ids[1], RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, "data.txt"); got != "two" {
		t.Fatalf("restored %q, want two", got)
	}
	p, err := f.k.Fetch(ctx, "shop.example", "data", ids[2])
	if err != nil || gunzip(t, p) != "three" {
		t.Fatalf("fetch: %v", err)
	}

	// Deleting a copy deletes it in both places.
	if err := f.k.Delete("shop.example", "data", ids[3]); err != nil {
		t.Fatal(err)
	}
	for _, n := range box.names(t) {
		if n == ids[3] {
			t.Fatal("deleted here, still on the box")
		}
	}
	if _, err := f.k.Path("shop.example", "data", ids[3]); err == nil {
		t.Fatal("deleted, still here")
	}
	if err := f.k.Delete("shop.example", "data", "20200101-000000-manual.dump.gz"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a copy nowhere: %v", err)
	}
}

// A destination that refuses the copy does not lose it: the copy stays
// here whatever keep_local says, the result says why, and it can be sent
// again once the box answers.
func TestACopyTheBoxRefusedStaysHere(t *testing.T) {
	f, box := newRemoteFixture(t)
	ctx := context.Background()
	box.down = errors.New("connection refused")
	var ids []string
	for _, v := range []string{"one", "two"} {
		f.write(t, "data.txt", v)
		c, err := f.k.Backup(ctx, "shop.example", "data", "schedule")
		if err != nil {
			t.Fatalf("the copy itself must not fail: %v", err)
		}
		ids = append(ids, c.ID)
	}
	if got := localIDs(f); len(got) != 2 {
		t.Fatalf("here %v: copies never sent must stay", got)
	}
	list, _ := f.k.List("shop.example")
	st := list[0]
	if st.Last == nil || !st.Last.OK || st.Last.Upload == nil || st.Last.Upload.OK || !strings.Contains(st.Last.Upload.Error, "refused") {
		t.Fatalf("last %+v upload %+v", st.Last, st.Last.Upload)
	}
	if st.StorageError == "" {
		t.Fatal("the box cannot be listed and the status does not say so")
	}
	box.mu.Lock()
	box.down = nil
	box.mu.Unlock()
	f.k.forgetList("shop.example", "data")
	if _, err := f.k.SendAgain(ctx, "shop.example", "data", ids[0]); err != nil {
		t.Fatal(err)
	}
	if got := box.names(t); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("box %v", got)
	}
}

// A backup naming a destination on a node without the module keeps its
// copies here and says so.
func TestNoModuleNoLoss(t *testing.T) {
	f := newFixture(t, remoteSite)
	f.write(t, "data.txt", "x")
	c, err := f.k.Backup(context.Background(), "shop.example", "data", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.k.Path("shop.example", "data", c.ID); err != nil {
		t.Fatal(err)
	}
	list, _ := f.k.List("shop.example")
	if up := list[0].Last.Upload; up == nil || up.OK || !strings.Contains(up.Error, "storage module") {
		t.Fatalf("upload %+v", up)
	}
}

// keep_local 0 is "only at the destination": once a copy is there,
// nothing of it stays on this machine.
func TestOnlyAtTheDestination(t *testing.T) {
	f := newFixture(t, strings.Replace(remoteSite, `"keep_local": 1`, `"keep_local": 0`, 1))
	box := &folderRemote{root: t.TempDir()}
	f.k.opts.Remote = func(string) (storage.Backend, error) { return box, nil }
	for _, v := range []string{"one", "two"} {
		f.write(t, "data.txt", v)
		if _, err := f.k.Backup(context.Background(), "shop.example", "data", "schedule"); err != nil {
			t.Fatal(err)
		}
	}
	if got := localIDs(f); len(got) != 0 {
		t.Fatalf("copies left here: %v", got)
	}
	if got := box.names(t); len(got) != 2 {
		t.Fatalf("box %v", got)
	}
}
