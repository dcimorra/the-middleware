package esphome

import (
	"time"
)

// Message numbers, from ESPHome's api.proto.
const (
	msgHelloReq           = 1
	msgHelloResp          = 2
	msgConnectReq         = 3
	msgConnectResp        = 4
	msgDisconnectReq      = 5
	msgDisconnectResp     = 6
	msgPingReq            = 7
	msgPingResp           = 8
	msgDeviceInfoReq      = 9
	msgDeviceInfoResp     = 10
	msgListEntitiesReq    = 11
	msgListBinarySensor   = 12
	msgListLight          = 15
	msgListSensor         = 16
	msgListSwitch         = 17
	msgListTextSensor     = 18
	msgListEntitiesDone   = 19
	msgSubscribeStates    = 20
	msgBinarySensorState  = 21
	msgLightState         = 24
	msgSensorState        = 25
	msgSwitchState        = 26
	msgTextSensorState    = 27
	msgLightCommand       = 32
	msgSwitchCommand      = 33
	msgGetTimeReq         = 36
	msgGetTimeResp        = 37
	msgListService        = 41
	msgExecuteService     = 42
	msgListButton         = 61
	msgButtonCommand      = 62
	msgListMediaPlayer    = 63
	msgMediaPlayerState   = 64
	msgMediaPlayerCommand = 65
	msgSubscribeVA        = 89
	msgVARequest          = 90
	msgVAResponse         = 91
	msgVAEvent            = 92
	msgVAAudio            = 106
	msgListEvent          = 107
	msgEvent              = 108
	msgVATimerEvent       = 115
	msgVAAnnounce         = 119
	msgVAAnnounceFinished = 120
	msgSetKeyReq          = 124
	msgSetKeyResp         = 125
)

// VAEvent is a voice assistant pipeline event (VoiceAssistantEvent).
type VAEvent int

// The events a run reports to the device, in the order a run sends them.
const (
	VAError       VAEvent = 0
	VARunStart    VAEvent = 1
	VARunEnd      VAEvent = 2
	VASTTStart    VAEvent = 3
	VASTTEnd      VAEvent = 4
	VAIntentStart VAEvent = 5
	VAIntentEnd   VAEvent = 6
	VATTSStart    VAEvent = 7
	VATTSEnd      VAEvent = 8
	VAVADStart    VAEvent = 11
	VAVADEnd      VAEvent = 12
)

// Subscription flag for the microphone's audio over the API link. hassmic
// reads aioesphomeapi's value, 1 << 2 (api.proto's own enum says 1); both
// are sent so either reading finds it.
const vaSubscribeAPIAudio = 1 | 4

// Entity is one entity a device listed.
type Entity struct {
	Kind     string   `json:"kind"` // light, switch, sensor, text_sensor, binary_sensor, button, event, media_player, service
	Key      uint32   `json:"key"`
	ObjectID string   `json:"object_id"`
	Name     string   `json:"name"`
	Effects  []string `json:"effects,omitempty"`
	Types    []string `json:"event_types,omitempty"`
	// Args are a service's arguments, by name, with their type number.
	Args []ServiceArg `json:"args,omitempty"`
}

// ServiceArg is one argument of a device's action (a user-defined service).
type ServiceArg struct {
	Name string `json:"name"`
	Type int    `json:"type"` // api.proto ServiceArgType: 0 bool, 1 int, 2 float, 3 string, 4-7 arrays
}

// DeviceInfo is what a device says of itself.
type DeviceInfo struct {
	Name           string `json:"name"`
	FriendlyName   string `json:"friendly_name"`
	MAC            string `json:"mac"`
	Model          string `json:"model"`
	Manufacturer   string `json:"manufacturer"`
	ESPHomeVersion string `json:"esphome_version"`
	ProjectName    string `json:"project_name"`
	ProjectVersion string `json:"project_version"`
	VAFeatures     uint32 `json:"voice_assistant_features"`
}

func parseDeviceInfo(msg []byte) (DeviceInfo, error) {
	fs, err := fields(msg)
	var d DeviceInfo
	for _, f := range fs {
		switch f.num {
		case 2:
			d.Name = f.str()
		case 3:
			d.MAC = f.str()
		case 4:
			d.ESPHomeVersion = f.str()
		case 6:
			d.Model = f.str()
		case 8:
			d.ProjectName = f.str()
		case 9:
			d.ProjectVersion = f.str()
		case 12:
			d.Manufacturer = f.str()
		case 13:
			d.FriendlyName = f.str()
		case 17:
			d.VAFeatures = f.u32()
		}
	}
	return d, err
}

var listKinds = map[int]string{
	msgListBinarySensor: "binary_sensor",
	msgListLight:        "light",
	msgListSensor:       "sensor",
	msgListSwitch:       "switch",
	msgListTextSensor:   "text_sensor",
	msgListButton:       "button",
	msgListMediaPlayer:  "media_player",
	msgListEvent:        "event",
	49:                  "number",
	52:                  "select",
	116:                 "update",
}

// parseEntity reads a ListEntities*Response: object_id 1, key 2, name 3 in
// every one of them; a light's effects are 11, an event's types 9.
func parseEntity(kind string, msg []byte) (Entity, error) {
	fs, err := fields(msg)
	e := Entity{Kind: kind}
	for _, f := range fs {
		switch {
		case f.num == 1 && f.isBytes():
			e.ObjectID = f.str()
		case f.num == 2 && f.isScalar():
			e.Key = f.u32()
		case f.num == 3 && f.isBytes():
			e.Name = f.str()
		case kind == "light" && f.num == 11 && f.isBytes():
			e.Effects = append(e.Effects, f.str())
		case kind == "event" && f.num == 9 && f.isBytes():
			e.Types = append(e.Types, f.str())
		}
	}
	return e, err
}

// parseService reads ListEntitiesServicesResponse: name 1, key 2, args 3
// (each: name 1, type 2).
func parseService(msg []byte) (Entity, error) {
	fs, err := fields(msg)
	e := Entity{Kind: "service"}
	for _, f := range fs {
		switch f.num {
		case 1:
			e.Name, e.ObjectID = f.str(), f.str()
		case 2:
			e.Key = f.u32()
		case 3:
			af, _ := fields(f.data)
			var a ServiceArg
			for _, g := range af {
				if g.num == 1 {
					a.Name = g.str()
				} else if g.num == 2 {
					a.Type = int(g.v)
				}
			}
			e.Args = append(e.Args, a)
		}
	}
	return e, err
}

// LightState is a light's state as the device reports it.
type LightState struct {
	Key        uint32  `json:"key"`
	On         bool    `json:"on"`
	Brightness float32 `json:"brightness"`
	Red        float32 `json:"red"`
	Green      float32 `json:"green"`
	Blue       float32 `json:"blue"`
	Effect     string  `json:"effect,omitempty"`
}

func parseLightState(msg []byte) (LightState, error) {
	fs, err := fields(msg)
	var s LightState
	for _, f := range fs {
		switch f.num {
		case 1:
			s.Key = f.u32()
		case 2:
			s.On = f.boolean()
		case 3:
			s.Brightness = f.f32()
		case 4:
			s.Red = f.f32()
		case 5:
			s.Green = f.f32()
		case 6:
			s.Blue = f.f32()
		case 9:
			s.Effect = f.str()
		}
	}
	return s, err
}

// LightCommand changes a light; nil fields are left as they are.
type LightCommand struct {
	On         *bool    `json:"on,omitempty"`
	Brightness *float32 `json:"brightness,omitempty"`
	// RGB are 0..1 each.
	RGB        *[3]float32 `json:"rgb,omitempty"`
	Effect     *string     `json:"effect,omitempty"`
	Transition *uint32     `json:"transition_ms,omitempty"`
	Flash      *uint32     `json:"flash_ms,omitempty"`
}

func (c LightCommand) encode(key uint32) []byte {
	var b pbuf
	b.fixed32(1, key)
	if c.On != nil {
		b.bool(2, true)
		b.bool(3, *c.On)
	}
	if c.Brightness != nil {
		b.bool(4, true)
		b.float(5, *c.Brightness)
	}
	if c.RGB != nil {
		b.bool(6, true)
		b.float(7, c.RGB[0])
		b.float(8, c.RGB[1])
		b.float(9, c.RGB[2])
	}
	if c.Transition != nil {
		b.bool(14, true)
		b.uint(15, uint64(*c.Transition))
	}
	if c.Flash != nil {
		b.bool(16, true)
		b.uint(17, uint64(*c.Flash))
	}
	if c.Effect != nil {
		b.bool(18, true)
		b.str(19, *c.Effect)
	}
	return b
}

// VARequest is the device asking for a run (start) or ending one.
type VARequest struct {
	Start          bool
	ConversationID string
	Flags          uint32
	WakeWord       string
}

func parseVARequest(msg []byte) (VARequest, error) {
	fs, err := fields(msg)
	var r VARequest
	for _, f := range fs {
		switch f.num {
		case 1:
			r.Start = f.boolean()
		case 2:
			r.ConversationID = f.str()
		case 3:
			r.Flags = f.u32()
		case 5:
			r.WakeWord = f.str()
		}
	}
	return r, err
}

func encodeVAEvent(ev VAEvent, data map[string]string) []byte {
	var b pbuf
	b.uint(1, uint64(ev))
	// the order of the pairs is fixed so a test can compare bytes
	for _, k := range sortedKeys(data) {
		var d pbuf
		d.str(1, k)
		d.str(2, data[k])
		b.bytes(2, d)
	}
	return b
}

func encodeTime(now time.Time) []byte {
	var b pbuf
	b.fixed32(1, uint32(now.Unix()))
	if name := posixZone(now); name != "" {
		b.str(2, name)
	}
	return b
}

// posixZone writes the zone as a POSIX rule from the offsets the zone has
// now and in half a year: enough for a clock that is shown and for
// timestamps in a log, and what the device takes in field 2.
func posixZone(now time.Time) string {
	_, off := now.Zone()
	if off == 0 {
		return "UTC0"
	}
	h := -off / 3600
	m := (-off % 3600) / 60
	if m < 0 {
		m = -m
	}
	if m != 0 {
		return "STD" + itoa(h) + ":" + pad2(m)
	}
	return "STD" + itoa(h)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	if neg {
		return "-" + string(d)
	}
	return string(d)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + itoa(n)
	}
	return itoa(n)
}
