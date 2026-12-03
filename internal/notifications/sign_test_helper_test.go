package notifications

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// signBody is what a receiver computes to check a delivery.
func signBody(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
