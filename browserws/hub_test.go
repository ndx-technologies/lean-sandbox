package browserws

import (
	"context"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

func newTestHub(t *testing.T, verify TokenVerifier) (*Hub, *httptest.Server) {
	t.Helper()
	return newTestHubConfig(t, Config{
		AttachTimeout: 2 * time.Second,
		RegisterTTL:   10 * time.Second,
		PingInterval:  time.Second,
		ReadTimeout:   5 * time.Second,
	}, verify)
}

func newTestHubConfig(t *testing.T, config Config, verify TokenVerifier) (*Hub, *httptest.Server) {
	t.Helper()
	hub := NewHub(config, verify)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/browser/sandboxes/{id}/channel", hub.ServeChannel)
	mux.HandleFunc("POST /v1/browser/sandboxes/{id}/v1/run", hub.ServeRun)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return hub, srv
}

func allowAll(string, api.SandboxID) error { return nil }

func channelURL(srv *httptest.Server, id api.SandboxID) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/browser/sandboxes/" + id.String() + "/channel" + "?token=test"
}

func dialChannel(t *testing.T, srv *httptest.Server, id api.SandboxID) *websocket.Conn {
	t.Helper()
	return dialChannelOrigin(t, srv, id, "")
}

func dialChannelOrigin(t *testing.T, srv *httptest.Server, id api.SandboxID, origin string) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(channelURL(srv, id), header)
	if err != nil {
		if resp != nil {
			t.Fatalf("dial channel: %v (status %d)", err, resp.StatusCode)
		}
		t.Fatalf("dial channel: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func dialChannelStatus(t *testing.T, srv *httptest.Server, id api.SandboxID, origin string, want int) {
	t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(channelURL(srv, id), header)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatalf("dial with origin %q succeeded, want %d", origin, want)
	}
	if resp == nil || resp.StatusCode != want {
		t.Fatalf("origin %q: status %v, want %d", origin, resp, want)
	}
}

func TestHubSkipsBadFrame(t *testing.T) {
	hub, srv := newTestHub(t, allowAll)
	id := api.NewSandboxID()
	hub.Register(id)
	conn := dialChannel(t, srv, id)

	if err := conn.WriteMessage(websocket.TextMessage, []byte("{not json")); err != nil {
		t.Fatal(err)
	}

	type runResult struct {
		res *api.RunResponse
		err error
	}
	runs := make(chan runResult, 1)
	go func() {
		res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo after-bad-frame"})
		runs <- runResult{res: res, err: err}
	}()

	var ev api.BrowserEvent
	if err := conn.ReadJSON(&ev); err != nil {
		t.Fatalf("read run after bad frame: %v", err)
	}
	if err := conn.WriteJSON(api.BrowserResult{ID: ev.ID, RunResponse: api.RunResponse{Stdout: "ok\n"}}); err != nil {
		t.Fatalf("write result: %v", err)
	}

	got := <-runs
	if got.err != nil {
		t.Fatalf("run: %v", got.err)
	}
	if got.res.Stdout != "ok\n" {
		t.Fatalf("stdout = %q", got.res.Stdout)
	}
}

func TestHubChannelOrigin(t *testing.T) {
	t.Run("same origin by default", func(t *testing.T) {
		hub, srv := newTestHub(t, allowAll)
		id := api.NewSandboxID()
		hub.Register(id)
		dialChannelOrigin(t, srv, id, srv.URL)
	})

	t.Run("cross origin rejected by default", func(t *testing.T) {
		hub, srv := newTestHub(t, allowAll)
		id := api.NewSandboxID()
		hub.Register(id)
		dialChannelStatus(t, srv, id, "https://evil.example", http.StatusForbidden)
	})

	t.Run("allowed origin", func(t *testing.T) {
		hub, srv := newTestHubConfig(t, Config{
			AttachTimeout:  2 * time.Second,
			RegisterTTL:    10 * time.Second,
			PingInterval:   time.Second,
			ReadTimeout:    5 * time.Second,
			AllowedOrigins: []string{"https://app.example"},
		}, allowAll)
		id := api.NewSandboxID()
		hub.Register(id)
		dialChannelOrigin(t, srv, id, "https://app.example")
		dialChannelStatus(t, srv, id, "https://evil.example", http.StatusForbidden)
	})
}

func TestHubRelaysRun(t *testing.T) {
	hub, srv := newTestHub(t, allowAll)
	id := api.NewSandboxID()
	hub.Register(id)
	conn := dialChannel(t, srv, id)

	go func() {
		var ev api.BrowserEvent
		if err := conn.ReadJSON(&ev); err != nil {
			return
		}
		_ = conn.WriteJSON(api.BrowserResult{
			ID:          ev.ID,
			RunResponse: api.RunResponse{Stdout: "hi\n"},
		})
	}()

	res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo hi"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "hi\n" || res.ExitCode != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestHubRunWaitsForChannel(t *testing.T) {
	hub, srv := newTestHub(t, allowAll)
	id := api.NewSandboxID()
	hub.Register(id)

	type runResult struct {
		res *api.RunResponse
		err error
	}
	runs := make(chan runResult, 1)
	go func() {
		res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo late"})
		runs <- runResult{res: res, err: err}
	}()

	// The run started before the browser connected; the hub must wait for it.
	conn := dialChannel(t, srv, id)
	var ev api.BrowserEvent
	if err := conn.ReadJSON(&ev); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if err := conn.WriteJSON(api.BrowserResult{ID: ev.ID, RunResponse: api.RunResponse{Stdout: "late\n"}}); err != nil {
		t.Fatalf("write result: %v", err)
	}

	got := <-runs
	if got.err != nil {
		t.Fatalf("run: %v", got.err)
	}
	if got.res.Stdout != "late\n" {
		t.Fatalf("stdout = %q", got.res.Stdout)
	}
}

func TestHubRunAttachTimeout(t *testing.T) {
	hub := NewHub(Config{AttachTimeout: 50 * time.Millisecond}.WithDefaults(), allowAll)
	id := api.NewSandboxID()
	hub.Register(id)

	_, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo hi"})
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}
	var timeoutErr ErrAttachTimeout
	if !errors.As(err, &timeoutErr) || timeoutErr.Timeout != 50*time.Millisecond {
		t.Fatalf("err = %v, want ErrAttachTimeout{50ms}", err)
	}
}

func TestHubCancelSendsCancelFrame(t *testing.T) {
	hub, srv := newTestHub(t, allowAll)
	id := api.NewSandboxID()
	hub.Register(id)
	conn := dialChannel(t, srv, id)

	frames := make(chan api.BrowserEvent, 2)
	go func() {
		for {
			var ev api.BrowserEvent
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}
			frames <- ev
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := hub.Run(ctx, id, api.RunRequest{Command: "sleep 5"})
		errCh <- err
	}()

	run := <-frames
	if run.Type != api.BrowserEventRun || run.Command != "sleep 5" {
		t.Fatalf("first frame = %+v", run)
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("run err = %v, want context.Canceled", err)
	}

	select {
	case ev := <-frames:
		if ev.Type != api.BrowserEventCancel || ev.ID != run.ID {
			t.Fatalf("cancel frame = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no cancel frame")
	}
}

func TestHubCloseFailsPendingRun(t *testing.T) {
	hub, srv := newTestHub(t, allowAll)
	id := api.NewSandboxID()
	hub.Register(id)
	conn := dialChannel(t, srv, id)

	read := make(chan struct{})
	go func() {
		var ev api.BrowserEvent
		if err := conn.ReadJSON(&ev); err == nil {
			close(read)
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		_, err := hub.Run(t.Context(), id, api.RunRequest{Command: "sleep 5"})
		errCh <- err
	}()

	<-read
	if err := hub.Close(id); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := <-errCh; !errors.Is(err, ErrClosed) {
		t.Fatalf("run err = %v, want ErrClosed", err)
	}
	if hub.Has(id) {
		t.Fatal("closed session is still registered")
	}
}

func TestHubRejectsBadToken(t *testing.T) {
	reject := func(string, api.SandboxID) error { return errors.New("nope") }
	hub, srv := newTestHub(t, reject)
	id := api.NewSandboxID()
	hub.Register(id)

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/browser/sandboxes/" + id.String() + "/channel" + "?token=bad"
	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("dial with a bad token succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func TestControlPlaneVerifier(t *testing.T) {
	id := api.NewSandboxID()

	cached, _, err := jwt.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	rotated, _, err := jwt.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	keys := &fakeKeys{key: cached}
	verify := NewControlPlaneVerifier(keys)

	token, err := jwt.Sign(cached, id.String(), time.Minute)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := verify(token, id); err != nil {
		t.Fatalf("cached key: %v", err)
	}
	if keys.public != 1 || keys.refresh != 0 {
		t.Fatalf("public=%d refresh=%d, want 1 and 0", keys.public, keys.refresh)
	}

	// A restarted control plane signs with a new keypair; the verifier refetches once.
	keys.next = rotated
	fresh, err := jwt.Sign(rotated, id.String(), time.Minute)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := verify(fresh, id); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if keys.refresh != 1 {
		t.Fatalf("refresh=%d, want 1", keys.refresh)
	}

	if err := verify("garbage", id); err == nil {
		t.Fatal("want an error for a malformed token")
	}
}

type fakeKeys struct {
	key     *rsa.PrivateKey
	next    *rsa.PrivateKey
	public  int
	refresh int
}

func (k *fakeKeys) PublicKey(context.Context) (*rsa.PublicKey, error) {
	k.public++
	return &k.key.PublicKey, nil
}

func (k *fakeKeys) RefreshPublicKey(context.Context) (*rsa.PublicKey, error) {
	k.refresh++
	if k.next != nil {
		k.key = k.next
	}
	return &k.key.PublicKey, nil
}
