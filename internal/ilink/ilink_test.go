package ilink

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"testing"
)

func TestAESECBRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	cases := [][]byte{
		[]byte(""),
		[]byte("hello wxrelay"),
		bytes.Repeat([]byte("A"), 16),
		bytes.Repeat([]byte("B"), 37),
	}
	for _, pt := range cases {
		ct, err := EncryptAESECB(pt, key)
		if err != nil {
			t.Fatalf("encrypt failed: %v", err)
		}
		if len(ct)%16 != 0 {
			t.Fatalf("ciphertext not block-aligned: %d", len(ct))
		}
		dec, err := DecryptAESECB(ct, key)
		if err != nil {
			t.Fatalf("decrypt failed: %v", err)
		}
		if !bytes.Equal(dec, pt) {
			t.Fatalf("roundtrip mismatch: got %q want %q", dec, pt)
		}
	}
}

func TestRandomWechatUINFormat(t *testing.T) {
	uin := RandomWechatUIN()
	raw, err := base64.StdEncoding.DecodeString(uin)
	if err != nil {
		t.Fatalf("invalid base64: %v", err)
	}
	if _, err := strconv.ParseUint(string(raw), 10, 32); err != nil {
		t.Fatalf("decoded UIN not uint32 decimal string: %q (%v)", string(raw), err)
	}
}
