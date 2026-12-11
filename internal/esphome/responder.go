package esphome

import (
	"crypto/ecdh"
	"net"
)

// The responder's side of the handshake: what a device does. The house
// never answers as a device; this is here for the fake device the tests of
// the house's speakers run against (esphometest), so that what they cross
// is the same Noise the Echo speaks, and so the two sides are checked
// against each other on every run (hassmic_test.go checks the house's side
// against the Echo's own when HASSMIC_REPO is set).

// Responder is a device's half of a Noise link.
type Responder struct {
	hs *handshake
	re []byte
}

// NewResponder starts a device's handshake.
func NewResponder() (*Responder, error) {
	e, err := newEphemeral()
	if err != nil {
		return nil, err
	}
	return &Responder{hs: newInitiator(e)}, nil // the same initial state: name and prologue
}

// ReadMsg1 reads "-> psk, e"; false when the PSK is not psk.
func (r *Responder) ReadMsg1(psk *[32]byte, msg []byte) bool {
	s := r.hs
	if len(msg) < 32+tagSize {
		return false
	}
	s.mixKeyAndHash(psk[:])
	r.re = append([]byte(nil), msg[:32]...)
	s.mixHash(r.re)
	s.mixKey(r.re)
	if _, err := s.k.decrypt(s.h[:], msg[32:]); err != nil {
		return false
	}
	s.mixHash(msg[32:])
	return true
}

// WriteMsg2 writes "<- e, ee" and returns the message with the device's
// send and receive states.
func (r *Responder) WriteMsg2() (msg []byte, tx, rx *cipherState, err error) {
	s := r.hs
	pub := s.e.PublicKey().Bytes()
	s.mixHash(pub)
	s.mixKey(pub)
	rpub, err := ecdh.X25519().NewPublicKey(r.re)
	if err != nil {
		return nil, nil, nil, err
	}
	dh, err := s.e.ECDH(rpub)
	if err != nil {
		return nil, nil, nil, err
	}
	s.mixKey(dh)
	tag := s.k.encrypt(s.h[:], nil)
	s.mixHash(tag)
	o := hkdf(&s.ck, nil, 2)
	// the initiator sends with the first key: the device receives with it
	return append(append([]byte{}, pub...), tag...), &cipherState{k: o[1]}, &cipherState{k: o[0]}, nil
}

// DeviceDial is a device's side of a link it opened to a server (the
// outgoing connection): its server hello first, then the client's hello
// and handshake, answered with key. For fake devices in tests.
func DeviceDial(nc net.Conn, key [32]byte, name, mac string) (*Conn, error) {
	c := newConn(nc)
	hello := append([]byte{1}, []byte(name)...)
	hello = append(hello, 0)
	hello = append(append(hello, []byte(mac)...), 0)
	if err := c.writeFrame(hello); err != nil {
		return nil, err
	}
	if _, err := c.readFrame(); err != nil { // the client's hello
		return nil, err
	}
	msg1, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	r, err := NewResponder()
	if err != nil {
		return nil, err
	}
	if len(msg1) < 1 || !r.ReadMsg1(&key, msg1[1:]) {
		c.writeFrame([]byte("\x01Handshake MAC failure"))
		return nil, ErrKey
	}
	msg2, tx, rx, err := r.WriteMsg2()
	if err != nil {
		return nil, err
	}
	if err := c.writeFrame(append([]byte{0}, msg2...)); err != nil {
		return nil, err
	}
	c.tx, c.rx, c.enc, c.Name, c.MAC = tx, rx, true, name, mac
	return c, nil
}
