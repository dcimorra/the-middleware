package voice

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/esphome"
)

// Brain is what the hub needs of the house's conversations (internal/chat
// through the wiring; a fake in the tests).
type Brain interface {
	// Sites are the sites a conversation can be opened in.
	Sites() []string
	// Open starts a new conversation in domain ("" the house's).
	Open(domain string) (name string, err error)
	// Latest is the conversation of domain last talked in, or a new one.
	Latest(domain string) (name string, err error)
	// Send starts a turn with text and a note for the agent alone.
	Send(name, text, note string) error
	// Wait waits up to timeout for the turn under way and returns the
	// conversation's last reply; done is false while it still runs.
	Wait(ctx context.Context, name string, timeout time.Duration) (reply string, done bool)
	// Last is the last reply and whether a turn is running.
	Last(name string) (reply string, running bool, err error)
	Stop(name string) error
}

// Note is what an agent is told of a message that was spoken: what is read
// back is its first line, so it is asked for one that a speaker can say.
const Note = "Este mensaje se ha dictado por voz desde un altavoz (puede tener errores de transcripción). " +
	"Empieza tu respuesta con una línea «Voz: …» de una o dos frases, en castellano, que se pueda leer en voz alta: " +
	"sin markdown, sin rutas, sin código ni enlaces. Después sigue con la respuesta completa como siempre."

// Hub keeps the links of the devices that dialed in and runs what is said
// to them.
type Hub struct {
	Store *Store
	STT   STT
	TTS   TTS
	Brain Brain
	// AudioBase is how a device reaches this node's clips:
	// "http://<address>:<port>" with no trailing slash.
	AudioBase string
	// Replied is how long a reply is waited for before the device says it
	// will tell when it is done.
	Replied time.Duration
	Logf    func(string, ...any)
	Now     func() time.Time

	clips *clips
	links sync.WaitGroup
	mu    sync.Mutex
	live  map[string]*link // by device Ref
}

type link struct {
	s      *esphome.Session
	dev    Device
	mu     sync.Mutex
	run    *run
	cancel context.CancelFunc
}

type run struct {
	ep    *endpointer
	pcm   []byte
	ended bool
	ctx   context.Context
	stop  context.CancelFunc
}

func (h *Hub) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Hub) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
	}
}

func (h *Hub) init() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live == nil {
		h.live = map[string]*link{}
	}
	if h.clips == nil {
		h.clips = newClips(h.now)
	}
	if h.Replied == 0 {
		h.Replied = 20 * time.Second
	}
}

// Clips serves the replies the devices fetch, under /a/<name>.wav.
func (h *Hub) Clips() http.Handler {
	h.init()
	return h.clips
}

// Serve accepts devices on l until ctx is done, and returns once every
// link it took has ended: what they write to the store is written by then.
func (h *Hub) Serve(ctx context.Context, l net.Listener) error {
	h.init()
	err := esphome.Serve(ctx, l, func(name, mac string) ([32]byte, bool) {
		k, _, ok := h.Store.KeyFor(mac)
		return k, ok
	}, func(c *esphome.Conn) {
		h.links.Add(1)
		defer h.links.Done()
		h.adopt(ctx, c)
	}, h.logf)
	h.links.Wait()
	return err
}

func (h *Hub) adopt(ctx context.Context, c *esphome.Conn) {
	_, ref, ok := h.Store.KeyFor(c.MAC)
	if !ok {
		c.Close()
		return
	}
	octx, cancel := context.WithTimeout(ctx, 20*time.Second)
	s, err := esphome.Open(octx, c)
	cancel()
	if err != nil {
		h.logf("voice: %s: %v", c.MAC, err)
		c.Close()
		return
	}
	dev, err := h.Store.Update(ref, func(d *Device) {
		d.ID, d.LastSeen, d.Name, d.Model = c.MAC, h.now(), s.Info.Name, s.Info.Model
	})
	if err != nil {
		s.Close()
		return
	}
	lctx, lcancel := context.WithCancel(ctx)
	l := &link{s: s, dev: dev, cancel: lcancel}
	h.mu.Lock()
	if old := h.live[dev.Ref]; old != nil {
		old.cancel() // the device dialed again: the old link is dead
	}
	h.live[dev.Ref] = l
	h.mu.Unlock()
	h.logf("voice: %s (%s) connected", dev.Label, s.Info.Name)

	s.OnVoiceRequest = func(r esphome.VARequest) { h.request(l, r) }
	s.OnVoiceAudio = func(pcm []byte, end bool) { h.audio(l, pcm, end) }
	err = s.Run(lctx)
	lcancel()
	h.mu.Lock()
	if h.live[dev.Ref] == l {
		delete(h.live, dev.Ref)
	}
	h.mu.Unlock()
	h.Store.Update(dev.Ref, func(d *Device) { d.LastSeen = h.now() })
	h.logf("voice: %s disconnected: %v", dev.Label, err)
}

// Online says which devices have a link now, by Ref.
func (h *Hub) Online() map[string]esphome.DeviceInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]esphome.DeviceInfo{}
	for ref, l := range h.live {
		out[ref] = l.s.Info
	}
	return out
}

// ErrOffline says the device has no link now.
var ErrOffline = errors.New("the speaker is not connected")

func (h *Hub) link(ref string) (*link, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l := h.live[ref]; l != nil {
		return l, nil
	}
	for _, l := range h.live {
		if l.dev.ID == ref {
			return l, nil
		}
	}
	return nil, ErrOffline
}

// Session is a connected device's session, for the ring and its entities.
func (h *Hub) Session(ref string) (*esphome.Session, error) {
	l, err := h.link(ref)
	if err != nil {
		return nil, err
	}
	return l.s, nil
}

// Say has the device say text now, as an announcement.
func (h *Hub) Say(ctx context.Context, ref, text string) error {
	l, err := h.link(ref)
	if err != nil {
		return err
	}
	url, err := h.speak(ctx, text)
	if err != nil {
		return err
	}
	return l.s.Announce(url, text, "", false)
}

func (h *Hub) speak(ctx context.Context, text string) (string, error) {
	if h.TTS == nil {
		return "", errors.New("no text to speech engine")
	}
	wav, err := h.TTS.Speak(ctx, text)
	if err != nil {
		return "", err
	}
	return h.AudioBase + "/a/" + h.clips.put(wav) + ".wav", nil
}

// request is the device opening or closing a run (its wake word, its
// button, or the end of one it gave up on).
func (h *Hub) request(l *link, r esphome.VARequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !r.Start {
		if l.run != nil {
			l.run.stop()
			l.run = nil
		}
		return
	}
	if l.run != nil {
		l.run.stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	l.run = &run{ep: newEndpointer(15*time.Second, 6*time.Second), ctx: ctx, stop: cancel}
	l.s.VoiceResponse(false)
	l.s.VoiceEvent(esphome.VARunStart, nil)
	l.s.VoiceEvent(esphome.VASTTStart, nil)
}

func (h *Hub) audio(l *link, pcm []byte, end bool) {
	l.mu.Lock()
	r := l.run
	if r == nil || r.ended {
		l.mu.Unlock()
		return
	}
	r.pcm = append(r.pcm, pcm...)
	st := r.ep.feed(pcm)
	if end && st == listening {
		st = spoke
	}
	if st == listening {
		l.mu.Unlock()
		return
	}
	r.ended = true
	l.mu.Unlock()
	l.s.VoiceEvent(esphome.VAVADEnd, nil)
	if st == silent {
		h.fail(l, r, "stt-no-text-recognized", "No se ha oído nada")
		return
	}
	go h.answer(l, r)
}

func (h *Hub) fail(l *link, r *run, code, message string) {
	l.s.VoiceEvent(esphome.VAError, map[string]string{"code": code, "message": message})
	l.s.VoiceEvent(esphome.VARunEnd, nil)
	h.finish(l, r)
}

func (h *Hub) finish(l *link, r *run) {
	r.stop()
	l.mu.Lock()
	if l.run == r {
		l.run = nil
	}
	l.mu.Unlock()
}

func (h *Hub) answer(l *link, r *run) {
	if h.STT == nil {
		h.fail(l, r, "stt-provider-missing", "Sin reconocimiento de voz")
		return
	}
	text, err := h.STT.Transcribe(r.ctx, r.pcm)
	text = strings.TrimSpace(text)
	if err != nil || text == "" {
		if err != nil {
			h.logf("voice: speech to text: %v", err)
		}
		h.fail(l, r, "stt-no-text-recognized", "No se ha entendido")
		return
	}
	l.s.VoiceEvent(esphome.VASTTEnd, map[string]string{"text": text})
	l.s.VoiceEvent(esphome.VAIntentStart, nil)
	reply := h.act(r.ctx, l, text)
	l.s.VoiceEvent(esphome.VAIntentEnd, nil)
	l.s.VoiceEvent(esphome.VATTSStart, map[string]string{"text": reply})
	url, err := h.speak(r.ctx, reply)
	if err != nil {
		h.logf("voice: text to speech: %v", err)
		h.fail(l, r, "tts-failed", "No se ha podido hablar")
		return
	}
	l.s.VoiceEvent(esphome.VATTSEnd, map[string]string{"url": url})
	l.s.VoiceEvent(esphome.VARunEnd, nil)
	h.finish(l, r)
}

// act does what was asked and returns what is said back.
func (h *Hub) act(ctx context.Context, l *link, text string) string {
	if h.Brain == nil {
		return "No hay conversaciones a las que hablar."
	}
	it := parse(text, siteMatcher{domains: h.Brain.Sites()})
	dev, _ := h.Store.Get(l.dev.Ref)
	switch it.kind {
	case intentStop:
		if dev.Conversation == "" {
			return "No hay nada en marcha."
		}
		if err := h.Brain.Stop(dev.Conversation); err != nil {
			return "No he podido pararlo."
		}
		return "Parado."
	case intentStatus, intentRepeat:
		if dev.Conversation == "" {
			return "Todavía no hablamos de nada."
		}
		reply, running, err := h.Brain.Last(dev.Conversation)
		if err != nil {
			return "No encuentro la conversación."
		}
		if running && it.kind == intentStatus {
			return "Sigue trabajando en " + place(dev.Domain) + "."
		}
		if reply == "" {
			return "Aún no hay respuesta."
		}
		return spoken(reply)
	case intentWhere:
		if dev.Conversation == "" {
			return "En ninguna conversación todavía."
		}
		return "Hablas con " + place(dev.Domain) + "."
	case intentSwitch:
		name, err := h.Brain.Latest(it.domain)
		if err != nil {
			return "No puedo abrir la conversación de " + place(it.domain) + "."
		}
		h.Store.Update(l.dev.Ref, func(d *Device) { d.Domain, d.Conversation = it.domain, name })
		return "Hablas con " + place(it.domain) + "."
	case intentNew:
		name, err := h.Brain.Open(it.domain)
		if err != nil {
			return "No puedo abrir una conversación en " + place(it.domain) + "."
		}
		h.Store.Update(l.dev.Ref, func(d *Device) { d.Domain, d.Conversation = it.domain, name })
		dev.Domain, dev.Conversation = it.domain, name
		if it.text == "" {
			return "Conversación nueva en " + place(it.domain) + ". Te escucho."
		}
		return h.send(ctx, l, dev, it.text)
	}
	if dev.Conversation == "" {
		name, err := h.Brain.Latest(dev.Domain)
		if err != nil {
			return "No hay ninguna conversación abierta."
		}
		h.Store.Update(l.dev.Ref, func(d *Device) { d.Conversation = name })
		dev.Conversation = name
	}
	return h.send(ctx, l, dev, it.text)
}

// send starts the turn and waits a little for it: a short answer is said
// at once; a long job is promised, and announced when it ends.
func (h *Hub) send(ctx context.Context, l *link, dev Device, text string) string {
	if err := h.Brain.Send(dev.Conversation, text, Note); err != nil {
		h.logf("voice: send: %v", err)
		return "No he podido enviarlo: " + clean(err.Error(), 120)
	}
	reply, done := h.Brain.Wait(ctx, dev.Conversation, h.Replied)
	if done {
		return spoken(reply)
	}
	go h.follow(l.dev.Ref, dev)
	return "Me pongo con ello en " + place(dev.Domain) + ". Te aviso al terminar."
}

// follow waits for the turn to end, as long as it takes, and announces it
// on the device (on its link then, which may be a new one).
func (h *Hub) follow(ref string, dev Device) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	reply, done := h.Brain.Wait(ctx, dev.Conversation, 6*time.Hour)
	if !done {
		return
	}
	text := fmt.Sprintf("Ha terminado %s. %s", place(dev.Domain), spoken(reply))
	if err := h.Say(ctx, ref, text); err != nil {
		h.logf("voice: announce: %v", err)
	}
}

func place(domain string) string {
	if domain == "" {
		return "la casa"
	}
	return domain
}
