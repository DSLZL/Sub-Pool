package connection

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

func requestDigest(input any) (string, error) {
	body, err := json.Marshal(input)
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:]), err
}
