package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
)

func New(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func Seal(aead cipher.AEAD, data, aad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, data, aad), nil
}

func Open(aead cipher.AEAD, packed, aad []byte) ([]byte, error) {
	n := aead.NonceSize()
	if len(packed) < n {
		return nil, errors.New("missing nonce")
	}
	return aead.Open(nil, packed[:n], packed[n:], aad)
}
