package remoteaccess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// PairingCode is what the cloud gives a recorder to show its owner.
type PairingCode struct {
	// Code is the code to display, e.g. "K7QM-4XPD".
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
	// ClaimURL opens the claim page with the code filled in; it is what
	// the QR code holds.
	ClaimURL string `json:"claimUrl"`
	// ConnectURL is the hub endpoint to connect to and wait on.
	ConnectURL string `json:"connectUrl"`
}

// PublicKeyString is the form a recorder's public key takes on the
// wire: SPKI DER, base64.
func PublicKeyString(pub *ecdsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// RequestPairingCode asks the cloud at endpoint (e.g.
// https://api.raikada.com) for a pairing code. The request is signed
// with the recorder's identity key and carries the public key, which
// the cloud registers when the owner claims the code. name is the
// recorder's name, offered as the site's default name.
func RequestPairingCode(
	ctx context.Context,
	client *http.Client,
	endpoint, recorderID string,
	key *ecdsa.PrivateKey,
	name string,
) (*PairingCode, error) {
	pub, err := PublicKeyString(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	ts := time.Now().Unix()
	sig, err := sign(key, "pairing|"+recorderID+"|"+pub+"|"+strconv.FormatInt(ts, 10))
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"recorderId": recorderID,
		"publicKey":  pub,
		"name":       name,
		"ts":         ts,
		"sig":        sig,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(endpoint, "/")+"/v1/pairing/codes", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking the cloud for a pairing code: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusCreated {
		var apiErr struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &apiErr) //nolint:errcheck
		if apiErr.Error == "" {
			apiErr.Error = res.Status
		}
		return nil, fmt.Errorf("the cloud refused a pairing code: %s", apiErr.Error)
	}
	var code PairingCode
	if err := json.Unmarshal(data, &code); err != nil {
		return nil, fmt.Errorf("reading the pairing code: %w", err)
	}
	return &code, nil
}
