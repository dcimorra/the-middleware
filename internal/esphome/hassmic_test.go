package esphome

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests talk to the real thing: hassmic, the Echo's daemon, built for
// the PC (`make build/hassmic-host` in github.com/Gamer92000/echo-dot-assist
// or a fork of it), with file audio standing in for the microphones. Set
// HASSMIC_REPO to that checkout to run them; without it they are skipped,
// since CI has no NDK-free C build of it. The fake device in
// session_test.go covers the same paths on every run; these are what says
// that the fake and the Echo agree.

type hassmic struct {
	t    *testing.T
	cmd  *exec.Cmd
	port int
	log  string
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startHassmic(t *testing.T, extra ...string) *hassmic { return startHassmicKeyed(t, "", extra...) }

// startHassmicKeyed starts it with key (base64) already set, as OUTGOING_KEY
// in hassmic.conf leaves it.
func startHassmicKeyed(t *testing.T, key string, extra ...string) *hassmic {
	repo := os.Getenv("HASSMIC_REPO")
	if repo == "" {
		t.Skip("HASSMIC_REPO is not set: no hassmic to talk to")
	}
	bin := filepath.Join(repo, "build", "hassmic-host")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("no %s: %v", bin, err)
	}
	dir := t.TempDir()
	st := filepath.Join(dir, "st")
	os.MkdirAll(st, 0o755)
	os.WriteFile(filepath.Join(dir, "settings"), []byte("3 9 4.00 0 1 1 0 en\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "play.raw"), nil, 0o644)
	os.WriteFile(filepath.Join(st, "addrs"), []byte("127.0.0.1\n"), 0o644)
	if key != "" {
		os.WriteFile(filepath.Join(st, "api_key"), []byte(key+"\n"), 0o600)
	}
	h := &hassmic{t: t, port: freePort(t), log: filepath.Join(dir, "hassmic.log")}
	args := append([]string{"-P", "esphome", "-p", fmt.Sprint(h.port), "-n", "Echo Dot", "-L", "-W", fmt.Sprint(freePort(t))}, extra...)
	h.cmd = exec.Command(bin, args...)
	h.cmd.Env = append(os.Environ(),
		"HASSMIC_STATE="+st, "HASSMIC_SETTINGS="+filepath.Join(dir, "settings"),
		"HASSMIC_CAP="+filepath.Join(repo, "testdata", "alexa_espeak.raw"),
		"HASSMIC_PLAY="+filepath.Join(dir, "play.raw"), "HASSMIC_MDNS_FILE="+filepath.Join(st, "mdns"),
		"HASSMIC_ARB_ADDR=127.255.255.255", "HASSMIC_MODELS="+filepath.Join(st, "models"),
		"HASSMIC_ADB_OPEN="+filepath.Join(st, "adb"), "HASSMIC_LUX="+filepath.Join(st, "lux"),
		"HASSMIC_FAKE_ADDRS="+filepath.Join(st, "addrs"), "HASSMIC_FAKE_COUNTRY="+filepath.Join(st, "country"),
		"HASSMIC_FAKE_WIFI="+filepath.Join(st, "rx"), "HASSMIC_CLOCK_SYNCED=0")
	logf, err := os.Create(h.log)
	if err != nil {
		t.Fatal(err)
	}
	// a file, never a pipe: see AGENTS.md on io.Writer and exec.Cmd
	h.cmd.Stdout, h.cmd.Stderr = logf, logf
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.cmd.Process.Kill()
		h.cmd.Wait()
		logf.Close()
		if t.Failed() {
			b, _ := os.ReadFile(h.log)
			t.Logf("hassmic's log:\n%s", b)
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", h.port)); err == nil {
			c.Close()
			return h
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("hassmic did not open its port")
	return nil
}

func (h *hassmic) dial() net.Conn {
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", h.port))
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func ctx10(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// setKey adopts a fresh Echo the way Home Assistant 2026.8 does: a Noise
// link with the all-zero key, the new key over it, and from then on only
// that key gets in.
func setKey(t *testing.T, h *hassmic, key [32]byte) {
	c, err := Noise(h.dial(), [32]byte{})
	if err != nil {
		t.Fatalf("zero-key handshake: %v", err)
	}
	s, err := Open(ctx10(t), c)
	if err != nil {
		t.Fatalf("open over the zero key: %v", err)
	}
	if err := s.SetKey(&key); err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	for {
		typ, msg, err := c.Read()
		if err != nil {
			t.Fatalf("no answer to the key: %v", err)
		}
		if typ == msgSetKeyResp {
			fs, _ := fields(msg)
			if len(fs) == 0 || !fs[0].boolean() {
				t.Fatal("the Echo refused the key")
			}
			break
		}
	}
	s.Close()
}

func TestHassmicTakesAKeyAndThenOnlyThatKey(t *testing.T) {
	h := startHassmic(t)
	key := [32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
	setKey(t, h, key)

	c, err := Noise(h.dial(), key)
	if err != nil {
		t.Fatalf("handshake with the key: %v", err)
	}
	if c.MAC == "" || c.Name == "" {
		t.Errorf("server hello without name or MAC: %q %q", c.Name, c.MAC)
	}
	s, err := Open(ctx10(t), c)
	if err != nil {
		t.Fatal(err)
	}
	if s.Info.Name == "" || len(s.Entities) == 0 {
		t.Fatalf("an Echo that says nothing of itself: %+v, %d entities", s.Info, len(s.Entities))
	}
	t.Logf("%s (%s, ESPHome %s, project %s %s): %d entities", s.Info.Name, s.Info.Model, s.Info.ESPHomeVersion, s.Info.ProjectName, s.Info.ProjectVersion, len(s.Entities))
	s.Close()

	_, err = Noise(h.dial(), [32]byte{9, 9})
	if !errors.Is(err, ErrKey) {
		t.Fatalf("a wrong key: %v, want ErrKey", err)
	}
}

// A request from the wake word to the reply: the Echo asks for a run, sends
// the microphone's audio over the link, and fetches the reply from the URL
// the run's TTS_END names.
func TestHassmicRunsAVoiceRequestThroughTheHouse(t *testing.T) {
	var fetched atomic.Int32
	wav := wavSilence(16000, 300)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write(wav)
	}))
	defer srv.Close()

	h := startHassmic(t)
	c, err := Plain(h.dial()), error(nil)
	_ = err
	s, err := Open(ctx10(t), c)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan VARequest, 4)
	audio := make(chan int, 1024)
	s.OnVoiceRequest = func(r VARequest) { started <- r }
	s.OnVoiceAudio = func(pcm []byte, end bool) { audio <- len(pcm) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	time.Sleep(300 * time.Millisecond)
	h.cmd.Process.Signal(syscall.SIGUSR1) // the PC build's wake word
	var r VARequest
	select {
	case r = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the Echo asked for no run after its wake word")
	}
	if !r.Start {
		t.Fatalf("a run that does not start: %+v", r)
	}
	s.VoiceResponse(false)
	s.VoiceEvent(VARunStart, nil)
	s.VoiceEvent(VASTTStart, nil)
	bytes := 0
	deadline := time.After(5 * time.Second)
	for bytes < 16000 { // half a second of 16 kHz 16 bit mono
		select {
		case n := <-audio:
			bytes += n
		case <-deadline:
			t.Fatalf("only %d bytes of audio", bytes)
		}
	}
	s.VoiceEvent(VASTTEnd, map[string]string{"text": "qué tal va la web"})
	s.VoiceEvent(VAIntentStart, nil)
	s.VoiceEvent(VAIntentEnd, nil)
	s.VoiceEvent(VATTSStart, map[string]string{"text": "Va bien."})
	s.VoiceEvent(VATTSEnd, map[string]string{"url": srv.URL + "/reply.wav"})
	s.VoiceEvent(VARunEnd, nil)
	for i := 0; i < 100 && fetched.Load() == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if fetched.Load() == 0 {
		t.Fatal("the Echo never fetched the reply")
	}
}

// wavSilence is ms of 16 bit mono silence at rate, as a WAV file.
func wavSilence(rate, ms int) []byte {
	n := rate * ms / 1000 * 2
	b := make([]byte, 44+n)
	copy(b, "RIFF")
	le32(b[4:], uint32(36+n))
	copy(b[8:], "WAVEfmt ")
	le32(b[16:], 16)
	b[20], b[22] = 1, 1
	le32(b[24:], uint32(rate))
	le32(b[28:], uint32(rate*2))
	b[32], b[34] = 2, 16
	copy(b[36:], "data")
	le32(b[40:], uint32(n))
	return b
}

func le32(b []byte, v uint32) { b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24) }

// The Echo dials the house: what an Echo away from the house's network
// does (hassmic -O, OUTGOING in hassmic.conf). It says who it is first, the
// house answers with that Echo's key, and the link is the same as one the
// house opened. An Echo the house has no key for is never answered.
func TestHassmicDialsTheHouseWithItsKey(t *testing.T) {
	key := [32]byte{7, 7, 7}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	known := make(chan string, 4)
	links := make(chan *Conn, 4)
	go Serve(ctx, l, func(name, mac string) ([32]byte, bool) {
		known <- mac
		return key, true
	}, func(c *Conn) { links <- c }, t.Logf)

	startHassmicKeyed(t, base64.StdEncoding.EncodeToString(key[:]), "-O", l.Addr().String())
	var c *Conn
	select {
	case c = <-links:
	case <-time.After(10 * time.Second):
		t.Fatal("the Echo never dialed the house")
	}
	if mac := <-known; mac == "" || mac != c.MAC {
		t.Fatalf("the key was asked for %q, the link is %q", mac, c.MAC)
	}
	s, err := Open(ctx10(t), c)
	if err != nil {
		t.Fatalf("open over the Echo's own link: %v", err)
	}
	if s.Info.Name == "" || len(s.Entities) == 0 {
		t.Fatalf("an Echo that says nothing of itself: %+v", s.Info)
	}
	s.Close()
	// it dials again once the link ends
	select {
	case c = <-links:
		c.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("the Echo did not dial again after the link ended")
	}
}

// Without a key the Echo does not dial at all: whoever answered at the
// address would get the zero key's way in and could set its own.
func TestHassmicWithoutAKeyDoesNotDial(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			c.Close()
			got <- struct{}{}
		}
	}()
	startHassmic(t, "-O", l.Addr().String())
	select {
	case <-got:
		t.Fatal("an Echo without a key dialed")
	case <-time.After(3 * time.Second):
	}
}
