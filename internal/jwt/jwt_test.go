package jwt

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func mustSign(t *testing.T, key *rsa.PrivateKey, sub string, ttl time.Duration) string {
	t.Helper()
	tok, err := Sign(key, sub, ttl)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func TestRoundTrip(t *testing.T) {
	key, pubB64, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pub, err := ParsePublicKey(pubB64)
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}

	tok, err := Sign(key, "sb-1", time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := Verify(tok, pub, "sb-1", time.Now()); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}

func TestVerifyRejects(t *testing.T) {
	key, pubB64, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pub, err := ParsePublicKey(pubB64)
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}
	other, _, _ := GenerateKey()
	now := time.Now()

	cases := []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"malformed", "only-two.parts"},
		{"wrong sub", mustSign(t, key, "sb-other", time.Hour)},
		{"expired", mustSign(t, key, "sb-1", -time.Minute)},
		{"bad signature", mustSign(t, other, "sb-1", time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Verify(tc.token, pub, "sb-1", now); err == nil {
				t.Fatalf("expected %q to be rejected", tc.name)
			}
		})
	}

	t.Run("issued in future", func(t *testing.T) {
		tok := mustSign(t, key, "sb-1", time.Hour)
		if err := Verify(tok, pub, "sb-1", time.Now().Add(-10*time.Minute)); err == nil {
			t.Fatal("expected future-iat token to be rejected")
		}
	})

	t.Run("alg none", func(t *testing.T) {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"sb-1","iat":1,"exp":9999999999}`))
		if err := Verify(h+"."+p+".", pub, "sb-1", now); err == nil {
			t.Fatal("expected alg=none to be rejected")
		}
	})
}

func TestSignClaims(t *testing.T) {
	key, _, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	before := time.Now()
	tok, err := Sign(key, "sb-1", time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	after := time.Now()

	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil {
		t.Fatalf("parse claims: %v", err)
	}

	if c.Sub != "sb-1" {
		t.Fatalf("sub=%q want sb-1", c.Sub)
	}
	if c.Exp-c.Iat != int64(time.Hour.Seconds()) {
		t.Fatalf("ttl=%ds want %ds", c.Exp-c.Iat, int64(time.Hour.Seconds()))
	}
	if before.Unix() > c.Iat || after.Unix() < c.Iat {
		t.Fatalf("iat=%d not within [%d,%d]", c.Iat, before.Unix(), after.Unix())
	}
}

func TestParsePublicKey(t *testing.T) {
	_, pubB64, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pub, err := ParsePublicKey(pubB64)
	if err != nil {
		t.Fatalf("parse valid key: %v", err)
	}
	if pub == nil {
		t.Fatal("nil public key")
	}

	if _, err := ParsePublicKey("not-valid-base64!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
	if _, err := ParsePublicKey(base64.StdEncoding.EncodeToString([]byte("garbage"))); err == nil {
		t.Fatal("expected error for invalid DER")
	}
}

func TestSignIncludesThumbprintKid(t *testing.T) {
	key, _, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tok, err := Sign(key, "sb-1", time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	parts := strings.Split(tok, ".")
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var h struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hb, &h); err != nil {
		t.Fatalf("header: %v", err)
	}
	if h.Alg != "RS256" || h.Typ != "JWT" {
		t.Fatalf("header = %+v", h)
	}
	if want := Thumbprint(&key.PublicKey); h.Kid != want {
		t.Fatalf("kid = %q, want %q", h.Kid, want)
	}
}

func TestJWK(t *testing.T) {
	key, _, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	k := JWK(&key.PublicKey)
	if k.Kty != "RSA" || k.Use != "sig" || k.Alg != "RS256" {
		t.Fatalf("jwk = %+v", k)
	}
	if want := Thumbprint(&key.PublicKey); k.Kid != want {
		t.Fatalf("kid = %q, want %q", k.Kid, want)
	}
	n, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		t.Fatalf("decode n: %v", err)
	}
	if string(n) != string(key.N.Bytes()) {
		t.Fatal("n does not match the key modulus")
	}
	e, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		t.Fatalf("decode e: %v", err)
	}
	exp := 0
	for _, b := range e {
		exp = exp<<8 | int(b)
	}
	if exp != key.E {
		t.Fatalf("e = %d, want %d", exp, key.E)
	}
	pub, err := ParseJWK(k)
	if err != nil {
		t.Fatalf("ParseJWK: %v", err)
	}
	if pub.N.Cmp(key.N) != 0 || pub.E != key.E {
		t.Fatal("ParseJWK did not round-trip the key")
	}
}

func TestThumbprintDiffersByKey(t *testing.T) {
	key1, _, _ := GenerateKey()
	key2, _, _ := GenerateKey()
	if Thumbprint(&key1.PublicKey) == Thumbprint(&key2.PublicKey) {
		t.Fatal("distinct keys produced the same thumbprint")
	}
}
