// Package esphometest is a fake ESPHome voice device for tests: it dials
// a server as an Echo with the outgoing link does, describes itself with a
// light ring, a button and an action, and runs voice requests on demand,
// sending audio and fetching the reply's URL as hassmic does. It answers
// what the house's side sends and records it, so tests of the speakers'
// code run on every CI run, where no Echo daemon is built.
package esphometest

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/esphome"
)

// Device is the fake.
type Device struct {
	Name, MAC string
	Key       [32]byte

	mu    sync.Mutex
	c     *esphome.Conn
	rec   Record
	ready chan struct{}
	err   error
}

// Record is what the device was sent.
type Record struct {
	Lights   []LightCmd
	Pressed  []uint32
	Actions  []uint32
	Announce []string // media URLs it was asked to play
	Fetched  []int    // sizes of what it fetched
	Events   []int    // voice events, in order
	Texts    []string // their "text" data
}

// LightCmd is a light command as the device read it.
type LightCmd struct {
	Key     uint32
	On      *bool
	RGB     *[3]float32
	Effect  string
	HasRGB  bool
	HasOn   bool
	HasEff  bool
	Bright  float32
	HasBrig bool
}

// Keys of its entities.
const (
	KeyRing   = 101
	KeyButton = 102
	KeyAction = 103
)

// Dial connects to addr and serves until the link ends; Ready is closed
// once the server has subscribed to voice.
func (d *Device) Dial(addr string) error {
	d.mu.Lock()
	if d.ready == nil {
		d.ready = make(chan struct{})
	}
	d.mu.Unlock()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	c, err := esphome.DeviceDial(nc, d.Key, d.Name, d.MAC)
	if err != nil {
		nc.Close()
		return err
	}
	d.mu.Lock()
	d.c = c
	d.mu.Unlock()
	go d.serve()
	return nil
}

// Ready is closed once the server subscribed to the voice assistant.
func (d *Device) Ready() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready == nil {
		d.ready = make(chan struct{})
	}
	return d.ready
}

// Close ends the link.
func (d *Device) Close() {
	d.mu.Lock()
	c := d.c
	d.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

type pb []byte

func (b *pb) tag(f, w int)      { *b = binary.AppendUvarint(*b, uint64(f)<<3|uint64(w)) }
func (b *pb) u(f int, v uint64) { b.tag(f, 0); *b = binary.AppendUvarint(*b, v) }
func (b *pb) s(f int, v string) {
	b.tag(f, 2)
	*b = binary.AppendUvarint(*b, uint64(len(v)))
	*b = append(*b, v...)
}
func (b *pb) by(f int, v []byte) {
	b.tag(f, 2)
	*b = binary.AppendUvarint(*b, uint64(len(v)))
	*b = append(*b, v...)
}
func (b *pb) f32(f int, v uint32) { b.tag(f, 5); *b = binary.LittleEndian.AppendUint32(*b, v) }
func (b *pb) fl(f int, v float32) { b.f32(f, math.Float32bits(v)) }
func (b *pb) msg(f int, m pb)     { b.by(f, m) }
func (b *pb) boolean(f int, v bool) {
	if v {
		b.u(f, 1)
	}
}

type fld struct {
	n, w int
	v    uint64
	d    []byte
}

func parse(m []byte) []fld {
	var out []fld
	for len(m) > 0 {
		k, n := binary.Uvarint(m)
		if n <= 0 {
			return out
		}
		m = m[n:]
		f := fld{n: int(k >> 3), w: int(k & 7)}
		switch f.w {
		case 0:
			f.v, n = binary.Uvarint(m)
			m = m[n:]
		case 5:
			f.v, m = uint64(binary.LittleEndian.Uint32(m)), m[4:]
		case 2:
			l, n := binary.Uvarint(m)
			f.d, m = m[n:n+int(l)], m[n+int(l):]
		default:
			return out
		}
		out = append(out, f)
	}
	return out
}

func (d *Device) write(t int, m pb) {
	d.mu.Lock()
	c := d.c
	d.mu.Unlock()
	c.Write(t, m)
}

func (d *Device) serve() {
	for {
		t, msg, err := d.c.Read()
		if err != nil {
			d.mu.Lock()
			d.err = err
			d.mu.Unlock()
			return
		}
		switch t {
		case 1: // hello
			var b pb
			b.u(1, 1)
			b.u(2, 10)
			b.s(3, "fake")
			b.s(4, d.Name)
			d.write(2, b)
		case 3:
			d.write(4, nil)
		case 7:
			d.write(8, nil)
		case 9:
			var b pb
			b.s(2, d.Name)
			b.s(3, d.MAC)
			b.s(6, "Fake Echo")
			b.u(17, 1)
			d.write(10, b)
		case 11:
			var l pb
			l.s(1, "light_ring")
			l.f32(2, KeyRing)
			l.s(3, "Light ring")
			l.s(11, "Spin")
			l.s(11, "Pulse")
			d.write(15, l)
			var bt pb
			bt.s(1, "identify")
			bt.f32(2, KeyButton)
			bt.s(3, "Identify")
			d.write(61, bt)
			var sv pb
			sv.s(1, "light_ring_live_frame")
			sv.f32(2, KeyAction)
			var a1, a2 pb
			a1.s(1, "colors")
			a1.u(2, 7) // string array
			a2.s(1, "brightness")
			a2.u(2, 1)
			sv.msg(3, a1)
			sv.msg(3, a2)
			d.write(41, sv)
			d.write(19, nil)
		case 20:
			var st pb
			st.f32(1, KeyRing)
			st.boolean(2, true)
			st.fl(3, 0.5)
			d.write(24, st)
		case 89:
			d.mu.Lock()
			select {
			case <-d.ready:
			default:
				close(d.ready)
			}
			d.mu.Unlock()
		case 32:
			var lc LightCmd
			var r [3]float32
			for _, f := range parse(msg) {
				switch f.n {
				case 1:
					lc.Key = uint32(f.v)
				case 2:
					lc.HasOn = f.v != 0
				case 3:
					on := f.v != 0
					lc.On = &on
				case 4:
					lc.HasBrig = f.v != 0
				case 5:
					lc.Bright = math.Float32frombits(uint32(f.v))
				case 6:
					lc.HasRGB = f.v != 0
				case 7, 8, 9:
					r[f.n-7] = math.Float32frombits(uint32(f.v))
				case 18:
					lc.HasEff = f.v != 0
				case 19:
					lc.Effect = string(f.d)
				}
			}
			if lc.HasRGB {
				lc.RGB = &r
			}
			if lc.HasOn && lc.On == nil {
				off := false
				lc.On = &off
			}
			d.mu.Lock()
			d.rec.Lights = append(d.rec.Lights, lc)
			d.mu.Unlock()
		case 62:
			for _, f := range parse(msg) {
				if f.n == 1 {
					d.mu.Lock()
					d.rec.Pressed = append(d.rec.Pressed, uint32(f.v))
					d.mu.Unlock()
				}
			}
		case 42:
			for _, f := range parse(msg) {
				if f.n == 1 {
					d.mu.Lock()
					d.rec.Actions = append(d.rec.Actions, uint32(f.v))
					d.mu.Unlock()
				}
			}
		case 119:
			for _, f := range parse(msg) {
				if f.n == 1 {
					url := string(f.d)
					d.mu.Lock()
					d.rec.Announce = append(d.rec.Announce, url)
					d.mu.Unlock()
					go d.fetch(url)
				}
			}
		case 92:
			ev, text, url := 0, "", ""
			for _, f := range parse(msg) {
				if f.n == 1 {
					ev = int(f.v)
				}
				if f.n == 2 {
					var k, v string
					for _, g := range parse(f.d) {
						if g.n == 1 {
							k = string(g.d)
						} else if g.n == 2 {
							v = string(g.d)
						}
					}
					if k == "text" {
						text = v
					}
					if k == "url" {
						url = v
					}
				}
			}
			d.mu.Lock()
			d.rec.Events = append(d.rec.Events, ev)
			if text != "" {
				d.rec.Texts = append(d.rec.Texts, text)
			}
			d.mu.Unlock()
			if ev == 8 && url != "" {
				go d.fetch(url)
			}
		}
	}
}

func (d *Device) fetch(url string) {
	resp, err := http.Get(url)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		d.mu.Lock()
		d.rec.Fetched = append(d.rec.Fetched, len(b))
		d.mu.Unlock()
	}
}

// Speak runs a voice request: the wake word, then speech (a tone) for
// speechMs and silence after it, sent in 30 ms chunks as the microphone
// would, at real time divided by speed.
func (d *Device) Speak(speechMs, silenceMs, speed int) {
	var b pb
	b.boolean(1, true)
	b.u(3, 1)
	d.write(90, b)
	frame := func(loud bool) []byte {
		pcm := make([]byte, 960)
		for i := 0; i < 480; i++ {
			v := int16(0)
			if loud {
				v = int16(8000 * math.Sin(float64(i)*2*math.Pi/32))
			}
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
		}
		return pcm
	}
	send := func(ms int, loud bool) {
		for t := 0; t < ms; t += 30 {
			var a pb
			a.by(1, frame(loud))
			d.write(106, a)
			time.Sleep(30 * time.Millisecond / time.Duration(speed))
		}
	}
	send(300, false)
	send(speechMs, true)
	send(silenceMs, false)
}

// Snapshot copies what the device recorded.
func (d *Device) Snapshot() Record {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.rec
	return Record{Lights: append([]LightCmd(nil), r.Lights...), Pressed: append([]uint32(nil), r.Pressed...),
		Actions: append([]uint32(nil), r.Actions...), Announce: append([]string(nil), r.Announce...),
		Fetched: append([]int(nil), r.Fetched...), Events: append([]int(nil), r.Events...), Texts: append([]string(nil), r.Texts...)}
}

// Err is why the link ended, nil while it is up.
func (d *Device) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		return nil
	}
	return errors.New(d.err.Error())
}
