package storage

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"os"
	"strings"
)

// NewKey makes an ed25519 key pair: the private key in OpenSSH's own
// format (what ssh, scp, sftp and rsync read), and the public key as the
// one line an authorized_keys file or a storage box's key list takes.
//
// Written here, not by ssh-keygen: the key is made when a destination is
// saved, from the panel, on a machine that may not have ssh-keygen yet,
// and the operator has to see the public key at once to install it.
func NewKey(comment string) (private []byte, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	const typ = "ssh-ed25519"
	var blob bytes.Buffer
	putString(&blob, []byte(typ))
	putString(&blob, pub)

	var sec bytes.Buffer
	var check [4]byte
	_, _ = rand.Read(check[:])
	sec.Write(check[:])
	sec.Write(check[:])
	putString(&sec, []byte(typ))
	putString(&sec, pub)
	putString(&sec, priv) // seed and public key, 64 bytes, as OpenSSH keeps it
	putString(&sec, []byte(comment))
	for i := byte(1); sec.Len()%8 != 0; i++ {
		sec.WriteByte(i)
	}

	var out bytes.Buffer
	out.WriteString("openssh-key-v1\x00")
	putString(&out, []byte("none")) // cipher: the file is the house's alone, 0600
	putString(&out, []byte("none")) // kdf
	putString(&out, nil)            // kdf options
	_ = binary.Write(&out, binary.BigEndian, uint32(1))
	putString(&out, blob.Bytes())
	putString(&out, sec.Bytes())
	private = pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: out.Bytes()})
	public = typ + " " + base64.StdEncoding.EncodeToString(blob.Bytes())
	if comment != "" {
		public += " " + comment
	}
	return private, public, nil
}

func putString(b *bytes.Buffer, s []byte) {
	_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
	b.Write(s)
}

// PublicKey reads the public line back out of a private key NewKey
// wrote, so only the private file needs keeping.
func PublicKey(private []byte, comment string) (string, error) {
	blk, _ := pem.Decode(private)
	if blk == nil || blk.Type != "OPENSSH PRIVATE KEY" {
		return "", errors.New("not an OpenSSH private key")
	}
	r := bytes.NewReader(blk.Bytes)
	magic := make([]byte, len("openssh-key-v1\x00"))
	if _, err := r.Read(magic); err != nil || string(magic) != "openssh-key-v1\x00" {
		return "", errors.New("not an OpenSSH private key")
	}
	for i := 0; i < 3; i++ { // cipher, kdf, kdf options
		if _, err := getString(r); err != nil {
			return "", err
		}
	}
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || n != 1 {
		return "", errors.New("the key file holds no single key")
	}
	blob, err := getString(r)
	if err != nil {
		return "", err
	}
	typ, err := getString(bytes.NewReader(blob))
	if err != nil {
		return "", err
	}
	out := string(typ) + " " + base64.StdEncoding.EncodeToString(blob)
	if comment != "" {
		out += " " + comment
	}
	return out, nil
}

func getString(r *bytes.Reader) ([]byte, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if int(n) > r.Len() {
		return nil, errors.New("truncated key")
	}
	b := make([]byte, n)
	_, err := r.Read(b)
	return b, err
}

// ReadPublicKey is the public line of the private key in file.
func ReadPublicKey(file, comment string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return PublicKey(raw, comment)
}

// ImportKey checks a private key pasted by the operator (an existing
// key the server already trusts) is one ssh can use without a
// passphrase: it is run with BatchMode, where a passphrase cannot be
// typed.
func ImportKey(text string) ([]byte, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")) + "\n"
	blk, _ := pem.Decode([]byte(text))
	if blk == nil || !strings.HasSuffix(blk.Type, "PRIVATE KEY") {
		return nil, errors.New("not a private key (-----BEGIN … PRIVATE KEY-----)")
	}
	if blk.Type == "OPENSSH PRIVATE KEY" {
		r := bytes.NewReader(blk.Bytes)
		magic := make([]byte, len("openssh-key-v1\x00"))
		_, _ = r.Read(magic)
		cipher, err := getString(r)
		if err != nil {
			return nil, errors.New("not a readable OpenSSH key")
		}
		if string(cipher) != "none" {
			return nil, errors.New("the key has a passphrase; the house runs ssh with nobody to type it: use a key without one")
		}
	} else if strings.Contains(text, "ENCRYPTED") {
		return nil, errors.New("the key has a passphrase; use a key without one")
	}
	return []byte(text), nil
}
