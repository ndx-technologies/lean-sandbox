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
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

var (
	ErrNotFound = errors.New("browser sandbox not found")
	ErrAttached = errors.New("browser sandbox channel already attached")
	ErrClosed   = errors.New("browser sandbox channel closed")
	ErrNotReady = errors.New("browser sandbox channel not connected")
)

type ErrAttachTimeout struct{ Timeout time.Duration }

func (e ErrAttachTimeout) Error() string {
	return ErrNotReady.Error() + ": no channel after " + e.Timeout.String()
}

func (e ErrAttachTimeout) Unwrap() error { return ErrNotReady }

type Config struct {
	AttachTimeout  time.Duration `json:"attach_timeout"`
	RegisterTTL    time.Duration `json:"register_ttl"`
	PingInterval   time.Duration `json:"ping_interval"`
	ReadTimeout    time.Duration `json:"read_timeout"`
	AllowedOrigins []string      `json:"allowed_origins"`
}

func (c Config) Merge(other Config) Config {
	if other.AttachTimeout != 0 {
		c.AttachTimeout = other.AttachTimeout
	}
	if other.RegisterTTL != 0 {
		c.RegisterTTL = other.RegisterTTL
	}
	if other.PingInterval != 0 {
		c.PingInterval = other.PingInterval
	}
	if other.ReadTimeout != 0 {
		c.ReadTimeout = other.ReadTimeout
	}
	if len(other.AllowedOrigins) > 0 {
		c.AllowedOrigins = other.AllowedOrigins
	}
	return c
}

func (c Config) WithDefaults() Config {
	if c.AttachTimeout == 0 {
		c.AttachTimeout = 15 * time.Second
	}
	if c.RegisterTTL == 0 {
		c.RegisterTTL = time.Minute
	}
	if c.PingInterval == 0 {
		c.PingInterval = 30 * time.Second
	}
	if c.ReadTimeout == 0 {
		c.ReadTimeout = 90 * time.Second
	}
	return c
}

type TokenVerifier func(token string, id api.SandboxID) error

func NewVerifier(pub *rsa.PublicKey) TokenVerifier {
	return func(token string, id api.SandboxID) error {
		return jwt.Verify(token, pub, id.String(), time.Now())
	}
}

type Keys interface {
	PublicKey(ctx context.Context) (*rsa.PublicKey, error)
	RefreshPublicKey(ctx context.Context) (*rsa.PublicKey, error)
}

func NewControlPlaneVerifier(keys Keys) TokenVerifier {
	return func(token string, id api.SandboxID) error {
		ctx, cancel := context.WithTimeout(context.Background(), keysTimeout)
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

const keysTimeout = 5 * time.Second

type Hub struct {
	config   Config
	verify   TokenVerifier
	upgrader websocket.Upgrader

	mu       sync.Mutex
	sessions map[api.SandboxID]*session
}

func NewHub(config Config, verify TokenVerifier) *Hub {
	h := Hub{
		config:   config,
		verify:   verify,
		sessions: map[api.SandboxID]*session{},
	}
	h.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     h.checkOrigin,
	}
	return &h
}

func (h *Hub) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if len(h.config.AllowedOrigins) == 0 {
		u, err := url.Parse(origin)
		return err == nil && strings.EqualFold(u.Host, r.Host)
	}
	for _, allowed := range h.config.AllowedOrigins {
		if allowed == "*" || sameOrigin(allowed, origin) {
			return true
		}
	}
	return false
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

func (h *Hub) Register(id api.SandboxID) {
	s := &session{
		id:        id,
		createdAt: time.Now(),
		ready:     make(chan struct{}),
		done:      make(chan struct{}),
		pending:   map[api.BrowserRunID]chan outcome{},
	}
	h.mu.Lock()
	h.sessions[id] = s
	h.mu.Unlock()

	go h.expireUnattached(s)
}

func (h *Hub) expireUnattached(s *session) {
	timer := time.NewTimer(h.config.RegisterTTL)
	defer timer.Stop()
	select {
	case <-s.ready:
	case <-s.done:
	case <-timer.C:
		if s.expire() {
			h.remove(s)
		}
	}
}

func (h *Hub) Has(id api.SandboxID) bool { return h.lookup(id) != nil }

func (h *Hub) Attached(id api.SandboxID) bool {
	s := h.lookup(id)
	if s == nil {
		return false
	}
	return s.isAttached()
}

func (h *Hub) Close(id api.SandboxID) error {
	s := h.lookup(id)
	if s == nil {
		return ErrNotFound
	}
	h.remove(s)
	s.shutdown(ErrClosed)
	return nil
}

func (h *Hub) Run(ctx context.Context, id api.SandboxID, req api.RunRequest) (*api.RunResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := h.lookup(id)
	if s == nil {
		return nil, ErrNotFound
	}

	select {
	case <-s.ready:
	case <-s.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(h.config.AttachTimeout):
		return nil, ErrAttachTimeout{Timeout: h.config.AttachTimeout}
	}

	ch := make(chan outcome, 1)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if s.conn == nil {
		s.mu.Unlock()
		return nil, ErrNotReady
	}
	s.nextRunID++
	runID := s.nextRunID
	s.pending[runID] = ch
	s.mu.Unlock()

	var timeoutMS int64
	if deadline, ok := ctx.Deadline(); ok {
		timeoutMS = max(time.Until(deadline).Milliseconds(), 1)
	}
	ev := api.BrowserEvent{
		Type:       api.BrowserEventRun,
		ID:         runID,
		RunRequest: req,
		TimeoutMS:  timeoutMS,
	}
	if err := s.send(ev); err != nil {
		s.dropPending(runID)
		return nil, err
	}

	select {
	case o := <-ch:
		if o.err != nil {
			return nil, o.err
		}
		res := o.res.RunResponse
		return &res, nil
	case <-ctx.Done():
		s.dropPending(runID)
		_ = s.send(api.BrowserEvent{Type: api.BrowserEventCancel, ID: runID})
		return nil, ctx.Err()
	case <-s.done:
		s.dropPending(runID)
		return nil, ErrClosed
	}
}

// ServeChannel upgrades the request to a WebSocket and serves the browser
// until it disconnects. The token is read from the "token" query parameter
// because browsers cannot set headers on a WebSocket handshake.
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

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	s, err := h.attach(id, conn)
	if err != nil {
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, err.Error()),
			time.Now().Add(time.Second))
		_ = conn.Close()
		return
	}
	defer func() {
		h.remove(s)
		s.shutdown(ErrClosed)
	}()

	stopPing := make(chan struct{})
	defer close(stopPing)
	go s.pingLoop(h.config.PingInterval, stopPing)

	ctx := r.Context()

	conn.SetReadLimit(16 << 20)
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(h.config.ReadTimeout)) })
	for {
		if err := conn.SetReadDeadline(time.Now().Add(h.config.ReadTimeout)); err != nil {
			return
		}
		_, reader, err := conn.NextReader()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				slog.ErrorContext(ctx, "browser sandbox channel ended", "sandbox_id", id, "error", err)
			}
			return
		}
		var res api.BrowserResult
		if err := json.UnmarshalRead(reader, &res); err != nil {
			slog.ErrorContext(ctx, "browser sandbox: bad frame", "sandbox_id", id, "error", err)
			continue
		}
		s.deliver(res)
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
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, api.Error{Error: err.Error()})
	case errors.Is(err, ErrNotReady):
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: err.Error()})
	case errors.Is(err, ErrClosed):
		writeJSON(w, http.StatusGone, api.Error{Error: err.Error()})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, api.Error{Error: "command timed out"})
	case errors.Is(err, context.Canceled):
		writeJSON(w, http.StatusRequestTimeout, api.Error{Error: "request canceled"})
	default:
		writeJSON(w, http.StatusBadGateway, api.Error{Error: err.Error()})
	}
}

func (h *Hub) lookup(id api.SandboxID) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (h *Hub) remove(s *session) {
	h.mu.Lock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
	h.mu.Unlock()
}

func (h *Hub) attach(id api.SandboxID, conn *websocket.Conn) (*session, error) {
	s := h.lookup(id)
	if s == nil {
		return nil, ErrNotFound
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if s.conn != nil {
		s.mu.Unlock()
		return nil, ErrAttached
	}
	s.conn = conn
	s.mu.Unlock()
	close(s.ready) // guarded by the conn == nil check above
	return s, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.MarshalWrite(w, v); err != nil {
		slog.Error("browser sandbox: write response", "error", err)
	}
}

type outcome struct {
	res api.BrowserResult
	err error
}

type session struct {
	id        api.SandboxID
	createdAt time.Time

	ready chan struct{} // closed when the channel attaches
	done  chan struct{} // closed when the session ends

	mu        sync.Mutex
	conn      *websocket.Conn
	writeMu   sync.Mutex // serializes frames: a WebSocket allows one writer
	pending   map[api.BrowserRunID]chan outcome
	nextRunID api.BrowserRunID
	closed    bool
}

func (s *session) isAttached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil && !s.closed
}

func (s *session) expire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil || s.closed {
		return false
	}
	s.closed = true
	close(s.done)
	return true
}

func (s *session) send(ev api.BrowserEvent) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	conn, closed := s.conn, s.closed
	s.mu.Unlock()
	if closed || conn == nil {
		return ErrNotReady
	}
	if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, data)
}

func (s *session) deliver(res api.BrowserResult) {
	s.mu.Lock()
	ch := s.pending[res.ID]
	delete(s.pending, res.ID)
	s.mu.Unlock()
	if ch != nil {
		ch <- outcome{res: res}
	}
}

func (s *session) dropPending(runID api.BrowserRunID) {
	s.mu.Lock()
	delete(s.pending, runID)
	s.mu.Unlock()
}

func (s *session) shutdown(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	conn := s.conn
	pending := s.pending
	s.pending = map[api.BrowserRunID]chan outcome{}
	s.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	for _, ch := range pending {
		ch <- outcome{err: err}
	}
}

func (s *session) pingLoop(every time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-s.done:
			return
		case <-ticker.C:
			s.mu.Lock()
			conn := s.conn
			s.mu.Unlock()
			if conn == nil {
				return
			}
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
				return
			}
		}
	}
}
