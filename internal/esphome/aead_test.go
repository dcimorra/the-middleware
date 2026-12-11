package esphome

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8439 2.5.2
func TestPoly1305MatchesTheRFC(t *testing.T) {
	var key [32]byte
	copy(key[:], unhex(t, "85d6be7857556d337f4452fe42d506a80103808afb0db2fd4abff6af4149f51b"))
	tag := poly1305(&key, []byte("Cryptographic Forum Research Group"))
	if got := hex.EncodeToString(tag[:]); got != "a8061dc1305136c6c22b8baf0c0127a9" {
		t.Fatalf("tag %s", got)
	}
}

// RFC 8439 2.8.2
func TestAEADMatchesTheRFC(t *testing.T) {
	var key [32]byte
	var nonce [12]byte
	copy(key[:], unhex(t, "808182838485868788898a8b8c8d8e8f909192939495969798999a9b9c9d9e9f"))
	copy(nonce[:], unhex(t, "070000004041424344454647"))
	ad := unhex(t, "50515253c0c1c2c3c4c5c6c7")
	pt := []byte("Ladies and Gentlemen of the class of '99: If I could offer you only one tip for the future, sunscreen would be it.")
	sealed := seal(&key, &nonce, pt, ad)
	want := "d31a8d34648e60db7b86afbc53ef7ec2a4aded51296e08fea9e2b5a736ee62d63dbea45e8ca9671282fafb69da92728b1a71de0a9e060b2905d6a5b67ecd3b3692ddbd7f2d778b8c9803aee328091b58fab324e4fad675945585808b4831d7bc3ff4def08e4b7a9de576d26586cec64b6116" +
		"1ae10b594f09e26a7e902ecbd0600691"
	if got := hex.EncodeToString(sealed); got != want {
		t.Fatalf("sealed\n%s\nwant\n%s", got, want)
	}
	back, err := open(&key, &nonce, sealed, ad)
	if err != nil || !bytes.Equal(back, pt) {
		t.Fatalf("open: %v %q", err, back)
	}
	sealed[3] ^= 1
	if _, err := open(&key, &nonce, sealed, ad); err == nil {
		t.Fatal("a flipped bit was accepted")
	}
}

// The same inputs sealed by Python's cryptography (OpenSSL), at lengths on
// both sides of the 16 and 64 byte boundaries where a limb or block bug
// shows: the sha256 of each result.
func TestAEADMatchesOpenSSLAtEveryBoundary(t *testing.T) {
	want := []struct {
		n   int
		sum string
	}{
		{0, "3e5861ee4d373936f794568a045f920dbe36353e4f6bb0a74a97afd055a13c64"},
		{1, "1ac379727fe46c7b35f56ee44d464be37e8ad89f68bb98c6c473d63fb2b89b84"},
		{15, "7a4aa2c17f241351516724d4559bb26e4e3f52f014e846d6efe621949669cc72"},
		{16, "a353f34ae3e9be72dce579fd273c2b5443ea4bbcfbc06c5784fca3ed763d08cd"},
		{17, "903094beeec07f754d566b85c65b62f9c9874bb7025333f95d6b62ec239bd289"},
		{63, "7e9ce1dc465b8a028af916618cdc09e9a12c697a82a020086a5448e04640f5ba"},
		{64, "e011d61fe21ead809b1706ec8bd18aba74aaff21bd2fc4beebf3e347a3e4a9c6"},
		{65, "3e063331df807f34ac5b3eedab6b716e0f498528b45193c76115ce5f1b6bcf8e"},
		{200, "a70a7551abb6981495925838cd4986b7c257e5dfec0b4c60cce3e7c9a5538c61"},
		{1000, "6ec1f5c08a2f5b48b4412f11a530c15b584a74eb84799e60eb81f74979482b71"},
	}
	for _, w := range want {
		seed := sha256.Sum256([]byte(fmt.Sprintf("esphome-%d", w.n)))
		key := seed
		ns := sha256.Sum256(seed[:])
		var nonce [12]byte
		copy(nonce[:], ns[:12])
		p := sha256.Sum256(append([]byte("pt"), seed[:]...))
		pt := bytes.Repeat(p[:], 40)[:w.n]
		a := sha256.Sum256(append([]byte("ad"), seed[:]...))
		ad := a[:w.n%33]
		sealed := seal(&key, &nonce, pt, ad)
		if got := sha256.Sum256(sealed); hex.EncodeToString(got[:]) != w.sum {
			t.Errorf("length %d differs from OpenSSL", w.n)
		}
		if back, err := open(&key, &nonce, sealed, ad); err != nil || !bytes.Equal(back, pt) {
			t.Errorf("length %d does not open: %v", w.n, err)
		}
	}
}
