package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/esphome/esphometest"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/modules"
	"github.com/dcimorra/the-middleware/internal/secrets"
	"github.com/dcimorra/the-middleware/internal/voice"
)

type sttFake struct{ text string }

func (s sttFake) Transcribe(ctx context.Context, pcm []byte) (string, error) { return s.text, nil }

type ttsFake struct {
	mu   sync.Mutex
	said []string
}

func (t *ttsFake) Speak(ctx context.Context, text string) ([]byte, error) {
	t.mu.Lock()
	t.said = append(t.said, text)
	t.mu.Unlock()
	return []byte("RIFF....WAVEfmt fake"), nil
}

func (t *ttsFake) all() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.said...)
}

type brainFake struct {
	mu   sync.Mutex
	sent []string
}

func (b *brainFake) Sites() []string                     { return []string{"ejemplo.com"} }
func (b *brainFake) Open(d string) (string, error)       { return d + "#1", nil }
func (b *brainFake) Latest(d string) (string, error)     { return d + "#1", nil }
func (b *brainFake) Last(n string) (string, bool, error) { return "Voz: Hecho.", false, nil }
func (b *brainFake) Stop(n string) error                 { return nil }
func (b *brainFake) Wait(ctx context.Context, n string, t time.Duration) (string, bool) {
	return "Voz: Todo en orden.\nDetalle largo.", true
}
func (b *brainFake) Send(name, text, note string) error {
	b.mu.Lock()
	b.sent = append(b.sent, name+": "+text)
	b.mu.Unlock()
	return nil
}

func freePort(t *testing.T) int {
	for i := 0; i < 20; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if l2, err := net.Listen("tcp", ":"+strconv.Itoa(p+1)); err == nil {
			l2.Close()
			return p
		}
	}
	t.Fatal("no two free ports in a row")
	return 0
}

func call(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, &b))
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A speaker from its adding to its talking: the module is switched on, a
// speaker is added and its key shown with the lines for hassmic.conf, a
// device dials in with that key and comes online, its ring is lit, it is
// made to say something, it is spoken to and answers, its action runs, and
// once removed it is let go of.
func TestASpeakerIsAddedDialsInAndIsDriven(t *testing.T) {
	t.Setenv(secrets.EnvKey, "")
	root := t.TempDir()
	mgr, err := modules.New(root, events.New(""))
	if err != nil {
		t.Fatal(err)
	}
	box, err := modules.OpenBoxSecrets(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := voice.OpenStore(root, box)
	if err != nil {
		t.Fatal(err)
	}
	brain := &brainFake{}
	m := New(mgr, st, brain)
	tts := &ttsFake{}
	m.Hub.STT, m.Hub.TTS = sttFake{text: "Nueva conversación en ejemplo.com: mira los logs"}, tts
	m.Logf = t.Logf
	mgr.Register(m)
	// sherpa-onnx as installed, so switching on fetches nothing
	for _, p := range []string{"bin/sherpa-onnx-offline", "bin/sherpa-onnx-offline-tts",
		"models/sherpa-onnx-whisper-small/small-tokens.txt", "models/" + voice.DefaultVoice + "/tokens.txt"} {
		f := filepath.Join(root, "modules", "voice", p)
		os.MkdirAll(filepath.Dir(f), 0o755)
		os.WriteFile(f, nil, 0o755)
	}
	port := freePort(t)
	lines, err := mgr.Enable(context.Background(), Key, modules.Config{"port": strconv.Itoa(port), "host": "127.0.0.1"}, nil)
	if err != nil {
		t.Fatalf("enable: %v %+v", err, lines)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { m.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	if got := m.PublicPorts(); len(got) != 1 || got[0].From != port || got[0].To != port+1 {
		t.Fatalf("public ports %+v", got)
	}

	api := http.NewServeMux()
	for pattern, h := range m.Routes() {
		api.Handle(pattern, h)
	}
	code, added := call(t, api, "POST", "/devices", map[string]string{"label": "Salón"})
	if code != http.StatusCreated {
		t.Fatalf("add: %d %v", code, added)
	}
	server := "127.0.0.1:" + strconv.Itoa(port)
	if added["server"] != server || !strings.Contains(added["conf"].(string), "OUTGOING="+server+"\nOUTGOING_KEY="+added["key"].(string)) {
		t.Fatalf("the lines for hassmic.conf: %v", added)
	}
	if code, _ := call(t, api, "POST", "/devices", map[string]string{"label": "Cocina"}); code != http.StatusConflict {
		t.Fatalf("a second speaker while the first waits: %d", code)
	}
	raw, _ := base64.StdEncoding.DecodeString(added["key"].(string))
	var key [32]byte
	copy(key[:], raw)

	var dev *esphometest.Device
	waitFor(t, "the listener", func() bool {
		dev = &esphometest.Device{Name: "echo-salon", MAC: "aabbccddeeff", Key: key}
		return dev.Dial(server) == nil
	})
	select {
	case <-dev.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("the house never subscribed")
	}
	defer dev.Close()
	_, list := call(t, api, "GET", "/devices", nil)
	d0 := list["devices"].([]any)[0].(map[string]any)
	if d0["online"] != true || d0["waiting"] != false || d0["id"] != "aabbccddeeff" || d0["model"] != "Fake Echo" {
		t.Fatalf("listed %v", d0)
	}
	ref := d0["ref"].(string)

	// a stranger with another key is not let in
	stranger := &esphometest.Device{Name: "x", MAC: "112233445566", Key: [32]byte{1}}
	if err := stranger.Dial(server); err == nil {
		stranger.Close()
		t.Fatal("a device with a key the house never made got in")
	}

	if code, out := call(t, api, "POST", "/devices/"+ref+"/ring", map[string]any{"on": true, "rgb": []int{255, 0, 0}, "effect": "Spin"}); code != http.StatusOK {
		t.Fatalf("ring: %d %v", code, out)
	}
	waitFor(t, "the ring's command", func() bool { return len(dev.Snapshot().Lights) == 1 })
	lc := dev.Snapshot().Lights[0]
	if lc.Key != esphometest.KeyRing || lc.On == nil || !*lc.On || lc.RGB == nil || lc.RGB[0] != 1 || lc.RGB[1] != 0 || lc.Effect != "Spin" {
		t.Fatalf("the ring got %+v", lc)
	}

	if code, out := call(t, api, "POST", "/devices/"+ref+"/say", map[string]string{"text": "Hola desde la casa"}); code != http.StatusOK {
		t.Fatalf("say: %d %v", code, out)
	}
	waitFor(t, "the announcement fetched", func() bool { return len(dev.Snapshot().Fetched) == 1 })

	dev.Speak(600, 1200, 1)
	waitFor(t, "the reply fetched", func() bool { return len(dev.Snapshot().Fetched) == 2 })
	rec := dev.Snapshot()
	if len(rec.Texts) < 2 || rec.Texts[0] != "Nueva conversación en ejemplo.com: mira los logs" || rec.Texts[1] != "Todo en orden." {
		t.Fatalf("the run said %q", rec.Texts)
	}
	if brain.sent[0] != "ejemplo.com#1: mira los logs" {
		t.Fatalf("sent %q", brain.sent)
	}
	if _, list = call(t, api, "GET", "/devices", nil); list["devices"].([]any)[0].(map[string]any)["conversation"] != "ejemplo.com#1" {
		t.Fatalf("the speaker does not follow its new conversation: %v", list)
	}

	if code, out := call(t, api, "POST", "/devices/"+ref+"/action", map[string]any{"name": "light_ring_live_frame", "args": map[string]any{"colors": []string{"#ff0000"}, "brightness": 200}}); code != http.StatusOK {
		t.Fatalf("action: %d %v", code, out)
	}
	waitFor(t, "the action", func() bool { return len(dev.Snapshot().Actions) == 1 })

	if code, _ := call(t, api, "DELETE", "/devices/"+ref, nil); code != http.StatusOK {
		t.Fatalf("remove: %d", code)
	}
	waitFor(t, "the link closed", func() bool { return dev.Err() != nil })
	if err := (&esphometest.Device{Name: "echo-salon", MAC: "aabbccddeeff", Key: key}).Dial(server); err == nil {
		t.Fatal("a removed speaker got in again")
	}
}
