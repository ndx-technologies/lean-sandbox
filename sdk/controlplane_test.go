package sdk

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

func TestPublicKeyCached(t *testing.T) {
	key, _, err := jwt.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/jwks.json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/jwk-set+json")
		if err := json.MarshalWrite(w, api.JWKS{Keys: []api.JWK{jwt.JWK(&key.PublicKey)}}); err != nil {
			t.Errorf("write jwks: %s", err)
		}
	}))
	defer srv.Close()

	cp := &ControlPlane{BaseURL: srv.URL, HTTPClient: srv.Client()}
	ctx := t.Context()

	pub, err := cp.PublicKey(ctx)
	if err != nil {
		t.Fatalf("PublicKey: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	again, err := cp.PublicKey(ctx)
	if err != nil {
		t.Fatalf("cached PublicKey: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d after a second call, want the cached key", hits.Load())
	}
	if !again.Equal(pub) {
		t.Fatal("cached key differs")
	}

	if _, err := cp.RefreshPublicKey(ctx); err != nil {
		t.Fatalf("RefreshPublicKey: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want a refetch", hits.Load())
	}
}
