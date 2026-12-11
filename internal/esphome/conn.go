package esphome

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Conn is one native API link, plaintext or Noise, from the client's side:
// the house plays the part Home Assistant plays for an ESPHome device. Who
// opened the TCP connection does not change the roles: a device that dials
// out (ESPHome's `api: outgoing_connection:`, and the Echo's hassmic built
// with it) still waits for the client's hello, it only sends its own server
// hello first so the client can pick the key by its MAC.
type Conn struct {
	nc  net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
	enc bool
	tx  *cipherState
	rx  *cipherState
	// Name and MAC are what the device's Noise server hello said
	// ("aabbccddeeff"); empty on a plaintext link.
	Name, MAC string
}

// ErrKey is a handshake the device refused for its key: the wrong one, or
// none where it has one.
var ErrKey = errors.New("esphome: the device refused the key")

const maxFrame = 1 << 16

func newConn(nc net.Conn) *Conn { return &Conn{nc: nc, r: bufio.NewReaderSize(nc, 8192)} }

// Plain wraps a connection that speaks the plaintext protocol.
func Plain(nc net.Conn) *Conn { return newConn(nc) }

func (c *Conn) writeFrame(data []byte) error {
	if len(data) > 0xffff {
		return fmt.Errorf("esphome: frame of %d bytes", len(data))
	}
	h := []byte{1, byte(len(data) >> 8), byte(len(data))}
	_, err := c.nc.Write(append(h, data...))
	return err
}

func (c *Conn) readFrame() ([]byte, error) {
	var h [3]byte
	if _, err := io.ReadFull(c.r, h[:]); err != nil {
		return nil, err
	}
	if h[0] != 1 {
		// 0x00 is a plaintext device answering a Noise hello
		return nil, errors.New("esphome: the device speaks plaintext, not Noise")
	}
	data := make([]byte, int(h[1])<<8|int(h[2]))
	_, err := io.ReadFull(c.r, data)
	return data, err
}

func parseServerHello(data []byte) (name, mac string, err error) {
	if len(data) < 1 || data[0] != 1 {
		return "", "", errors.New("esphome: the device chose no protocol this side speaks")
	}
	parts := bytes.Split(data[1:], []byte{0})
	if len(parts) > 0 {
		name = string(parts[0])
	}
	if len(parts) > 1 {
		mac = string(parts[1])
	}
	return name, mac, nil
}

func (c *Conn) sendHello(psk *[32]byte) (*handshake, error) {
	e, err := newEphemeral()
	if err != nil {
		return nil, err
	}
	hs := newInitiator(e)
	msg1 := hs.writeMsg1(psk)
	// client hello (empty: the prologue counts its length, two zero
	// bytes) and the first handshake message in one write
	h := []byte{1, 0, 0, 1, byte((len(msg1) + 1) >> 8), byte(len(msg1) + 1), 0}
	_, err = c.nc.Write(append(h, msg1...))
	return hs, err
}

func (c *Conn) finish(hs *handshake) error {
	data, err := c.readFrame()
	if err != nil {
		return err
	}
	if len(data) < 1 || data[0] != 0 {
		if len(data) > 1 {
			return fmt.Errorf("%w: %s", ErrKey, data[1:])
		}
		return ErrKey
	}
	tx, rx, err := hs.readMsg2(data[1:])
	if err != nil {
		return err
	}
	c.tx, c.rx, c.enc = tx, rx, true
	return nil
}

// Noise runs the handshake on a connection the house opened to a device.
func Noise(nc net.Conn, key [32]byte) (*Conn, error) {
	c := newConn(nc)
	hs, err := c.sendHello(&key)
	if err != nil {
		return nil, err
	}
	data, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	if c.Name, c.MAC, err = parseServerHello(data); err != nil {
		return nil, err
	}
	return c, c.finish(hs)
}

// Accept runs the handshake on a connection a device opened to the house.
// The device speaks first, with its name and MAC; keyFor answers the key
// for that MAC, or false for a device the house does not know, whose link
// is closed before anything of it is read.
func Accept(nc net.Conn, keyFor func(name, mac string) ([32]byte, bool)) (*Conn, error) {
	c := newConn(nc)
	data, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	if c.Name, c.MAC, err = parseServerHello(data); err != nil {
		return nil, err
	}
	key, ok := keyFor(c.Name, c.MAC)
	if !ok {
		return nil, fmt.Errorf("esphome: %s (%s) is not a device of this house", c.Name, c.MAC)
	}
	hs, err := c.sendHello(&key)
	if err != nil {
		return nil, err
	}
	return c, c.finish(hs)
}

// Encrypted says the link runs over Noise.
func (c *Conn) Encrypted() bool { return c.enc }

// Write sends one message. Safe from several goroutines.
func (c *Conn) Write(typ int, msg []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.enc {
		if len(msg) > maxFrame-4-tagSize {
			return fmt.Errorf("esphome: message %d of %d bytes", typ, len(msg))
		}
		pt := make([]byte, 4, 4+len(msg))
		binary.BigEndian.PutUint16(pt, uint16(typ))
		binary.BigEndian.PutUint16(pt[2:], uint16(len(msg)))
		return c.writeFrame(c.tx.encrypt(nil, append(pt, msg...)))
	}
	h := []byte{0}
	h = binary.AppendUvarint(h, uint64(len(msg)))
	h = binary.AppendUvarint(h, uint64(typ))
	_, err := c.nc.Write(append(h, msg...))
	return err
}

// Read returns the next message. One reader at a time.
func (c *Conn) Read() (typ int, msg []byte, err error) {
	if c.enc {
		data, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		pt, err := c.rx.decrypt(nil, data)
		if err != nil || len(pt) < 4 {
			return 0, nil, errOpen
		}
		typ, n := int(binary.BigEndian.Uint16(pt)), int(binary.BigEndian.Uint16(pt[2:]))
		if n != len(pt)-4 {
			return 0, nil, errPB
		}
		return typ, pt[4:], nil
	}
	b, err := c.r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	if b != 0 {
		return 0, nil, errors.New("esphome: the device requires encryption")
	}
	n, err := binary.ReadUvarint(c.r)
	if err != nil {
		return 0, nil, err
	}
	t, err := binary.ReadUvarint(c.r)
	if err != nil {
		return 0, nil, err
	}
	if n > 1<<20 {
		return 0, nil, errPB
	}
	msg = make([]byte, n)
	_, err = io.ReadFull(c.r, msg)
	return int(t), msg, err
}

// SetDeadline passes through to the connection.
func (c *Conn) SetDeadline(t time.Time) error { return c.nc.SetDeadline(t) }

// Close closes the link.
func (c *Conn) Close() error { return c.nc.Close() }

// RemoteAddr is the device's address as the house sees it.
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }
