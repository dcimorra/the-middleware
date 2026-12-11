// Package voice is the house's side of the speakers that talk to it: Echos
// running hassmic, or any ESPHome voice device built with
// `api: outgoing_connection:`, that dial this node, are adopted with a key
// of their own, and turn what is said to them into turns of the house's
// conversations. Their light ring, their buttons and what they say are the
// house's to drive through the API.
package voice

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/fsx"
)

// Secrets keeps the devices' keys encrypted on disk (the modules' box).
type Secrets interface {
	Encrypt(plain []byte) (string, error)
	Decrypt(stored string) ([]byte, error)
}

// Device is one speaker the house knows.
type Device struct {
	// ID is the device's MAC as its hello gives it ("aabbccddeeff"),
	// empty until it first connected: a device is added before the house
	// has ever heard from it.
	ID    string `json:"id"`
	Label string `json:"label"`
	// Ref names the device in the API before it has an ID.
	Ref string `json:"ref"`
	// Key is the encrypted Noise key.
	Key      string    `json:"key"`
	Added    time.Time `json:"added"`
	LastSeen time.Time `json:"last_seen,omitempty"`
	Name     string    `json:"name,omitempty"`  // what the device calls itself
	Model    string    `json:"model,omitempty"` // as its device info says
	// Domain and Conversation are where what is said goes: a site (or
	// "" for the house) and the conversation being talked to there.
	Domain       string `json:"domain,omitempty"`
	Conversation string `json:"conversation,omitempty"`
}

// Store is data/voice/devices.json.
type Store struct {
	path    string
	secrets Secrets
	mu      sync.Mutex
}

// OpenStore opens the store under root.
func OpenStore(root string, s Secrets) (*Store, error) {
	dir := filepath.Join(root, "data", "voice")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{path: filepath.Join(dir, "devices.json"), secrets: s}, nil
}

// ErrNoDevice says no device by that reference.
var ErrNoDevice = errors.New("no such speaker")

func (s *Store) load() ([]Device, error) {
	var l []Device
	if err := fsx.ReadJSON(s.path, &l); err != nil && !fsx.IsNotExist(err) {
		return nil, err
	}
	return l, nil
}

func (s *Store) save(l []Device) error {
	sort.Slice(l, func(i, j int) bool { return l[i].Added.Before(l[j].Added) })
	return fsx.WriteJSON(s.path, l, 0o600)
}

// List returns the devices.
func (s *Store) List() ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

func newRef() string {
	b := make([]byte, 6)
	rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// Add makes a device with a new key and returns it with the key in clear,
// the one time it is shown: what goes into the device's configuration.
func (s *Store) Add(label string, now time.Time) (Device, [32]byte, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return Device{}, key, err
	}
	enc, err := s.secrets.Encrypt([]byte(base64.StdEncoding.EncodeToString(key[:])))
	if err != nil {
		return Device{}, key, err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "Echo"
	}
	d := Device{Ref: newRef(), Label: label, Key: enc, Added: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.load()
	if err != nil {
		return Device{}, key, err
	}
	l = append(l, d)
	return d, key, s.save(l)
}

func (s *Store) key(d Device) ([32]byte, bool) {
	var k [32]byte
	plain, err := s.secrets.Decrypt(d.Key)
	if err != nil {
		return k, false
	}
	raw, err := base64.StdEncoding.DecodeString(string(plain))
	if err != nil || len(raw) != 32 {
		return k, false
	}
	copy(k[:], raw)
	return k, true
}

// KeyFor answers the key of the device with that MAC. A MAC the house has
// not seen yet takes the key of the one device added and never connected,
// which is how a new device gets its MAC: added one at a time, each is
// bound by the first device that proves it holds its key. Two waiting at
// once would each be tried against one key, so the newest waits for the
// other; the panel says so.
func (s *Store) KeyFor(mac string) (key [32]byte, ref string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.load()
	if err != nil {
		return key, "", false
	}
	for _, d := range l {
		if d.ID == mac {
			key, ok = s.key(d)
			return key, d.Ref, ok
		}
	}
	for _, d := range l {
		if d.ID == "" {
			key, ok = s.key(d)
			return key, d.Ref, ok
		}
	}
	return key, "", false
}

// Update changes one device by reference (Ref or ID) with f.
func (s *Store) Update(ref string, f func(*Device)) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.load()
	if err != nil {
		return Device{}, err
	}
	for i := range l {
		if l[i].Ref == ref || (l[i].ID != "" && l[i].ID == ref) {
			f(&l[i])
			return l[i], s.save(l)
		}
	}
	return Device{}, ErrNoDevice
}

// Get returns one device by reference.
func (s *Store) Get(ref string) (Device, error) {
	l, err := s.List()
	if err != nil {
		return Device{}, err
	}
	for _, d := range l {
		if d.Ref == ref || (d.ID != "" && d.ID == ref) {
			return d, nil
		}
	}
	return Device{}, ErrNoDevice
}

// Remove forgets a device and its key.
func (s *Store) Remove(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.load()
	if err != nil {
		return err
	}
	for i := range l {
		if l[i].Ref == ref || (l[i].ID != "" && l[i].ID == ref) {
			return s.save(append(l[:i], l[i+1:]...))
		}
	}
	return ErrNoDevice
}
