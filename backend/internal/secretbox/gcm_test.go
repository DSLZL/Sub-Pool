package secretbox

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

func TestNoncePrefixedFormatCompatibility(t *testing.T) {
	key := bytes.Repeat([]byte{29}, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	current, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{
		"SUB-POOL-PG-BACKUP/1\n",
		"source:bearer",
		"notifications-v1:resend",
		"source:weekly_reclaim",
	} {
		t.Run(scope, func(t *testing.T) {
			aad := []byte(scope)
			value := []byte("stored value")
			nonce := make([]byte, legacy.NonceSize())
			old := legacy.Seal(nonce, nonce, value, aad)
			decoded, err := Open(current, old, aad)
			if err != nil || !bytes.Equal(decoded, value) {
				t.Fatalf("decode original format: %q (%v)", decoded, err)
			}
			packed, err := Seal(current, value, aad)
			if err != nil {
				t.Fatal(err)
			}
			n := legacy.NonceSize()
			decoded, err = legacy.Open(nil, packed[:n], packed[n:], aad)
			if err != nil || !bytes.Equal(decoded, value) {
				t.Fatalf("decode with original reader: %q (%v)", decoded, err)
			}
			if _, err := Open(current, packed, []byte("different scope")); err == nil {
				t.Fatal("decoded with different AAD")
			}
		})
	}
	if _, err := Open(current, nil, nil); err == nil {
		t.Fatal("decoded without nonce")
	}
}
