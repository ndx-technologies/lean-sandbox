package browserws

import (
	"context"
	"crypto/rsa"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	wsfanout "github.com/ndx-technologies/go-ws-fanout"
	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

var ErrNotReady = errors.New("browser sandbox channel not connected")

type ErrAttachTimeout struct{ Timeout time.Duration }

func (e ErrAttachTimeout) Error() string {
	return ErrNotReady.Error() + ": no channel after " + e.Timeout.String()
}

func (e ErrAttachTimeout) Unwrap() error { return ErrNotReady }

type Config struct {
	Channel            string        `json:"channel"`
	Generator          uint16        `json:"generator"`
	AttachTimeout      time.Duration `json:"attach_timeout"`
	AttachPollInterval time.Duration `json:"attach_poll_interval"`
	KeysTimeout        time.Duration `json:"keys_timeout"`
	PingInterval       time.Duration `json:"ping_interval"`
	ReadTimeout        time.Duration `json:"read_timeout"`
	WriteTimeout       time.Duration `json:"write_timeout"`
	ReadLimit          int64         `json:"read_limit"`
	AllowedOrigins     []string      `json:"allowed_origins"`
}

func (c Config) Merge(other Config) Config {
	if other.Channel != "" {
		c.Channel = other.Channel
	}
	if other.Generator != 0 {
		c.Generator = other.Generator
	}
	if other.AttachTimeout != 0 {
		c.AttachTimeout = other.AttachTimeout
	}
	if other.AttachPollInterval != 0 {
		c.AttachPollInterval = other.AttachPollInterval
	}
	if other.KeysTimeout != 0 {
		c.KeysTimeout = other.KeysTimeout
	}
	if other.PingInterval != 0 {
		c.PingInterval = other.PingInterval
	}
	if other.ReadTimeout != 0 {
		c.ReadTimeout = other.ReadTimeout
	}
	if other.WriteTimeout != 0 {
		c.WriteTimeout = other.WriteTimeout
	}
	if other.ReadLimit != 0 {
		c.ReadLimit = other.ReadLimit
	}
	if len(other.AllowedOrigins) > 0 {
		c.AllowedOrigins = other.AllowedOrigins
	}
	return c
}

func (c Config) WithDefaults() Config {
	if c.Channel == "" {
		c.Channel = "browser"
	}
	if c.AttachTimeout == 0 {
		c.AttachTimeout = 15 * time.Second
	}
	if c.AttachPollInterval == 0 {
		c.AttachPollInterval = 10 * time.Millisecond
	}
	if c.KeysTimeout == 0 {
		c.KeysTimeout = 5 * time.Second
	}
	if c.PingInterval == 0 {
		c.PingInterval = 30 * time.Second
	}
	if c.ReadTimeout == 0 {
		c.ReadTimeout = 90 * time.Second
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = 10 * time.Second
	}
	if c.ReadLimit == 0 {
		c.ReadLimit = 16 << 20
	}
	if c.Generator == 0 {
		c.Generator = wsfanout.DefaultGenerator()
	}
	return c
}

type TokenVerifier func(token string, id api.SandboxID) error

// SandboxIDOf reads the sandbox id from token. Never trust the answer until Verify passes.
func SandboxIDOf(token string) (api.SandboxID, error) {
	subject, err := jwt.Subject(token)
	if err != nil {
		return api.SandboxID{}, err
	}
	return api.SandboxIDFromString(subject)
}

func NewVerifier(pub *rsa.PublicKey) TokenVerifier {
	return func(token string, id api.SandboxID) error {
		return jwt.Verify(token, pub, id.String(), time.Now())
	}
}

type Keys interface {
	PublicKey(ctx context.Context) (*rsa.PublicKey, error)
	RefreshPublicKey(ctx context.Context) (*rsa.PublicKey, error)
}

func NewControlPlaneVerifier(keys Keys, timeout time.Duration) TokenVerifier {
	return func(token string, id api.SandboxID) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		if pub, err := keys.PublicKey(ctx); err == nil {
			if err := jwt.Verify(token, pub, id.String(), time.Now()); err == nil {
				return nil
			}
		}

		pub, err := keys.RefreshPublicKey(ctx)
		if err != nil {
			return err
		}
		return jwt.Verify(token, pub, id.String(), time.Now())
	}
}

type Hub struct {
	config Config
	verify TokenVerifier
	fanout *wsfanout.Hub[api.SandboxID, api.RunRequest, api.RunResponse]
}

func NewHub(config Config, verify TokenVerifier, pubsub wsfanout.PubSub) *Hub {
	return &Hub{
		config: config,
		verify: verify,
		fanout: wsfanout.New[api.SandboxID, api.RunRequest, api.RunResponse](wsfanout.Config{
			Channel:      config.Channel,
			Generator:    config.Generator,
			PingInterval: config.PingInterval,
			ReadTimeout:  config.ReadTimeout,
			WriteTimeout: config.WriteTimeout,
			ReadLimit:    config.ReadLimit,
			CheckOrigin:  checkOrigin(config.AllowedOrigins),
		}, pubsub),
	}
}

func checkOrigin(allowedOrigins []string) func(r *http.Request) bool {
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		if len(allowedOrigins) == 0 {
			u, err := url.Parse(origin)
			return err == nil && strings.EqualFold(u.Host, r.Host)
		}
		for _, allowed := range allowedOrigins {
			if allowed == "*" || sameOrigin(allowed, origin) {
				return true
			}
		}
		return false
	}
}

func sameOrigin(a, b string) bool {
	au, err := url.Parse(a)
	if err != nil {
		return false
	}
	bu, err := url.Parse(b)
	if err != nil {
		return false
	}
	return strings.EqualFold(au.Scheme, bu.Scheme) && strings.EqualFold(au.Host, bu.Host)
}

func (h *Hub) Run(ctx context.Context, id api.SandboxID, req api.RunRequest) (*api.RunResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := h.wait(ctx, id); err != nil {
		return nil, err
	}

	var timeoutMS int64
	if deadline, ok := ctx.Deadline(); ok {
		timeoutMS = max(time.Until(deadline).Milliseconds(), 1)
	}
	req.TimeoutMS = timeoutMS

	type answer struct {
		res api.RunResponse
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		res, err := h.fanout.Request(ctx, id, req)
		answered <- answer{res: res, err: err}
	}()

	select {
	case a := <-answered:
		if a.err != nil {
			return nil, a.err
		}
		return &a.res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *Hub) wait(ctx context.Context, id api.SandboxID) error {
	deadline := time.Now().Add(h.config.AttachTimeout)
	for {
		n, err := h.fanout.Watching(ctx, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrAttachTimeout{Timeout: h.config.AttachTimeout}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(h.config.AttachPollInterval):
		}
	}
}

func (h *Hub) Attached(id api.SandboxID) bool { return h.fanout.Attached(id) }

func (h *Hub) Close(ctx context.Context, id api.SandboxID) error {
	return h.fanout.Close(ctx, id)
}

func (h *Hub) ServeChannel(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid sandbox id"})
		return
	}
	if err := h.verify(r.URL.Query().Get("token"), id); err != nil {
		writeJSON(w, http.StatusUnauthorized, api.Error{Error: "unauthorized"})
		return
	}

	if err := h.fanout.Serve(w, r, id); err != nil {
		if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
			slog.InfoContext(r.Context(), "browser sandbox channel closed", "sandbox_id", id)
			return
		}
		slog.ErrorContext(r.Context(), "browser sandbox channel ended", "sandbox_id", id, "error", err)
	}
}

func (h *Hub) ServeRun(w http.ResponseWriter, r *http.Request) {
	id, err := api.SandboxIDFromString(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid sandbox id"})
		return
	}
	if err := h.verify(r.Header.Get(api.AccessTokenHeader), id); err != nil {
		writeJSON(w, http.StatusUnauthorized, api.Error{Error: "unauthorized"})
		return
	}

	var req api.RunRequest
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 1<<20), &req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid json: " + err.Error()})
		return
	}

	res, err := h.Run(r.Context(), id, req)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, res)
	case errors.Is(err, ErrNotReady):
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: err.Error()})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, api.Error{Error: "command timed out"})
	case errors.Is(err, context.Canceled):
		writeJSON(w, http.StatusRequestTimeout, api.Error{Error: "request canceled"})
	default:
		writeJSON(w, http.StatusBadGateway, api.Error{Error: err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.MarshalWrite(w, v); err != nil {
		slog.Error("browser sandbox: write response", "error", err)
	}
}
