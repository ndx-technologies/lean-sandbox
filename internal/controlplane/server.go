package controlplane

import (
	"encoding/json/v2"
	"io"
	"net/http"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

type Server struct {
	cp     *ControlPlane
	apiKey string
}

func NewServer(cp *ControlPlane, apiKey string) *Server { return &Server{cp: cp, apiKey: apiKey} }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /v1/sandboxes", s.handleCreate)
	mux.HandleFunc("GET /v1/sandboxes/{id}", s.handleGet)
	mux.HandleFunc("POST /v1/sandboxes/{id}/token", s.handleMintToken)
	mux.HandleFunc("POST /v1/sandboxes/{id}/keepalive", s.handleKeepAlive)
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", s.handleDelete)
	mux.HandleFunc("GET /v1/sandboxes", s.handleList)

	root := http.NewServeMux()
	root.HandleFunc("GET /.well-known/jwks.json", s.handleJWKS)
	root.Handle("/", apiKeyMiddleware(s.apiKey, mux))
	return root
}

func (s *Server) handleJWKS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/jwk-set+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.MarshalWrite(w, api.JWKS{Keys: []api.JWK{jwt.JWK(&s.cp.signingKey.PublicKey)}})
}

func (s *Server) handleMintToken(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeCPErr(w, http.StatusBadRequest, "invalid sandbox id")
		return
	}
	writeCPJSON(w, http.StatusOK, api.SandboxToken{AccessToken: s.cp.mintJWT(id)})
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req api.SandboxRequest
	if err := json.UnmarshalRead(io.LimitReader(r.Body, 1<<20), &req); err != nil {
		writeCPErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	sb, err := s.cp.NewSandbox(r.Context(), req)
	if err != nil {
		writeCPErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeCPJSON(w, http.StatusOK, api.Sandbox{ID: sb.ID, Image: sb.Image, Status: "Running", Endpoint: sb.Endpoint, AccessToken: s.cp.mintJWT(sb.ID)})
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeCPErr(w, http.StatusBadRequest, "invalid sandbox id")
		return
	}
	sb, err := s.cp.GetSandbox(r.Context(), id)
	if err != nil {
		writeCPErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeCPJSON(w, http.StatusOK, api.Sandbox{ID: sb.ID, Image: sb.Image, Status: "Running", Endpoint: sb.Endpoint, AccessToken: s.cp.mintJWT(sb.ID)})
}

func (s *Server) handleKeepAlive(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeCPErr(w, http.StatusBadRequest, "invalid sandbox id")
		return
	}
	sb, err := s.cp.KeepAlive(r.Context(), id)
	if err != nil {
		writeCPErr(w, http.StatusGone, err.Error())
		return
	}
	writeCPJSON(w, http.StatusOK, api.Sandbox{ID: sb.ID, Image: sb.Image, Status: "Running", Endpoint: sb.Endpoint, AccessToken: s.cp.mintJWT(sb.ID)})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeCPErr(w, http.StatusBadRequest, "invalid sandbox id")
		return
	}
	if err := s.cp.DeleteSandbox(r.Context(), id); err != nil {
		writeCPErr(w, http.StatusNotFound, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	sbs := s.cp.ListSandboxes(r.Context())
	out := make([]api.Sandbox, 0, len(sbs))
	for _, sb := range sbs {
		out = append(out, api.Sandbox{ID: sb.ID, Image: sb.Image, Status: "Running", Endpoint: sb.Endpoint})
	}
	writeCPJSON(w, http.StatusOK, map[string]any{"sandboxes": out})
}

func writeCPJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.MarshalWrite(w, v)
}

func writeCPErr(w http.ResponseWriter, code int, msg string) {
	writeCPJSON(w, code, api.Error{Error: msg})
}

func apiKeyMiddleware(key string, next http.Handler) http.Handler {
	if key == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(api.APIKeyHeader) != key {
			writeCPErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}
