// Package storage is the module that gives a node places outside itself
// to keep files: storage boxes, FTP accounts, WebDAV shares, S3 buckets,
// SMB shares, any server reached over SSH (internal/storage speaks them).
// The operator names each one once, with its credentials, on the node;
// with the module on, a site's backup can say which of them its copies go
// to (manifest backups.<name>.storage), and only ever learns the name.
//
// The module itself asks for nothing: switched on, its card lists the
// destinations, and each is added, tested (a file written, read back and
// deleted, for real) and removed there. Its destinations are the node's,
// like its SSH keys, so it is never carried to another node: a key made
// here is installed on the box by hand, and another node makes its own.
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/dcimorra/the-middleware/internal/modules"
	"github.com/dcimorra/the-middleware/internal/storage"
)

// Key is the module's key.
const Key = "storage"

// Module is the storage module.
type Module struct {
	mgr   *modules.Manager
	Store *storage.Store
	// Open builds a backend; tests put fakes here.
	Open func(name string) (storage.Backend, error)
}

// New builds the module over the node's store.
func New(mgr *modules.Manager, st *storage.Store) *Module {
	m := &Module{mgr: mgr, Store: st}
	m.Open = st.Open
	return m
}

func (m *Module) Key() string  { return Key }
func (m *Module) Name() string { return "Storage" }
func (m *Module) Description() string {
	return "Places outside this node for the sites' backups: SFTP, SCP, rsync, FTP/FTPS, WebDAV, SMB or S3 (a storage box, a NAS, a bucket)"
}
func (m *Module) Needs() []modules.Need { return nil }
func (m *Module) Verify(context.Context, modules.Config) []modules.Line {
	return []modules.Line{modules.OK("nothing to verify: each destination is tested on its own once added")}
}
func (m *Module) Install(context.Context, modules.Config, func(string)) error { return nil }
func (m *Module) Enable(context.Context, modules.Config) error                { return nil }
func (m *Module) Disable(context.Context) error                               { return nil }

// NodeBound: the destinations and their keys are this machine's.
func (m *Module) NodeBound() bool { return true }

// ErrOff says the module is not on in this node.
var ErrOff = errors.New("the storage module is off in this node")

// Remote is a destination's backend, for the backups that send their
// copies to it.
func (m *Module) Remote(name string) (storage.Backend, error) {
	if !m.mgr.Enabled(Key) {
		return nil, ErrOff
	}
	return m.Open(name)
}

// Choice is a destination as a site sees it: its name and what it is,
// never where or as whom.
type Choice struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Note     string `json:"note,omitempty"`
}

// Choices are the destinations a site's backup may name; none while the
// module is off.
func (m *Module) Choices() []Choice {
	if !m.mgr.Enabled(Key) {
		return nil
	}
	l, err := m.Store.List()
	if err != nil {
		return nil
	}
	out := make([]Choice, 0, len(l))
	for _, v := range l {
		out = append(out, Choice{Name: v.Name, Protocol: v.Protocol, Note: v.Note})
	}
	return out
}

// Routes are mounted under /api/v1/modules/storage/ and answer while the
// module is on.
func (m *Module) Routes() map[string]http.Handler {
	return map[string]http.Handler{
		"GET /destinations":              http.HandlerFunc(m.handleList),
		"PUT /destinations/{name}":       http.HandlerFunc(m.handleSave),
		"DELETE /destinations/{name}":    http.HandlerFunc(m.handleDelete),
		"POST /destinations/{name}/test": http.HandlerFunc(m.handleTest),
		"POST /destinations/{name}/key":  http.HandlerFunc(m.handleKey),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, storage.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, storage.ErrInvalid):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) {
	l, err := m.Store.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	defaults := map[string]int{}
	for _, p := range storage.Protocols {
		defaults[p] = storage.DefaultPort(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"destinations": l, "protocols": storage.Protocols, "ports": defaults})
}

func (m *Module) handleSave(w http.ResponseWriter, r *http.Request) {
	var d storage.Destination
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&d); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the body is a destination: " + err.Error()})
		return
	}
	d.Name = r.PathValue("name")
	v, err := m.Store.Save(d)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (m *Module) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := m.Store.Delete(r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTest writes, lists, reads back and deletes a small file: the
// one proof that the first night's copy will land.
func (m *Module) handleTest(w http.ResponseWriter, r *http.Request) {
	b, err := m.Open(r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	lines := storage.Test(ctx, b)
	writeJSON(w, http.StatusOK, map[string]any{"ok": !storage.Failed(lines), "lines": lines})
}

// handleKey makes a new SSH key for the destination, or takes the one
// given ({"private": "-----BEGIN…"}).
func (m *Module) handleKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Private string `json:"private"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	var v storage.View
	var err error
	if body.Private != "" {
		v, err = m.Store.SetKey(r.PathValue("name"), body.Private)
	} else {
		v, err = m.Store.NewKey(r.PathValue("name"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
