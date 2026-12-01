package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/secrets"
)

// Store keeps a node's destinations under data/storage: the list in
// destinations.json with every password encrypted with the modules' key
// (as data/modules.json keeps tokens), each SSH key in keys/<name>, and
// the hosts met in known_hosts. All of it is this machine's: another node
// keeps its own, and a key never leaves the node that made it.
type Store struct {
	root string
	box  *secrets.Box
	mu   sync.Mutex
}

// ErrNotFound says no destination has that name.
var ErrNotFound = errors.New("no such destination")

type storeFile struct {
	Destinations map[string]Destination `json:"destinations"`
}

// OpenStore opens the store of the installation at root.
func OpenStore(root string) (*Store, error) {
	box, err := secrets.Open(root)
	if err != nil {
		return nil, err
	}
	return &Store{root: root, box: box}, nil
}

func (s *Store) dir() string             { return filepath.Join(s.root, "data", "storage") }
func (s *Store) file() string            { return filepath.Join(s.dir(), "destinations.json") }
func (s *Store) keyFile(n string) string { return filepath.Join(s.dir(), "keys", n) }

// Env is what a destination's backend needs of this machine.
func (s *Store) Env(name string) Env {
	return Env{Key: s.keyFile(name), KnownHosts: filepath.Join(s.dir(), "known_hosts"), Temp: filepath.Join(s.dir(), "tmp")}
}

func (s *Store) read() (storeFile, error) {
	var f storeFile
	if err := fsx.ReadJSON(s.file(), &f); err != nil && !fsx.IsNotExist(err) {
		return f, err
	}
	if f.Destinations == nil {
		f.Destinations = map[string]Destination{}
	}
	return f, nil
}

func (s *Store) write(f storeFile) error {
	if err := os.MkdirAll(s.dir(), 0o700); err != nil {
		return err
	}
	return fsx.WriteJSON(s.file(), f, 0o600)
}

// View is a destination as the panel and the API show it: never its
// password, and, for the SSH protocols, the public key to install.
type View struct {
	Destination
	HasPassword bool   `json:"has_password"`
	PublicKey   string `json:"public_key,omitempty"`
}

// List is every destination, by name, without secrets.
func (s *Store) List() ([]View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]View, 0, len(f.Destinations))
	for _, d := range f.Destinations {
		out = append(out, s.view(d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) view(d Destination) View {
	v := View{Destination: d, HasPassword: d.Password != ""}
	v.Password = ""
	if UsesSSH(d.Protocol) {
		v.PublicKey, _ = ReadPublicKey(s.keyFile(d.Name), "middleware-"+d.Name)
	}
	return v
}

// Names are the destinations' names.
func (s *Store) Names() []string {
	l, _ := s.List()
	out := make([]string, 0, len(l))
	for _, v := range l {
		out = append(out, v.Name)
	}
	return out
}

// Get is a destination with its password in clear, for the house's own
// use.
func (s *Store) Get(name string) (Destination, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return Destination{}, err
	}
	d, ok := f.Destinations[name]
	if !ok {
		return Destination{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if d.Password != "" {
		plain, err := s.box.Decrypt(d.Password)
		if err != nil {
			return Destination{}, fmt.Errorf("%s: the password cannot be read with this node's key: %w", name, err)
		}
		d.Password = plain
	}
	return d, nil
}

// Save writes d. An empty password keeps the one stored (the panel never
// shows it back). A destination of an SSH protocol gets a key of its own
// the first time, whose public half the view shows.
func (s *Store) Save(d Destination) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return View{}, err
	}
	if d.Password == "" {
		if old, ok := f.Destinations[d.Name]; ok && old.Password != "" {
			if plain, err := s.box.Decrypt(old.Password); err == nil {
				d.Password = plain
			}
		}
	}
	if err := d.Check(); err != nil {
		return View{}, err
	}
	if UsesSSH(d.Protocol) && !fsx.IsFile(s.keyFile(d.Name)) {
		priv, _, err := NewKey("middleware-" + d.Name)
		if err != nil {
			return View{}, err
		}
		if err := s.writeKey(d.Name, priv); err != nil {
			return View{}, err
		}
	}
	stored := d
	if d.Password != "" {
		if stored.Password, err = s.box.Encrypt(d.Password); err != nil {
			return View{}, err
		}
	}
	f.Destinations[d.Name] = stored
	if err := s.write(f); err != nil {
		return View{}, err
	}
	return s.view(stored), nil
}

func (s *Store) writeKey(name string, priv []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.keyFile(name)), 0o700); err != nil {
		return err
	}
	return fsx.WriteAtomic(s.keyFile(name), priv, 0o600)
}

// SetKey replaces a destination's SSH key with one the operator already
// has installed on the server.
func (s *Store) SetKey(name, private string) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return View{}, err
	}
	d, ok := f.Destinations[name]
	if !ok {
		return View{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if !UsesSSH(d.Protocol) {
		return View{}, fmt.Errorf("%w: %s does not use an SSH key", ErrInvalid, d.Protocol)
	}
	raw, err := ImportKey(private)
	if err != nil {
		return View{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := s.writeKey(name, raw); err != nil {
		return View{}, err
	}
	return s.view(d), nil
}

// NewKey replaces a destination's SSH key with a new one: for a key that
// may have been seen by someone else.
func (s *Store) NewKey(name string) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return View{}, err
	}
	d, ok := f.Destinations[name]
	if !ok {
		return View{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	priv, _, err := NewKey("middleware-" + name)
	if err != nil {
		return View{}, err
	}
	if err := s.writeKey(name, priv); err != nil {
		return View{}, err
	}
	return s.view(d), nil
}

// Delete forgets a destination and its key. What it holds on the server
// stays there.
func (s *Store) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return err
	}
	if _, ok := f.Destinations[name]; !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	delete(f.Destinations, name)
	if err := s.write(f); err != nil {
		return err
	}
	_ = os.Remove(s.keyFile(name))
	return nil
}

// Open is the backend of a destination by name.
func (s *Store) Open(name string) (Backend, error) {
	d, err := s.Get(name)
	if err != nil {
		return nil, err
	}
	return Open(d, s.Env(name))
}
