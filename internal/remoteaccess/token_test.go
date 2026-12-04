package remoteaccess

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

const (
	testIssuer   = "https://api.test"
	testRecorder = "0193a000-0000-7000-8000-000000000001"
)

type testCloudKey struct {
	kid  string
	priv *ecdsa.PrivateKey
}

func newTestCloudKey(t *testing.T, kid string) *testCloudKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return &testCloudKey{kid: kid, priv: priv}
}

func testJWKS(keys ...*testCloudKey) []byte {
	type k struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		Kid string `json:"kid"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}
	var doc struct {
		Keys []k `json:"keys"`
	}
	for _, key := range keys {
		x := make([]byte, 32)
		y := make([]byte, 32)
		key.priv.X.FillBytes(x)
		key.priv.Y.FillBytes(y)
		doc.Keys = append(doc.Keys, k{
			Kty: "EC", Crv: "P-256", Kid: key.kid,
			X: base64.RawURLEncoding.EncodeToString(x),
			Y: base64.RawURLEncoding.EncodeToString(y),
		})
	}
	out, _ := json.Marshal(doc)
	return out
}

func (k *testCloudKey) token(t *testing.T, change func(jwt.MapClaims)) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":   testIssuer,
		"aud":   "recorder:" + testRecorder,
		"sub":   "acct_1",
		"role":  "operator",
		"email": "sam@example.com",
		"name":  "Sam",
		"jti":   rand.Text(),
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
	}
	if change != nil {
		change(claims)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = k.kid
	s, err := tok.SignedString(k.priv)
	require.NoError(t, err)
	return s
}

func TestTokenVerify(t *testing.T) {
	key := newTestCloudKey(t, "k1")
	v := NewTokenVerifier(testIssuer, testRecorder)

	_, err := v.Verify(key.token(t, nil))
	require.Error(t, err, "no keys loaded yet")

	require.NoError(t, v.SetJWKS(testJWKS(key)))

	tok := key.token(t, nil)
	claims, err := v.Verify(tok)
	require.NoError(t, err)
	require.Equal(t, "acct_1", claims.AccountID)
	require.Equal(t, "operator", string(claims.Role))
	require.Equal(t, "sam@example.com", claims.Email)

	_, err = v.Verify(tok)
	require.ErrorIs(t, err, ErrTokenReplayed)

	for name, change := range map[string]func(jwt.MapClaims){
		"expired":        func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-2 * time.Minute).Unix() },
		"no expiry":      func(c jwt.MapClaims) { delete(c, "exp") },
		"lives too long": func(c jwt.MapClaims) { c["exp"] = time.Now().Add(2 * time.Hour).Unix() },
		"wrong audience": func(c jwt.MapClaims) { c["aud"] = "recorder:someone-else" },
		"wrong issuer":   func(c jwt.MapClaims) { c["iss"] = "https://evil.test" },
		"unknown role":   func(c jwt.MapClaims) { c["role"] = "superuser" },
		"no jti":         func(c jwt.MapClaims) { delete(c, "jti") },
		"no sub":         func(c jwt.MapClaims) { delete(c, "sub") },
	} {
		_, err = v.Verify(key.token(t, change))
		require.Error(t, err, name)
	}

	other := newTestCloudKey(t, "k1")
	_, err = v.Verify(other.token(t, nil))
	require.Error(t, err, "signed by a key the cloud did not publish")
}

func TestTokenRejectsOtherAlgorithms(t *testing.T) {
	key := newTestCloudKey(t, "k1")
	v := NewTokenVerifier(testIssuer, testRecorder)
	require.NoError(t, v.SetJWKS(testJWKS(key)))

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": testIssuer, "aud": "recorder:" + testRecorder, "sub": "a", "role": "owner",
		"jti": "x", "exp": time.Now().Add(time.Minute).Unix(),
	})
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString([]byte("secret"))
	require.NoError(t, err)
	_, err = v.Verify(s)
	require.Error(t, err)
}

func TestTokenKeyRotation(t *testing.T) {
	oldKey := newTestCloudKey(t, "k1")
	newKey := newTestCloudKey(t, "k2")
	v := NewTokenVerifier(testIssuer, testRecorder)
	require.NoError(t, v.SetJWKS(testJWKS(oldKey)))

	_, err := v.Verify(newKey.token(t, nil))
	require.Error(t, err)

	require.NoError(t, v.SetJWKS(testJWKS(oldKey, newKey)))
	_, err = v.Verify(newKey.token(t, nil))
	require.NoError(t, err)
	_, err = v.Verify(oldKey.token(t, nil))
	require.NoError(t, err)

	require.NoError(t, v.SetJWKS(testJWKS(newKey)))
	_, err = v.Verify(oldKey.token(t, nil))
	require.Error(t, err, "retired key")

	// A document with nothing usable keeps the current keys.
	require.Error(t, v.SetJWKS([]byte(`{"keys":[{"kty":"RSA","kid":"r"}]}`)))
	_, err = v.Verify(newKey.token(t, nil))
	require.NoError(t, err)
}
