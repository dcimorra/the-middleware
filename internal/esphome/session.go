package esphome

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Session is a device adopted over a Conn: hello, its description and
// entities, states and the voice assistant subscribed. Run then reads until
// the link ends, answering what the device asks (pings, the time) and
// handing the rest to the callbacks, which run on the reading goroutine and
// must not block it.
type Session struct {
	c        *Conn
	Info     DeviceInfo
	Entities []Entity

	// Callbacks; any may be nil.
	OnVoiceRequest     func(VARequest)
	OnVoiceAudio       func(pcm []byte, end bool)
	OnLight            func(LightState)
	OnEvent            func(key uint32, eventType string)
	OnAnnounceFinished func(ok bool)
	// OnState is every other state message, raw, by type and key.
	OnState func(typ int, key uint32, msg []byte)

	mu     sync.Mutex
	lights map[uint32]LightState
	now    func() time.Time
}

// ClientInfo is what the house calls itself in its hello.
const ClientInfo = "middleware"

// Open adopts a device over c: it returns once the device has described
// itself and its entities, with states and voice subscribed.
func Open(ctx context.Context, c *Conn) (*Session, error) {
	s := &Session{c: c, lights: map[uint32]LightState{}, now: time.Now}
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
		defer c.SetDeadline(time.Time{})
	}
	var hello pbuf
	hello.str(1, ClientInfo)
	hello.uint(2, 1)
	hello.uint(3, 10)
	hello.bool(4, true) // outgoing_connection_target: the house takes a device's call
	if err := c.Write(msgHelloReq, hello); err != nil {
		return nil, err
	}
	if _, err := s.await(msgHelloResp); err != nil {
		return nil, err
	}
	if err := c.Write(msgConnectReq, nil); err != nil {
		return nil, err
	}
	if _, err := s.await(msgConnectResp); err != nil {
		return nil, err
	}
	if err := c.Write(msgDeviceInfoReq, nil); err != nil {
		return nil, err
	}
	msg, err := s.await(msgDeviceInfoResp)
	if err != nil {
		return nil, err
	}
	if s.Info, err = parseDeviceInfo(msg); err != nil {
		return nil, err
	}
	if err := c.Write(msgListEntitiesReq, nil); err != nil {
		return nil, err
	}
	for {
		typ, msg, err := s.next()
		if err != nil {
			return nil, err
		}
		if typ == msgListEntitiesDone {
			break
		}
		if typ == msgListService {
			e, err := parseService(msg)
			if err == nil {
				s.Entities = append(s.Entities, e)
			}
			continue
		}
		if kind, ok := listKinds[typ]; ok {
			if e, err := parseEntity(kind, msg); err == nil {
				s.Entities = append(s.Entities, e)
			}
		}
	}
	if err := c.Write(msgSubscribeStates, nil); err != nil {
		return nil, err
	}
	var va pbuf
	va.bool(1, true)
	va.uint(2, vaSubscribeAPIAudio)
	if err := c.Write(msgSubscribeVA, va); err != nil {
		return nil, err
	}
	return s, nil
}

// next reads one message, answering on the way what any client must answer
// whenever it comes (pings, the time, a disconnect).
func (s *Session) next() (int, []byte, error) {
	for {
		typ, msg, err := s.c.Read()
		if err != nil {
			return 0, nil, err
		}
		switch typ {
		case msgPingReq:
			if err := s.c.Write(msgPingResp, nil); err != nil {
				return 0, nil, err
			}
		case msgGetTimeReq:
			if err := s.c.Write(msgGetTimeResp, encodeTime(s.now())); err != nil {
				return 0, nil, err
			}
		case msgDisconnectReq:
			s.c.Write(msgDisconnectResp, nil)
			return 0, nil, errors.New("esphome: the device said goodbye")
		default:
			return typ, msg, nil
		}
	}
}

func (s *Session) await(want int) ([]byte, error) {
	for {
		typ, msg, err := s.next()
		if err != nil {
			return nil, err
		}
		if typ == want {
			return msg, nil
		}
		// states and the like before the answer: handled as in Run
		s.dispatch(typ, msg)
	}
}

// Run reads until the link ends or ctx is done.
func (s *Session) Run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { s.c.Close() })
	defer stop()
	go s.keepalive(ctx)
	for {
		typ, msg, err := s.next()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		s.dispatch(typ, msg)
	}
}

// keepalive pings: a link through NAT that carries nothing for minutes is
// forgotten by the router in between, and neither side would notice until
// it tried to speak. A ping unanswered ends the link through its deadline.
func (s *Session) keepalive(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.c.Write(msgPingReq, nil) != nil {
				return
			}
		}
	}
}

func (s *Session) dispatch(typ int, msg []byte) {
	switch typ {
	case msgVARequest:
		if r, err := parseVARequest(msg); err == nil && s.OnVoiceRequest != nil {
			s.OnVoiceRequest(r)
		}
	case msgVAAudio:
		fs, err := fields(msg)
		if err != nil || s.OnVoiceAudio == nil {
			return
		}
		var data []byte
		end := false
		for _, f := range fs {
			if f.num == 1 {
				data = f.data
			} else if f.num == 2 {
				end = f.boolean()
			}
		}
		s.OnVoiceAudio(data, end)
	case msgLightState:
		ls, err := parseLightState(msg)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.lights[ls.Key] = ls
		s.mu.Unlock()
		if s.OnLight != nil {
			s.OnLight(ls)
		}
	case msgEvent:
		fs, err := fields(msg)
		if err != nil || s.OnEvent == nil {
			return
		}
		var key uint32
		var t string
		for _, f := range fs {
			if f.num == 1 {
				key = f.u32()
			} else if f.num == 2 {
				t = f.str()
			}
		}
		s.OnEvent(key, t)
	case msgVAAnnounceFinished:
		if s.OnAnnounceFinished != nil {
			fs, _ := fields(msg)
			ok := false
			for _, f := range fs {
				if f.num == 1 {
					ok = f.boolean()
				}
			}
			s.OnAnnounceFinished(ok)
		}
	default:
		if s.OnState != nil {
			fs, _ := fields(msg)
			var key uint32
			for _, f := range fs {
				if f.num == 1 && f.wire == wireFixed32 {
					key = f.u32()
					break
				}
			}
			s.OnState(typ, key, msg)
		}
	}
}

// Entity finds an entity by kind and object id or name.
func (s *Session) Entity(kind, id string) (Entity, bool) {
	for _, e := range s.Entities {
		if e.Kind == kind && (e.ObjectID == id || e.Name == id) {
			return e, true
		}
	}
	return Entity{}, false
}

// Light returns the last state the device reported for a light.
func (s *Session) Light(key uint32) (LightState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ls, ok := s.lights[key]
	return ls, ok
}

// SetLight sends a light command.
func (s *Session) SetLight(key uint32, cmd LightCommand) error {
	return s.c.Write(msgLightCommand, cmd.encode(key))
}

// Press presses a button entity.
func (s *Session) Press(key uint32) error {
	var b pbuf
	b.fixed32(1, key)
	return s.c.Write(msgButtonCommand, b)
}

// Execute runs one of the device's actions with its arguments, by the
// types the device listed: a string, an int, a float, a bool, or a
// []string.
func (s *Session) Execute(e Entity, args map[string]any) error {
	var b pbuf
	b.fixed32(1, e.Key)
	for _, a := range e.Args {
		var v pbuf
		switch x := args[a.Name].(type) {
		case nil:
		case bool:
			v.bool(1, x)
		case int:
			v.uint(2, uint64(int64(x))) // legacy int32
			v.sint(5, int64(x))         // sint32, what newer devices read
		case float64:
			v.float(3, float32(x))
		case string:
			v.str(4, x)
		case []string:
			for _, item := range x {
				v.tag(9, wireBytes)
				v = append(appendUvarintLen(v, len(item)), item...)
			}
		default:
			return fmt.Errorf("esphome: argument %s of type %T", a.Name, x)
		}
		b.tag(2, wireBytes)
		b = append(appendUvarintLen(b, len(v)), v...)
	}
	return s.c.Write(msgExecuteService, b)
}

func appendUvarintLen(b pbuf, n int) pbuf {
	for n >= 0x80 {
		b = append(b, byte(n)|0x80)
		n >>= 7
	}
	return append(b, byte(n))
}

// Announce has the device play media (an http or https URL it fetches),
// with an optional sound before it; startConversation listens afterwards
// as a voice request would.
func (s *Session) Announce(mediaURL, text, preannounceURL string, startConversation bool) error {
	var b pbuf
	b.str(1, mediaURL)
	b.str(2, text)
	b.str(3, preannounceURL)
	b.bool(4, startConversation)
	return s.c.Write(msgVAAnnounce, b)
}

// VoiceResponse answers a run's start: audio comes over this link (port 0)
// or the run is refused.
func (s *Session) VoiceResponse(refuse bool) error {
	var b pbuf
	b.bool(2, refuse)
	return s.c.Write(msgVAResponse, b)
}

// VoiceEvent reports a step of the run.
func (s *Session) VoiceEvent(ev VAEvent, data map[string]string) error {
	return s.c.Write(msgVAEvent, encodeVAEvent(ev, data))
}

// SetKey gives the device a new Noise key, or clears it with nil. The key
// travels as its base64 text, the form an ESPHome YAML holds it in and the
// one devices decode. A device without a key takes it only over a zero-key
// Noise link, so it never crosses the network readable.
func (s *Session) SetKey(key *[32]byte) error {
	var b pbuf
	if key != nil {
		b.str(1, base64.StdEncoding.EncodeToString(key[:]))
	}
	return s.c.Write(msgSetKeyReq, b)
}

// Close says goodbye and closes the link.
func (s *Session) Close() error {
	s.c.Write(msgDisconnectReq, nil)
	return s.c.Close()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
