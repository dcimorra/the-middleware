package voice

import (
	"encoding/binary"
	"math"
	"time"
)

// endpointer tells when someone stopped talking, from the level of 16 kHz
// 16 bit mono audio alone. hassmic says it has no voice activity detection
// of its own (has_vad false) and streams until told to stop, so the house
// must decide; Home Assistant does the same with webrtcvad. A level gate
// is enough here: Amazon's front end has already taken out the room's echo
// and noise before the audio leaves the Echo. What it measures is the noise
// floor of the first 300 ms (the wake word's tail is in there, so the floor
// is taken low), speech as frames well above it, and the end as 800 ms of
// frames back near it after at least 300 ms of speech.
type endpointer struct {
	frames    int // 30 ms frames seen
	floor     float64
	speech    int // frames of speech
	quiet     int // frames of quiet since the last speech
	carry     []byte
	maxFrames int
	noSpeech  int
}

const (
	frameBytes   = 16000 * 2 * 30 / 1000 // 30 ms
	calibFrames  = 10                    // 300 ms
	minSpeech    = 10                    // 300 ms
	endQuiet     = 27                    // ~800 ms
	minThreshold = 300.0                 // RMS of a quiet room after the front end
)

func newEndpointer(max, noSpeech time.Duration) *endpointer {
	return &endpointer{maxFrames: int(max / (30 * time.Millisecond)), noSpeech: int(noSpeech / (30 * time.Millisecond)), floor: math.MaxFloat64}
}

// result of feeding audio
type endState int

const (
	listening endState = iota
	spoke              // someone spoke and stopped
	silent             // nobody said anything
	tooLong            // still talking at the limit: taken as it is
)

func rms(frame []byte) float64 {
	var sum float64
	n := len(frame) / 2
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(frame[2*i:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

func (e *endpointer) feed(pcm []byte) endState {
	e.carry = append(e.carry, pcm...)
	for len(e.carry) >= frameBytes {
		frame := e.carry[:frameBytes]
		e.carry = e.carry[frameBytes:]
		e.frames++
		level := rms(frame)
		if e.frames <= calibFrames {
			if level < e.floor {
				e.floor = level
			}
			continue
		}
		threshold := math.Max(minThreshold, e.floor*3)
		if level > threshold {
			e.speech++
			e.quiet = 0
		} else if e.speech > 0 {
			e.quiet++
		}
		switch {
		case e.speech >= minSpeech && e.quiet >= endQuiet:
			return spoke
		case e.speech < minSpeech && e.frames >= e.noSpeech:
			return silent
		case e.frames >= e.maxFrames:
			if e.speech >= minSpeech {
				return tooLong
			}
			return silent
		}
	}
	return listening
}
