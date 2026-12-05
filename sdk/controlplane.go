package sdk

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json/v2"
	"errors"
	"net/http"
	"sync"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

type ControlPlane struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client

	mu  sync.Mutex
	key *rsa.PublicKey
}

func (s *ControlPlane) NewSandbox(ctx context.Context, req api.SandboxRequest) (*Sandbox, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.BaseURL+"/v1/sandboxes", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		httpReq.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpError(ctx, resp)
	}
	var out api.Sandbox
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return nil, err
	}
	return &Sandbox{Sandbox: out, HTTPClient: s.HTTPClient, ControlPlane: s}, nil
}

func (s *ControlPlane) NewSandboxToken(ctx context.Context, id api.SandboxID) (api.SandboxToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.BaseURL+"/v1/sandboxes/"+id.String()+"/token", nil)
	if err != nil {
		return api.SandboxToken{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return api.SandboxToken{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return api.SandboxToken{}, httpError(ctx, resp)
	}
	var out api.SandboxToken
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return api.SandboxToken{}, err
	}
	return out, nil
}

func (s *ControlPlane) JWKS(ctx context.Context) (api.JWKS, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/.well-known/jwks.json", nil)
	if err != nil {
		return api.JWKS{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return api.JWKS{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return api.JWKS{}, httpError(ctx, resp)
	}
	var out api.JWKS
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return api.JWKS{}, err
	}
	return out, nil
}

func (s *ControlPlane) PublicKey(ctx context.Context) (*rsa.PublicKey, error) {
	return s.publicKey(ctx, false)
}

func (s *ControlPlane) RefreshPublicKey(ctx context.Context) (*rsa.PublicKey, error) {
	return s.publicKey(ctx, true)
}

func (s *ControlPlane) publicKey(ctx context.Context, refresh bool) (*rsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.key != nil && !refresh {
		return s.key, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/.well-known/jwks.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpError(ctx, resp)
	}
	var set api.JWKS
	if err := json.UnmarshalRead(resp.Body, &set); err != nil {
		return nil, err
	}
	for _, k := range set.Keys {
		if k.Kty == "RSA" && (k.Use == "" || k.Use == "sig") {
			key, err := jwt.ParseJWK(k)
			if err != nil {
				return nil, err
			}
			s.key = key
			return key, nil
		}
	}
	return nil, errors.New("sdk: no RSA signing key in jwks")
}

func (s *ControlPlane) GetSandbox(ctx context.Context, id api.SandboxID) (*Sandbox, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/v1/sandboxes/"+id.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpError(ctx, resp)
	}
	var out api.Sandbox
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return nil, err
	}
	return &Sandbox{Sandbox: out, HTTPClient: s.HTTPClient, ControlPlane: s}, nil
}

func (s *ControlPlane) KeepAlive(ctx context.Context, id api.SandboxID) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.BaseURL+"/v1/sandboxes/"+id.String()+"/keepalive", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return httpError(ctx, resp)
	}
	return nil
}

func (s *ControlPlane) Delete(ctx context.Context, id api.SandboxID) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.BaseURL+"/v1/sandboxes/"+id.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return httpError(ctx, resp)
	}
	return nil
}

func (s *ControlPlane) ListSandboxes(ctx context.Context) ([]api.Sandbox, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/v1/sandboxes", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(api.APIKeyHeader, s.APIKey)
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpError(ctx, resp)
	}
	var out struct {
		Sandboxes []api.Sandbox `json:"sandboxes"`
	}
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return nil, err
	}
	return out.Sandboxes, nil
}
