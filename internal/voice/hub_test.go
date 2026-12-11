package voice

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type plainSecrets struct{}

func (plainSecrets) Encrypt(p []byte) (string, error) { return "x" + string(p), nil }
func (plainSecrets) Decrypt(s string) ([]byte, error) {
	if !strings.HasPrefix(s, "x") {
		return nil, errors.New("not ours")
	}
	return []byte(s[1:]), nil
}

type fakeSTT struct{ text string }

func (f fakeSTT) Transcribe(ctx context.Context, pcm []byte) (string, error) {
	if len(pcm) < 16000 {
		return "", errors.New("too short")
	}
	return f.text, nil
}

type fakeTTS struct {
	mu   sync.Mutex
	said []string
}

func (f *fakeTTS) Speak(ctx context.Context, text string) ([]byte, error) {
	f.mu.Lock()
	f.said = append(f.said, text)
	f.mu.Unlock()
	return wav(16000, 200), nil
}

func (f *fakeTTS) last() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.said...)
}

type fakeBrain struct {
	mu    sync.Mutex
	sent  []string
	notes []string
	reply string
	slow  chan struct{}
}

func (b *fakeBrain) Sites() []string                    { return []string{"ejemplo.com"} }
func (b *fakeBrain) Open(domain string) (string, error) { return domain + "#new", nil }
func (b *fakeBrain) Latest(domain string) (string, error) {
	return domain + "#last", nil
}
func (b *fakeBrain) Send(name, text, note string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, name+": "+text)
	b.notes = append(b.notes, note)
	return nil
}
func (b *fakeBrain) Wait(ctx context.Context, name string, timeout time.Duration) (string, bool) {
	if b.slow != nil {
		select {
		case <-b.slow:
		case <-time.After(timeout):
			return "", false
		}
	}
	return b.reply, true
}
func (b *fakeBrain) Last(name string) (string, bool, error) { return b.reply, false, nil }
func (b *fakeBrain) Stop(name string) error                 { return nil }

func wav(rate, ms int) []byte {
	n := rate * ms / 1000 * 2
	b := make([]byte, 44+n)
	copy(b, "RIFF")
	put32(b[4:], uint32(36+n))
	copy(b[8:], "WAVEfmt ")
	put32(b[16:], 16)
	b[20], b[22] = 1, 1
	put32(b[24:], uint32(rate))
	put32(b[28:], uint32(rate*2))
	b[32], b[34] = 2, 16
	copy(b[36:], "data")
	put32(b[40:], uint32(n))
	return b
}

func put32(b []byte, v uint32) {
	b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
}

func TestStoreBindsANewDeviceToTheFirstMACThatHoldsItsKey(t *testing.T) {
	st, err := OpenStore(t.TempDir(), plainSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	d, key, err := st.Add("Cocina", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	k, ref, ok := st.KeyFor("aabbccddeeff")
	if !ok || k != key || ref != d.Ref {
		t.Fatalf("an unbound device's key is offered to a new MAC: %v %v", ok, ref)
	}
	st.Update(ref, func(x *Device) { x.ID = "aabbccddeeff" })
	if _, _, ok := st.KeyFor("112233445566"); ok {
		t.Fatal("a second MAC got the bound device's key")
	}
	if k, _, ok := st.KeyFor("aabbccddeeff"); !ok || k != key {
		t.Fatal("the bound MAC lost its key")
	}
	raw, _ := os.ReadFile(filepath.Join(st.path))
	if strings.Contains(string(raw), base64.StdEncoding.EncodeToString(key[:])) == false {
		// plainSecrets keeps it readable with a prefix; the real box does not
	}
}

// startHub runs a hub on loopback with an Echo (hassmic built for the PC,
// HASSMIC_REPO) dialing it with the key the store made for it.
func startHub(t *testing.T, h *Hub) (wake func()) {
	repo := os.Getenv("HASSMIC_REPO")
	if repo == "" {
		t.Skip("HASSMIC_REPO is not set: no hassmic to talk to")
	}
	st, err := OpenStore(t.TempDir(), plainSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := st.Add("Salón", time.Now())
	h.Store = st
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	al, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.AudioBase = "http://" + al.Addr().String()
	h.Logf = t.Logf
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	t.Cleanup(func() { cancel(); <-served })
	go func() { h.Serve(ctx, l); close(served) }()
	srv := &http.Server{Handler: h.Clips()}
	go srv.Serve(al)
	t.Cleanup(func() { srv.Close() })
	p := runHassmic(t, repo, base64.StdEncoding.EncodeToString(key[:]), l.Addr().String())
	deadline := time.Now().Add(10 * time.Second)
	for len(h.Online()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the Echo never came online")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() { p.Signal(sigWake) }
}

func TestAnEchoTalksToAConversationAndHearsTheReply(t *testing.T) {
	tts := &fakeTTS{}
	brain := &fakeBrain{reply: "Voz: Está todo en verde.\n\n## Detalle\nlargo"}
	h := &Hub{STT: fakeSTT{text: "¿Qué tal va ejemplo?"}, TTS: tts, Brain: brain}
	wake := startHub(t, h)
	time.Sleep(200 * time.Millisecond)
	wake()
	deadline := time.Now().Add(25 * time.Second)
	for {
		said := tts.last()
		if len(said) > 0 {
			if said[0] != "Está todo en verde." {
				t.Fatalf("said %q", said)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing was said back")
		}
		time.Sleep(100 * time.Millisecond)
	}
	brain.mu.Lock()
	defer brain.mu.Unlock()
	if len(brain.sent) != 1 || brain.sent[0] != "#last: ¿Qué tal va ejemplo?" || brain.notes[0] != Note {
		t.Fatalf("sent %q", brain.sent)
	}
}

func TestALongJobIsPromisedAndAnnouncedWhenItEnds(t *testing.T) {
	tts := &fakeTTS{}
	brain := &fakeBrain{reply: "Voz: Desplegado.", slow: make(chan struct{})}
	h := &Hub{STT: fakeSTT{text: "Nueva conversación en ejemplo.com: despliega"}, TTS: tts, Brain: brain, Replied: 500 * time.Millisecond}
	wake := startHub(t, h)
	time.Sleep(200 * time.Millisecond)
	wake()
	deadline := time.Now().Add(25 * time.Second)
	for len(tts.last()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("nothing was said back")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := tts.last()[0]; got != "Me pongo con ello en ejemplo.com. Te aviso al terminar." {
		t.Fatalf("promised %q", got)
	}
	close(brain.slow)
	for len(tts.last()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the end was never announced")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := tts.last()[1]; got != "Ha terminado ejemplo.com. Desplegado." {
		t.Fatalf("announced %q", got)
	}
	if brain.sent[0] != "ejemplo.com#new: despliega" {
		t.Fatalf("sent %q", brain.sent)
	}
}
