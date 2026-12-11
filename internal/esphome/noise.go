package esphome

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// Noise_NNpsk0_25519_ChaChaPoly_SHA256, initiator side, as the ESPHome
// native API uses it: Home Assistant (here: the house) initiates, the
// device answers. The prologue is ESPHome's "NoiseAPIInit" and two zero
// bytes. A device without a key takes the all-zero PSK, which is how a key
// is first set without it ever crossing the network readable.

const noiseProtocol = "Noise_NNpsk0_25519_ChaChaPoly_SHA256"

var noisePrologue = []byte("NoiseAPIInit\x00\x00")

type cipherState struct {
	k [32]byte
	n uint64
}

func (c *cipherState) nonce() *[12]byte {
	var nonce [12]byte
	binary.LittleEndian.PutUint64(nonce[4:], c.n)
	return &nonce
}

func (c *cipherState) encrypt(ad, pt []byte) []byte {
	out := seal(&c.k, c.nonce(), pt, ad)
	c.n++
	return out
}

// decrypt advances the nonce only on success, as the device does: a bad
// frame closes the link anyway, but the two sides must count alike.
func (c *cipherState) decrypt(ad, ct []byte) ([]byte, error) {
	out, err := open(&c.k, c.nonce(), ct, ad)
	if err != nil {
		return nil, err
	}
	c.n++
	return out, nil
}

type handshake struct {
	h, ck [32]byte
	k     cipherState
	hasK  bool
	e     *ecdh.PrivateKey
}

func hkdf(ck *[32]byte, in []byte, outs int) [3][32]byte {
	var res [3][32]byte
	m := hmac.New(sha256.New, ck[:])
	m.Write(in)
	temp := m.Sum(nil)
	prev := []byte{}
	for i := 0; i < outs; i++ {
		m = hmac.New(sha256.New, temp)
		m.Write(prev)
		m.Write([]byte{byte(i + 1)})
		prev = m.Sum(nil)
		copy(res[i][:], prev)
	}
	return res
}

func (s *handshake) mixHash(data []byte) {
	h := sha256.New()
	h.Write(s.h[:])
	h.Write(data)
	copy(s.h[:], h.Sum(nil))
}

func (s *handshake) mixKey(in []byte) {
	o := hkdf(&s.ck, in, 2)
	s.ck, s.k = o[0], cipherState{k: o[1]}
	s.hasK = true
}

func (s *handshake) mixKeyAndHash(in []byte) {
	o := hkdf(&s.ck, in, 3)
	s.ck = o[0]
	s.mixHash(o[1][:])
	s.k = cipherState{k: o[2]}
	s.hasK = true
}

func newInitiator(e *ecdh.PrivateKey) *handshake {
	s := &handshake{e: e}
	s.h = sha256.Sum256([]byte(noiseProtocol)) // longer than 32 bytes: hashed
	s.ck = s.h
	s.mixHash(noisePrologue)
	return s
}

// writeMsg1 is "-> psk, e" with an empty payload.
func (s *handshake) writeMsg1(psk *[32]byte) []byte {
	s.mixKeyAndHash(psk[:])
	pub := s.e.PublicKey().Bytes()
	s.mixHash(pub)
	s.mixKey(pub) // PSK handshakes mix every ephemeral key into the key too
	tag := s.k.encrypt(s.h[:], nil)
	s.mixHash(tag)
	return append(append([]byte{}, pub...), tag...)
}

var errHandshake = errors.New("esphome: noise handshake failed")

// readMsg2 is "<- e, ee"; it returns the send and receive states.
func (s *handshake) readMsg2(msg []byte) (tx, rx *cipherState, err error) {
	if len(msg) < 32+tagSize {
		return nil, nil, errHandshake
	}
	re := msg[:32]
	s.mixHash(re)
	s.mixKey(re)
	pub, err := ecdh.X25519().NewPublicKey(re)
	if err != nil {
		return nil, nil, errHandshake
	}
	dh, err := s.e.ECDH(pub)
	if err != nil {
		return nil, nil, errHandshake
	}
	s.mixKey(dh)
	if _, err := s.k.decrypt(s.h[:], msg[32:]); err != nil {
		return nil, nil, errHandshake
	}
	s.mixHash(msg[32:])
	o := hkdf(&s.ck, nil, 2)
	// the initiator sends with the first key
	return &cipherState{k: o[0]}, &cipherState{k: o[1]}, nil
}

func newEphemeral() (*ecdh.PrivateKey, error) { return ecdh.X25519().GenerateKey(rand.Reader) }
