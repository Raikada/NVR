package remoteaccess

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/bluenviron/mediamtx/internal/rbac"
)

// maxTokenLifetime bounds how far ahead a site-access token may expire.
// The cloud issues them for five minutes; a longer one is refused so
// the replay list stays small.
const maxTokenLifetime = 15 * time.Minute

// tokenLeeway is the clock difference tolerated between cloud and
// recorder.
const tokenLeeway = 30 * time.Second

// SiteClaims are the verified claims of a site-access token.
type SiteClaims struct {
	// AccountID is the cloud account (the token's sub).
	AccountID string
	Role      rbac.Role
	Email     string
	Name      string
	// ID is the token's jti.
	ID        string
	ExpiresAt time.Time
}

// ErrTokenReplayed is returned for a token that was already used.
var ErrTokenReplayed = errors.New("site-access token already used")

// TokenVerifier checks site-access tokens against the cloud's keys.
type TokenVerifier struct {
	issuer   string
	audience string
	now      func() time.Time

	mu   sync.Mutex
	keys map[string]*ecdsa.PublicKey
	seen map[string]time.Time // jti → expiry
}

// NewTokenVerifier returns a verifier for tokens the issuer mints for
// this recorder. It accepts nothing until SetJWKS has been called.
func NewTokenVerifier(issuer, recorderID string) *TokenVerifier {
	return &TokenVerifier{
		issuer:   issuer,
		audience: "recorder:" + recorderID,
		now:      time.Now,
		seen:     make(map[string]time.Time),
	}
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// SetJWKS replaces the trusted keys with those of a JWKS document. Only
// P-256 signing keys are used; others are skipped. A document with no
// usable key is an error and leaves the current keys in place.
func (v *TokenVerifier) SetJWKS(raw []byte) error {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parsing JWKS: %w", err)
	}
	keys := make(map[string]*ecdsa.PublicKey)
	for _, k := range doc.Keys {
		if k.Kty != "EC" || k.Crv != "P-256" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		x, errX := base64.RawURLEncoding.DecodeString(k.X)
		y, errY := base64.RawURLEncoding.DecodeString(k.Y)
		if errX != nil || errY != nil {
			continue
		}
		pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		if !pub.Curve.IsOnCurve(pub.X, pub.Y) { //nolint:staticcheck
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return errors.New("JWKS has no usable P-256 key")
	}
	v.mu.Lock()
	v.keys = keys
	v.mu.Unlock()
	return nil
}

func (v *TokenVerifier) key(t *jwt.Token) (any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.keys) == 0 {
		return nil, errors.New("no cloud keys loaded")
	}
	kid, _ := t.Header["kid"].(string)
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	if kid == "" && len(v.keys) == 1 {
		for _, k := range v.keys {
			return k, nil
		}
	}
	return nil, fmt.Errorf("unknown key %q", kid)
}

// Verify checks a site-access token: signature, issuer, audience,
// expiry, role, and that it has not been used before. A token passes
// once.
func (v *TokenVerifier) Verify(token string) (*SiteClaims, error) {
	now := v.now()
	var mc jwt.MapClaims
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{"ES256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(tokenLeeway),
		jwt.WithTimeFunc(func() time.Time { return now }),
	).ParseWithClaims(token, &mc, v.key)
	if err != nil {
		return nil, err
	}

	exp, err := mc.GetExpirationTime()
	if err != nil || exp == nil {
		return nil, errors.New("token has no expiry")
	}
	if exp.Sub(now) > maxTokenLifetime {
		return nil, errors.New("token lifetime is too long")
	}
	sub, _ := mc["sub"].(string)
	jti, _ := mc["jti"].(string)
	role, _ := mc["role"].(string)
	if sub == "" || jti == "" {
		return nil, errors.New("token lacks sub or jti")
	}
	switch rbac.Role(role) {
	case rbac.RoleOwner, rbac.RoleAdmin, rbac.RoleOperator, rbac.RoleViewer, rbac.RoleAudit:
	default:
		return nil, fmt.Errorf("token has unknown role %q", role)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	for id, until := range v.seen {
		if now.After(until.Add(tokenLeeway)) {
			delete(v.seen, id)
		}
	}
	if _, used := v.seen[jti]; used {
		return nil, ErrTokenReplayed
	}
	v.seen[jti] = exp.Time

	email, _ := mc["email"].(string)
	name, _ := mc["name"].(string)
	return &SiteClaims{
		AccountID: sub,
		Role:      rbac.Role(role),
		Email:     email,
		Name:      name,
		ID:        jti,
		ExpiresAt: exp.Time,
	}, nil
}
