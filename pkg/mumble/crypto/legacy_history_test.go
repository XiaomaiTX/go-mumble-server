package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestLegacyReceiveHistoryDistinguishesZeroFromUnused(t *testing.T) {
	nonce := make([]byte, 16)
	nonce[0] = 12
	enc, dec := NewCryptState(ModeLegacy), NewCryptState(ModeLegacy)
	for _, k := range []byte{19, 24} {
		key := bytes.Repeat([]byte{k}, 16)
		if err := enc.SetKey(key, nonce, nonce); err != nil {
			t.Fatal(err)
		}
		if err := dec.SetKey(key, nonce, nonce); err != nil {
			t.Fatal(err)
		}
		payload := []byte{0x20, 0x01}
		plain := make([]byte, len(payload))
		first := make([]byte, len(payload)+enc.Overhead())
		second := make([]byte, len(first))
		for _, packet := range [][]byte{first, second} {
			if err := enc.Encrypt(packet, payload); err != nil {
				t.Fatal(err)
			}
			if err := dec.Decrypt(plain, packet); err != nil || !bytes.Equal(plain, payload) {
				t.Fatalf("first-use nonce slot was rejected: %v", err)
			}
		}
		if err := dec.Decrypt(plain, first); !errors.Is(err, ErrReplayDetected) {
			t.Fatalf("previously recorded packet replay: %v", err)
		}
	}
}
