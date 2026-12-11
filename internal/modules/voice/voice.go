// Package voice is the module that lets speakers talk to the house: an
// Echo running hassmic (github.com/Gamer92000/echo-dot-assist, with the
// outgoing link), or any ESPHome voice device built with
// `api: outgoing_connection:`, dials this node, is let in by a key of its
// own, and what is said to it goes to the house's conversations; its light
// ring and its voice are the house's to drive (internal/voice).
//
// The devices dial in, the house never reaches out: an Echo at home is
// behind its owner's router and its own firewall, which takes connections
// from the home network alone. So the module listens on a public port of
// this node (6054, ESPHome's default for the outgoing link) and serves the
// replies the devices fetch on the next one, both opened in the machine's
// firewall while the module is on. Speech is understood and spoken on the
// node, by sherpa-onnx's programs and models, installed when the module is
// switched on.
package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/esphome"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/modules"
	"github.com/dcimorra/the-middleware/internal/voice"
)

// Key is the module's key.
const Key = "voice"

// DefaultPort is where devices dial: ESPHome's default for
// `outgoing_connection: port:`. The replies are served on the next one.
const DefaultPort = 6054

// Module is the voice module.
type Module struct {
	mgr    *modules.Manager
	Store  *voice.Store
	Hub    *voice.Hub
	Sherpa *voice.Sherpa
	// PublicHost is this node's public address, for the lines a device is
	// configured with and the replies' URLs.
	PublicHost func() string
	Sources    voice.Sources
	Logf       func(string, ...any)

	mu      sync.Mutex
	running context.CancelFunc
	runPort int
	done    chan struct{}
	lastErr string
}

// New builds the module. brain is the house's conversations.
func New(mgr *modules.Manager, store *voice.Store, brain voice.Brain) *Module {
	dir := filepath.Join(mgr.Root(), "modules", "voice")
	sh := &voice.Sherpa{Dir: dir}
	return &Module{mgr: mgr, Store: store, Sherpa: sh, Sources: voice.DefaultSources,
		Hub: &voice.Hub{Store: store, STT: sh, TTS: sh, Brain: brain}}
}

func (m *Module) Key() string  { return Key }
func (m *Module) Name() string { return "Voice" }
func (m *Module) Description() string {
	return "Speakers that talk to the house: an Echo with hassmic, or an ESPHome voice device, dials this node and is let in by its own key; what is said to it goes to the conversations, and its light ring and voice are driven from here"
}

// NodeBound: the devices dial this node, with keys made here.
func (m *Module) NodeBound() bool { return true }

func (m *Module) Needs() []modules.Need {
	return []modules.Need{
		{Key: "port", Label: "Port the speakers dial", Optional: true, Local: true,
			Help: fmt.Sprintf("TCP, opened in this node's firewall; the replies are served on the next one. Empty is %d, ESPHome's own", DefaultPort)},
		{Key: "host", Label: "Address the speakers dial", Optional: true, Local: true,
			Help: "This node's public address or a name pointing at it; empty is the address the internet sees"},
		{Key: "whisper", Label: "Speech model", Optional: true, Options: []string{"base", "small", "medium"},
			Labels: map[string]string{"base": "base: fast, rougher", "small": "small: good Spanish, ~1 s more", "medium": "medium: best, needs 2 GB of RAM"},
			Help:   "Whisper, run on this node. Empty is small"},
		{Key: "voice", Label: "Voice", Optional: true, Options: []string{voice.DefaultVoice, "vits-piper-es_ES-sharvard-medium", "vits-piper-es_MX-claude-high"},
			Help: "A Piper voice, run on this node. Empty is " + voice.DefaultVoice},
		{Key: "language", Label: "Language", Optional: true, Help: "What the speakers are spoken to in, as Whisper names it. Empty is es"},
	}
}

func port(cfg modules.Config) (int, error) {
	if cfg["port"] == "" {
		return DefaultPort, nil
	}
	p, err := strconv.Atoi(cfg["port"])
	if err != nil || p < 1024 || p > 65534 {
		return 0, fmt.Errorf("the port must be a number from 1024 to 65534, not %q", cfg["port"])
	}
	return p, nil
}

func (m *Module) Verify(ctx context.Context, cfg modules.Config) []modules.Line {
	var out []modules.Line
	p, err := port(cfg)
	if err != nil {
		return []modules.Line{modules.Fail(err.Error())}
	}
	for _, q := range []int{p, p + 1} {
		if l, err := net.Listen("tcp", ":"+strconv.Itoa(q)); err != nil && !m.listening(q) {
			out = append(out, modules.Fail(fmt.Sprintf("port %d is taken on this node: %v", q, err)))
		} else if err == nil {
			l.Close()
		}
	}
	if !modules.Failed(out) {
		out = append(out, modules.OK(fmt.Sprintf("ports %d (speakers) and %d (their replies) are free", p, p+1)))
	}
	if w := cfg["whisper"]; w != "" && w != "base" && w != "small" && w != "medium" && w != "tiny" {
		out = append(out, modules.Fail("the speech model is tiny, base, small or medium"))
	}
	if m.Sherpa.Installed() {
		out = append(out, modules.OK("sherpa-onnx and its models are installed"))
	} else {
		out = append(out, modules.Skip("sherpa-onnx and its models are fetched when the module is switched on (some 500 MB)"))
	}
	return out
}

func (m *Module) listening(p int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running != nil && (p == m.runPort || p == m.runPort+1)
}

func (m *Module) configure(cfg modules.Config) {
	m.Sherpa.Whisper, m.Sherpa.Voice, m.Sherpa.Language = cfg["whisper"], cfg["voice"], cfg["language"]
}

func (m *Module) Install(ctx context.Context, cfg modules.Config, progress func(string)) error {
	m.configure(cfg)
	return m.Sherpa.Install(ctx, m.Sources, progress)
}

func (m *Module) Enable(ctx context.Context, cfg modules.Config) error { return nil }

func (m *Module) Disable(ctx context.Context) error {
	m.stop()
	return nil
}

// Run keeps the listeners up while the module is on, with the port its
// config names, and down while it is off: looked at every few seconds, as
// the store is changed by the panel and by the CLI alike.
func (m *Module) Run(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		m.reconcile(ctx)
		select {
		case <-ctx.Done():
			m.stop()
			return
		case <-t.C:
		}
	}
}

func (m *Module) reconcile(ctx context.Context) {
	cfg, err := m.mgr.Config(Key)
	if err != nil || !m.mgr.Enabled(Key) {
		m.stop()
		return
	}
	p, err := port(cfg)
	if err != nil {
		m.stop()
		return
	}
	m.configure(cfg)
	m.mu.Lock()
	same := m.running != nil && m.runPort == p
	m.mu.Unlock()
	if same {
		return
	}
	m.stop()
	m.start(ctx, p, cfg["host"])
}

func (m *Module) host(cfgHost string) string {
	if cfgHost != "" {
		return cfgHost
	}
	if m.PublicHost != nil {
		return m.PublicHost()
	}
	return ""
}

func (m *Module) start(ctx context.Context, p int, cfgHost string) {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(p))
	if err != nil {
		m.fail(fmt.Sprintf("port %d: %v", p, err))
		return
	}
	al, err := net.Listen("tcp", ":"+strconv.Itoa(p+1))
	if err != nil {
		l.Close()
		m.fail(fmt.Sprintf("port %d: %v", p+1, err))
		return
	}
	h := m.host(cfgHost)
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		h = "[" + h + "]"
	}
	m.Hub.AudioBase = "http://" + h + ":" + strconv.Itoa(p+1)
	m.Hub.Logf = m.Logf
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	srv := &http.Server{Handler: m.Hub.Clips(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-rctx.Done()
		srv.Close()
	}()
	go srv.Serve(al)
	go func() {
		defer close(done)
		m.Hub.Serve(rctx, l)
	}()
	m.mu.Lock()
	m.running, m.runPort, m.done, m.lastErr = cancel, p, done, ""
	m.mu.Unlock()
}

func (m *Module) fail(msg string) {
	m.mu.Lock()
	changed := m.lastErr != msg
	m.lastErr = msg
	m.mu.Unlock()
	if changed && m.Logf != nil {
		m.Logf("voice: %s", msg)
	}
}

func (m *Module) stop() {
	m.mu.Lock()
	cancel, done := m.running, m.done
	m.running, m.done = nil, nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// PublicPorts are the ports the machine's firewall must let in while the
// module is on (engine.SetHousePublic).
func (m *Module) PublicPorts() []manifest.PublicPort {
	if !m.mgr.Enabled(Key) {
		return nil
	}
	cfg, err := m.mgr.Config(Key)
	if err != nil {
		return nil
	}
	p, err := port(cfg)
	if err != nil {
		return nil
	}
	return []manifest.PublicPort{{From: p, To: p + 1, Proto: "tcp"}}
}

// Routes are mounted under /api/v1/modules/voice/.
func (m *Module) Routes() map[string]http.Handler {
	return map[string]http.Handler{
		"GET /devices":                http.HandlerFunc(m.handleList),
		"POST /devices":               http.HandlerFunc(m.handleAdd),
		"PUT /devices/{ref}":          http.HandlerFunc(m.handleRename),
		"DELETE /devices/{ref}":       http.HandlerFunc(m.handleRemove),
		"POST /devices/{ref}/say":     http.HandlerFunc(m.handleSay),
		"POST /devices/{ref}/ring":    http.HandlerFunc(m.handleRing),
		"GET /devices/{ref}/entities": http.HandlerFunc(m.handleEntities),
		"POST /devices/{ref}/press":   http.HandlerFunc(m.handlePress),
		"POST /devices/{ref}/action":  http.HandlerFunc(m.handleAction),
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
	case errors.Is(err, voice.ErrNoDevice):
		status = http.StatusNotFound
	case errors.Is(err, voice.ErrOffline):
		status = http.StatusConflict
	case errors.Is(err, errBad):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

var errBad = errors.New("bad request")

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(v); err != nil {
		return fmt.Errorf("%w: %v", errBad, err)
	}
	return nil
}

// DeviceView is a device as the panel lists it: never its key.
type DeviceView struct {
	Ref          string    `json:"ref"`
	ID           string    `json:"id,omitempty"`
	Label        string    `json:"label"`
	Name         string    `json:"name,omitempty"`
	Model        string    `json:"model,omitempty"`
	Added        time.Time `json:"added"`
	LastSeen     time.Time `json:"last_seen,omitzero"`
	Online       bool      `json:"online"`
	Waiting      bool      `json:"waiting"` // added, never connected
	Domain       string    `json:"domain,omitempty"`
	Conversation string    `json:"conversation,omitempty"`
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) {
	l, err := m.Store.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	online := m.Hub.Online()
	out := make([]DeviceView, 0, len(l))
	for _, d := range l {
		_, on := online[d.Ref]
		out = append(out, DeviceView{Ref: d.Ref, ID: d.ID, Label: d.Label, Name: d.Name, Model: d.Model, Added: d.Added,
			LastSeen: d.LastSeen, Online: on, Waiting: d.ID == "", Domain: d.Domain, Conversation: d.Conversation})
	}
	cfg, _ := m.mgr.Config(Key)
	p, _ := port(cfg)
	m.mu.Lock()
	running, lastErr := m.running != nil, m.lastErr
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"devices": out, "listening": running, "error": lastErr,
		"server": m.server(cfg, p), "installed": m.Sherpa.Installed()})
}

func (m *Module) server(cfg modules.Config, p int) string {
	h := m.host(cfg["host"])
	if h == "" {
		return ""
	}
	return net.JoinHostPort(h, strconv.Itoa(p))
}

// handleAdd makes a device and answers its key, the one time it is shown,
// with the lines that configure an Echo to dial this node with it.
func (m *Module) handleAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label string `json:"label"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	l, err := m.Store.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, d := range l {
		if d.ID == "" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "«" + d.Label + "» is still waiting for its first connection: add the next speaker once it has connected, or remove it"})
			return
		}
	}
	d, key, err := m.Store.Add(body.Label, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	k := base64.StdEncoding.EncodeToString(key[:])
	cfg, _ := m.mgr.Config(Key)
	p, _ := port(cfg)
	srv := m.server(cfg, p)
	writeJSON(w, http.StatusCreated, map[string]any{"ref": d.Ref, "label": d.Label, "key": k, "server": srv,
		"conf": "OUTGOING=" + srv + "\nOUTGOING_KEY=" + k + "\n"})
}

func (m *Module) handleRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label string `json:"label"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		writeErr(w, fmt.Errorf("%w: a name is needed", errBad))
		return
	}
	d, err := m.Store.Update(r.PathValue("ref"), func(d *voice.Device) { d.Label = label })
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ref": d.Ref, "label": d.Label})
}

func (m *Module) handleRemove(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	if err := m.Store.Remove(ref); err != nil {
		writeErr(w, err)
		return
	}
	if s, err := m.Hub.Session(ref); err == nil {
		s.Close() // its key is gone: so is its link
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

func (m *Module) handleSay(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" || len(text) > 2000 {
		writeErr(w, fmt.Errorf("%w: something to say, up to 2000 characters", errBad))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := m.Hub.Say(ctx, r.PathValue("ref"), text); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"said": true})
}

// RingBody is a light command as the API takes it: colours 0-255, the
// brightness 0-1, an effect by the name the device lists.
type RingBody struct {
	Light      string   `json:"light,omitempty"` // object id or name; the first light when empty
	On         *bool    `json:"on,omitempty"`
	RGB        []int    `json:"rgb,omitempty"`
	Brightness *float32 `json:"brightness,omitempty"`
	Effect     *string  `json:"effect,omitempty"`
	Transition *uint32  `json:"transition_ms,omitempty"`
	Flash      *uint32  `json:"flash_ms,omitempty"`
}

func (m *Module) handleRing(w http.ResponseWriter, r *http.Request) {
	var body RingBody
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	s, err := m.Hub.Session(r.PathValue("ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var light esphome.Entity
	found := false
	for _, e := range s.Entities {
		if e.Kind == "light" && (body.Light == "" || e.ObjectID == body.Light || e.Name == body.Light) {
			light, found = e, true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this speaker lists no such light (hassmic lists its ring once root installed its animations)"})
		return
	}
	cmd := esphome.LightCommand{On: body.On, Brightness: body.Brightness, Effect: body.Effect, Transition: body.Transition, Flash: body.Flash}
	if body.RGB != nil {
		if len(body.RGB) != 3 {
			writeErr(w, fmt.Errorf("%w: rgb is three numbers from 0 to 255", errBad))
			return
		}
		var c [3]float32
		for i, v := range body.RGB {
			if v < 0 || v > 255 {
				writeErr(w, fmt.Errorf("%w: rgb is three numbers from 0 to 255", errBad))
				return
			}
			c[i] = float32(v) / 255
		}
		cmd.RGB = &c
	}
	if err := s.SetLight(light.Key, cmd); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"light": light.Name})
}

func (m *Module) handleEntities(w http.ResponseWriter, r *http.Request) {
	s, err := m.Hub.Session(r.PathValue("ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var lights []esphome.LightState
	for _, e := range s.Entities {
		if e.Kind == "light" {
			if st, ok := s.Light(e.Key); ok {
				lights = append(lights, st)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"info": s.Info, "entities": s.Entities, "lights": lights})
}

func (m *Module) handlePress(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Button string `json:"button"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	s, err := m.Hub.Session(r.PathValue("ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	e, ok := s.Entity("button", body.Button)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such button"})
		return
	}
	if err := s.Press(e.Key); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"pressed": true})
}

// handleAction runs one of the device's actions (hassmic's light ring
// live frames and animations are actions: light_ring_live_frame and
// friends), with its arguments by name.
func (m *Module) handleAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	s, err := m.Hub.Session(r.PathValue("ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	e, ok := s.Entity("service", body.Name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such action"})
		return
	}
	args := map[string]any{}
	for k, v := range body.Args {
		switch x := v.(type) {
		case float64:
			if x == float64(int(x)) && argType(e, k) == 1 {
				args[k] = int(x)
			} else {
				args[k] = x
			}
		case []any:
			var list []string
			for _, it := range x {
				list = append(list, fmt.Sprint(it))
			}
			args[k] = list
		default:
			args[k] = v
		}
	}
	if err := s.Execute(e, args); err != nil {
		writeErr(w, fmt.Errorf("%w: %v", errBad, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"done": true})
}

func argType(e esphome.Entity, name string) int {
	for _, a := range e.Args {
		if a.Name == name {
			return a.Type
		}
	}
	return -1
}
