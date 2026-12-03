// Package auth protects minig's HTTP API with OAuth2 bearer tokens issued by
// Keycloak, the same way db-introspect does: the token's signature is checked
// locally against the realm's JWKS certificate URL, then its expiry, its exact
// issuer, the configured client (aud or azp), and optionally a role. Nothing
// is sent to Keycloak per request; only the public keys are fetched.
//
// It uses the standard library only. Accepted algorithms are RS256/384/512,
// PS256/384/512 and ES256/384/512, and the key must match the algorithm;
// "none" and HMAC tokens are refused.
package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	_ "crypto/sha256" // hash implementations for crypto.Hash
	_ "crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Config is what a realm and client need to be trusted.
type Config struct {
	JWKSURL           string        // the realm's certs endpoint
	Issuer            string        // must equal the token's iss exactly
	ClientID          string        // must be in aud, or be azp
	RequiredRole      string        // optional realm or client role
	RefreshInterval   time.Duration // how often the keys are fetched again
	AllowInsecureHTTP bool          // allow an http:// JWKS URL
	HTTPClient        *http.Client
}

// Principal is who a verified token belongs to.
type Principal struct {
	Subject  string
	Username string
	Email    string
	Roles    []string
	Issuer   string
	ClientID string
	Claims   map[string]any
}

type publicKey struct {
	key crypto.PublicKey
	alg string // from the JWK, if it names one
}

// Verifier checks bearer tokens against one realm and client.
type Verifier struct {
	cfg    Config
	client *http.Client
	now    func() time.Time

	mu       sync.RWMutex
	keys     map[string]publicKey
	fetched  time.Time
	lastMiss time.Time
	fetching sync.Mutex
}

const (
	maxTokenBytes  = 64 * 1024
	maxJWKSBytes   = 1 << 20
	missRefreshGap = 30 * time.Second // at most one extra fetch per gap for an unknown kid
)

var (
	errNoKey = errors.New("no signing key matches the token")
	hashes   = map[string]crypto.Hash{"256": crypto.SHA256, "384": crypto.SHA384, "512": crypto.SHA512}
)

// New checks the configuration. Call Warm before serving.
func New(cfg Config) (*Verifier, error) {
	cfg.JWKSURL, cfg.Issuer, cfg.ClientID = strings.TrimSpace(cfg.JWKSURL), strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/"), strings.TrimSpace(cfg.ClientID)
	if cfg.JWKSURL == "" || cfg.Issuer == "" || cfg.ClientID == "" {
		return nil, errors.New("Keycloak certificate URL, issuer, and client ID are required")
	}
	u, err := url.Parse(cfg.JWKSURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("invalid Keycloak certificate URL %q", cfg.JWKSURL)
	}
	if u.Scheme != "https" && !cfg.AllowInsecureHTTP {
		return nil, errors.New("Keycloak certificate URL must use HTTPS; set KEYCLOAK_ALLOW_INSECURE_HTTP=true only for a trusted internal HTTP deployment")
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = 15 * time.Minute
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Verifier{cfg: cfg, client: client, now: time.Now}, nil
}

// Warm fetches the signing keys, so a wrong URL fails at startup.
func (v *Verifier) Warm(ctx context.Context) error {
	return v.refresh(ctx)
}

// Issuer is the realm the verifier trusts.
func (v *Verifier) Issuer() string { return v.cfg.Issuer }

func (v *Verifier) refresh(ctx context.Context) error {
	v.fetching.Lock()
	defer v.fetching.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch Keycloak JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch Keycloak JWKS: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return fmt.Errorf("read Keycloak JWKS: %w", err)
	}
	if len(body) > maxJWKSBytes {
		return errors.New("Keycloak JWKS is too large")
	}
	keys, err := parseJWKS(body)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.keys, v.fetched = keys, v.now()
	v.mu.Unlock()
	return nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func parseJWKS(body []byte) (map[string]publicKey, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("parse Keycloak JWKS: %w", err)
	}
	keys := map[string]publicKey{}
	for i, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue // an encryption key never signs a token
		}
		key, err := k.publicKey()
		if err != nil {
			continue // a key type this verifier does not use
		}
		kid := k.Kid
		if kid == "" {
			kid = fmt.Sprintf("#%d", i)
		}
		keys[kid] = publicKey{key: key, alg: k.Alg}
	}
	if len(keys) == 0 {
		return nil, errors.New("Keycloak JWKS holds no usable signing key")
	}
	return keys, nil
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err1 := b64Int(k.N)
		e, err2 := b64Int(k.E)
		if err1 != nil || err2 != nil || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31 || n.BitLen() < 2048 {
			return nil, errors.New("bad RSA key")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, errors.New("unsupported curve")
		}
		x, err1 := b64Int(k.X)
		y, err2 := b64Int(k.Y)
		if err1 != nil || err2 != nil {
			return nil, errors.New("bad EC key")
		}
		// Encoding the point checks that it lies on the curve.
		size := (curve.Params().BitSize + 7) / 8
		if len(x.Bytes()) > size || len(y.Bytes()) > size {
			return nil, errors.New("bad EC key")
		}
		point := make([]byte, 1+2*size)
		point[0] = 4
		x.FillBytes(point[1 : 1+size])
		y.FillBytes(point[1+size:])
		key, err := ecdsa.ParseUncompressedPublicKey(curve, point)
		if err != nil {
			return nil, errors.New("bad EC key")
		}
		return key, nil
	}
	return nil, errors.New("unsupported key type")
}

func b64Int(s string) (*big.Int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil || len(raw) == 0 {
		return nil, errors.New("bad number")
	}
	return new(big.Int).SetBytes(raw), nil
}

// key finds the signing key for a token, fetching the keys again when they
// are due, or once per gap when the token names a key not seen yet (Keycloak
// rotated its keys).
func (v *Verifier) key(ctx context.Context, kid string) (publicKey, error) {
	v.mu.RLock()
	keys, fetched := v.keys, v.fetched
	v.mu.RUnlock()
	if keys == nil || v.now().Sub(fetched) > v.cfg.RefreshInterval {
		if err := v.refresh(ctx); err != nil && keys == nil {
			return publicKey{}, err
		}
		v.mu.RLock()
		keys = v.keys
		v.mu.RUnlock()
	}
	if k, ok := lookup(keys, kid); ok {
		return k, nil
	}
	v.mu.Lock()
	due := v.now().Sub(v.lastMiss) >= missRefreshGap
	if due {
		v.lastMiss = v.now()
	}
	v.mu.Unlock()
	if !due || v.refresh(ctx) != nil {
		return publicKey{}, errNoKey
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if k, ok := lookup(v.keys, kid); ok {
		return k, nil
	}
	return publicKey{}, errNoKey
}

func lookup(keys map[string]publicKey, kid string) (publicKey, bool) {
	if kid != "" {
		k, ok := keys[kid]
		return k, ok
	}
	if len(keys) == 1 {
		for _, k := range keys {
			return k, true
		}
	}
	return publicKey{}, false
}

// Verify checks a raw bearer token and returns its owner.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if len(raw) > maxTokenBytes {
		return nil, errors.New("bearer token is too large")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("bearer token is not a signed JWT")
	}
	var header struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if err := decodePart(parts[0], &header); err != nil {
		return nil, fmt.Errorf("token header: %w", err)
	}
	if len(header.Crit) > 0 {
		return nil, errors.New("token has critical header extensions")
	}
	hash, ok := hashes[strings.TrimLeft(header.Alg, "RSPE")]
	family := strings.TrimRight(header.Alg, "0123456789")
	if !ok || (family != "RS" && family != "PS" && family != "ES") || len(header.Alg) != 5 {
		return nil, fmt.Errorf("token algorithm %q is not accepted", header.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("token signature is not base64url")
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	if key.alg != "" && key.alg != header.Alg {
		return nil, errors.New("token algorithm does not match its key")
	}
	h := hash.New()
	h.Write([]byte(parts[0] + "." + parts[1]))
	digest := h.Sum(nil)
	switch pub := key.key.(type) {
	case *rsa.PublicKey:
		switch family {
		case "RS":
			err = rsa.VerifyPKCS1v15(pub, hash, digest, sig)
		case "PS":
			err = rsa.VerifyPSS(pub, hash, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		default:
			err = errors.New("token algorithm does not match its key")
		}
	case *ecdsa.PublicKey:
		size := (pub.Curve.Params().BitSize + 7) / 8
		if family != "ES" || len(sig) != 2*size || hash.Size()*8 != map[int]int{32: 256, 48: 384, 66: 512}[size] {
			err = errors.New("token algorithm does not match its key")
		} else if !ecdsa.Verify(pub, digest, new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:])) {
			err = errors.New("bad signature")
		}
	default:
		err = errors.New("unsupported key")
	}
	if err != nil {
		return nil, errors.New("token signature is not valid")
	}

	var claims map[string]any
	if err := decodePart(parts[1], &claims); err != nil {
		return nil, fmt.Errorf("token claims: %w", err)
	}
	now := v.now().Unix()
	exp, ok := numberClaim(claims, "exp")
	if !ok {
		return nil, errors.New("token has no expiry")
	}
	if now >= exp {
		return nil, errors.New("token has expired")
	}
	if nbf, ok := numberClaim(claims, "nbf"); ok && now < nbf {
		return nil, errors.New("token is not valid yet")
	}
	if iat, ok := numberClaim(claims, "iat"); ok && now < iat {
		return nil, errors.New("token was issued in the future")
	}
	if iss, _ := claims["iss"].(string); iss != v.cfg.Issuer {
		return nil, errors.New("token was not issued by the configured issuer")
	}
	if !forClient(claims, v.cfg.ClientID) {
		return nil, errors.New("token was not issued for the configured client")
	}
	roles := append(stringList(claims, "realm_access", "roles"), stringList(claims, "resource_access", v.cfg.ClientID, "roles")...)
	if v.cfg.RequiredRole != "" && !slices.Contains(roles, v.cfg.RequiredRole) {
		return nil, errors.New("token does not contain the required role")
	}
	str := func(name string) string { s, _ := claims[name].(string); return s }
	return &Principal{
		Subject: str("sub"), Username: str("preferred_username"), Email: str("email"),
		Roles: roles, Issuer: v.cfg.Issuer, ClientID: v.cfg.ClientID, Claims: claims,
	}, nil
}

func decodePart(part string, out any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return errors.New("not base64url")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return errors.New("not a JSON object")
	}
	return nil
}

func numberClaim(claims map[string]any, name string) (int64, bool) {
	n, ok := claims[name].(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	f, err := n.Float64()
	return int64(f), err == nil
}

func forClient(claims map[string]any, client string) bool {
	switch aud := claims["aud"].(type) {
	case string:
		if aud == client {
			return true
		}
	case []any:
		for _, a := range aud {
			if a == client {
				return true
			}
		}
	}
	azp, _ := claims["azp"].(string)
	return azp == client
}

func stringList(claims map[string]any, path ...string) []string {
	var cur any = claims
	for _, key := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[key]
	}
	items, _ := cur.([]any)
	var out []string
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

type principalKey struct{}

// WithPrincipal stores the token's owner in a request context.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom is the owner of the request's token, or nil.
func PrincipalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p
}
