package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Test fixtures: a local realm with throwaway keys.
const (
	testIssuer = "https://keycloak.test/realms/test"
	testClient = "minig"
)

type realm struct {
	rsaKey  *rsa.PrivateKey
	ecKey   *ecdsa.PrivateKey
	keys    atomic.Value // []map[string]string
	fetches atomic.Int32
	srv     *httptest.Server
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func newRealm(t *testing.T) *realm {
	t.Helper()
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := &realm{rsaKey: rk, ecKey: ek}
	r.keys.Store([]map[string]string{r.rsaJWK("rsa-1", &rk.PublicKey), r.ecJWK("ec-1", &ek.PublicKey)})
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.fetches.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": r.keys.Load()})
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *realm) rsaJWK(kid string, pub *rsa.PublicKey) map[string]string {
	return map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256", "n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())}
}

func (r *realm) ecJWK(kid string, pub *ecdsa.PublicKey) map[string]string {
	raw, _ := pub.Bytes()
	return map[string]string{"kty": "EC", "kid": kid, "use": "sig", "crv": "P-256", "x": b64(raw[1:33]), "y": b64(raw[33:])}
}

func (r *realm) verifier(t *testing.T, role string) *Verifier {
	t.Helper()
	v, err := New(Config{JWKSURL: r.srv.URL + "/certs", Issuer: testIssuer + "/", ClientID: testClient, RequiredRole: role, AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	return v
}

func claims(extra map[string]any) map[string]any {
	c := map[string]any{
		"iss": testIssuer, "sub": "user-1", "azp": testClient, "aud": "account",
		"exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(),
		"preferred_username": "tester",
		"realm_access":       map[string]any{"roles": []string{"offline_access"}},
		"resource_access":    map[string]any{testClient: map[string]any{"roles": []string{"agent-user"}}},
	}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func sign(t *testing.T, alg, kid string, key any, body map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"})
	payload, _ := json.Marshal(body)
	input := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(input))
	var sig []byte
	var err error
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if strings.HasPrefix(alg, "PS") {
			sig, err = rsa.SignPSS(rand.Reader, k, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, digest[:])
		}
	case *ecdsa.PrivateKey:
		rr, ss, e := ecdsa.Sign(rand.Reader, k, digest[:])
		err = e
		sig = make([]byte, 64)
		rr.FillBytes(sig[:32])
		ss.FillBytes(sig[32:])
	case []byte:
		m := hmac.New(sha256.New, k)
		m.Write([]byte(input))
		sig = m.Sum(nil)
	case nil:
		sig = nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + b64(sig)
}

func TestValidTokensAreAccepted(t *testing.T) {
	r := newRealm(t)
	v := r.verifier(t, "agent-user")
	for name, token := range map[string]string{
		"RS256 via azp": sign(t, "RS256", "rsa-1", r.rsaKey, claims(nil)),
		"PS256":         sign(t, "PS256", "rsa-1", r.rsaKey, claims(nil)),
		"ES256":         sign(t, "ES256", "ec-1", r.ecKey, claims(nil)),
		"aud array":     sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"azp": "other", "aud": []string{"account", testClient}})),
	} {
		if name == "PS256" {
			// The JWK says RS256, so a PS256 token with that key is refused.
			if _, err := v.Verify(context.Background(), token); err == nil {
				t.Errorf("%s: a token whose alg differs from its key's is refused", name)
			}
			continue
		}
		p, err := v.Verify(context.Background(), token)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if p.Subject != "user-1" || p.Username != "tester" || strings.Join(p.Roles, ",") != "offline_access,agent-user" {
			t.Errorf("%s: principal %+v", name, p)
		}
	}
}

func TestBadTokensAreRefused(t *testing.T) {
	r := newRealm(t)
	v := r.verifier(t, "agent-user")
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	good := sign(t, "RS256", "rsa-1", r.rsaKey, claims(nil))
	parts := strings.Split(good, ".")
	tampered, _ := json.Marshal(claims(map[string]any{"sub": "admin"}))
	for name, token := range map[string]string{
		"expired":        sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})),
		"no expiry":      sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"exp": nil})),
		"not yet valid":  sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"nbf": time.Now().Add(time.Hour).Unix()})),
		"other issuer":   sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"iss": testIssuer + "-x"})),
		"other client":   sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"azp": "other", "aud": "account"})),
		"no role":        sign(t, "RS256", "rsa-1", r.rsaKey, claims(map[string]any{"resource_access": map[string]any{}})),
		"other key":      sign(t, "RS256", "rsa-1", other, claims(nil)),
		"tampered":       parts[0] + "." + b64(tampered) + "." + parts[2],
		"alg none":       sign(t, "none", "rsa-1", nil, claims(nil)),
		"HS256 with n":   sign(t, "HS256", "rsa-1", []byte(r.rsaJWK("rsa-1", &r.rsaKey.PublicKey)["n"]), claims(nil)),
		"RS256 on EC":    sign(t, "RS256", "ec-1", r.rsaKey, claims(nil)),
		"unknown kid":    sign(t, "RS256", "rsa-9", r.rsaKey, claims(nil)),
		"not a JWT":      "abc.def",
		"garbage header": "!!!.e30.e30",
	} {
		if _, err := v.Verify(context.Background(), token); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Keycloak rotates keys: a token with a new kid makes the keys be fetched
// again, at most once per gap.
func TestRotatedKeyIsFetched(t *testing.T) {
	r := newRealm(t)
	v := r.verifier(t, "")
	rotated, _ := rsa.GenerateKey(rand.Reader, 2048)
	r.keys.Store([]map[string]string{r.rsaJWK("rsa-2", &rotated.PublicKey)})
	before := r.fetches.Load()
	if _, err := v.Verify(context.Background(), sign(t, "RS256", "rsa-2", rotated, claims(nil))); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if r.fetches.Load() != before+1 {
		t.Fatalf("fetches %d -> %d", before, r.fetches.Load())
	}
	for range 3 {
		_, _ = v.Verify(context.Background(), sign(t, "RS256", "rsa-x", rotated, claims(nil)))
	}
	if r.fetches.Load() != before+1 {
		t.Fatalf("within the gap, unknown kids fetch nothing more: %d fetches", r.fetches.Load()-before)
	}
}

func TestConfigIsChecked(t *testing.T) {
	if _, err := New(Config{JWKSURL: "http://kc.test/certs", Issuer: testIssuer, ClientID: testClient}); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Errorf("plain http needs an opt-in: %v", err)
	}
	if _, err := New(Config{JWKSURL: "https://kc.test/certs", Issuer: testIssuer}); err == nil {
		t.Error("a client ID is required")
	}
	if _, err := New(Config{JWKSURL: "https://kc.test/certs", Issuer: testIssuer, ClientID: testClient}); err != nil {
		t.Errorf("https: %v", err)
	}
}
