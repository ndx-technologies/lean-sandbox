package browserws

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ndx-technologies/go-ws-fanout"
	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/internal/jwt"
)

// newTestHub is one process: its own hub over the given broker. Several hubs sharing a broker are
// several processes sharing one Redis.
func newTestHub(t *testing.T, pubsub wsfanout.PubSub, verify TokenVerifier) (*Hub, *httptest.Server) {
	t.Helper()
	return newTestHubConfig(t, Config{
		AttachTimeout: 2 * time.Second,
		PingInterval:  time.Second,
		ReadTimeout:   5 * time.Second,
	}.WithDefaults(), pubsub, verify)
}

func newTestHubConfig(t *testing.T, config Config, pubsub wsfanout.PubSub, verify TokenVerifier) (*Hub, *httptest.Server) {
	t.Helper()
	hub := NewHub(config, verify, pubsub)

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

func dialChannel(t *testing.T, srv *httptest.Server, id api.SandboxID) *browser {
	t.Helper()
	return dialChannelOrigin(t, srv, id, "")
}

func dialChannelOrigin(t *testing.T, srv *httptest.Server, id api.SandboxID, origin string) *browser {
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
	b := &browser{conn: conn, frames: make(chan received, 16)}
	t.Cleanup(func() { _ = conn.Close() })
	b.serve(t)
	return b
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

type received struct {
	id     wsfanout.ID
	cancel bool
	event  api.RunRequest
}

// browser is a page: it answers the runs it receives, unless answer says to stay quiet.
type browser struct {
	conn   *websocket.Conn
	frames chan received

	mu     sync.Mutex
	answer func(api.RunRequest) (api.RunResponse, bool)
}

func (b *browser) reply(f func(api.RunRequest) (api.RunResponse, bool)) {
	b.mu.Lock()
	b.answer = f
	b.mu.Unlock()
}

func (b *browser) serve(t *testing.T) {
	t.Helper()
	go func() {
		for {
			_, data, err := b.conn.ReadMessage()
			if err != nil {
				close(b.frames)
				return
			}
			var wire wsfanout.Envelope
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Logf("browser: bad frame %s: %s", data, err)
				continue
			}
			if wire.Cancel {
				select {
				case b.frames <- received{id: wire.ID, cancel: true}:
				default:
				}
				continue
			}

			var event api.RunRequest
			if err := json.Unmarshal(wire.Request, &event); err != nil {
				t.Logf("browser: bad request %s: %s", data, err)
				continue
			}
			select {
			case b.frames <- received{id: wire.ID, event: event}:
			default:
			}

			b.mu.Lock()
			answer := b.answer
			b.mu.Unlock()
			if answer == nil {
				continue
			}
			res, ok := answer(event)
			if !ok {
				continue
			}
			payload, err := json.Marshal(res)
			if err != nil {
				t.Logf("browser: cannot marshal the answer: %s", err)
				continue
			}
			if err := b.conn.WriteJSON(wsfanout.Envelope{ID: wire.ID, Result: payload}); err != nil {
				t.Logf("browser: cannot write the answer: %s", err)
			}
		}
	}()
}

func (b *browser) next(t *testing.T) received {
	t.Helper()
	select {
	case frame, ok := <-b.frames:
		if !ok {
			t.Fatal("the channel is closed")
		}
		return frame
	case <-time.After(3 * time.Second):
		t.Fatal("no frame arrived")
		return received{}
	}
}

func echo(event api.RunRequest) (api.RunResponse, bool) {
	return api.RunResponse{Stdout: event.Command, ExitCode: 0}, true
}

func TestHubRelaysRun(t *testing.T) {
	hub, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
	id := api.NewSandboxID()
	page := dialChannel(t, srv, id)
	page.reply(echo)

	res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo hi"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "echo hi" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

// The browser is not connected yet when the run is issued: a control plane does that all the time
// between minting the token and the page loading.
func TestHubRunWaitsForChannel(t *testing.T) {
	hub, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
	id := api.NewSandboxID()

	go func() {
		time.Sleep(100 * time.Millisecond)
		page := dialChannel(t, srv, id)
		page.reply(echo)
	}()

	res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo late"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "echo late" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

func TestHubRunAttachTimeout(t *testing.T) {
	hub, _ := newTestHubConfig(t, Config{AttachTimeout: 50 * time.Millisecond}.WithDefaults(), wsfanout.NewMemoryPubSub(), allowAll)
	_, err := hub.Run(t.Context(), api.NewSandboxID(), api.RunRequest{Command: "echo hi"})
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}
	var timeoutErr ErrAttachTimeout
	if !errors.As(err, &timeoutErr) || timeoutErr.Timeout != 50*time.Millisecond {
		t.Fatalf("err = %v, want ErrAttachTimeout{50ms}", err)
	}
}

func TestHubSkipsBadFrame(t *testing.T) {
	hub, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
	id := api.NewSandboxID()

	page := dialChannel(t, srv, id)
	if err := page.conn.WriteMessage(websocket.TextMessage, []byte("not json")); err != nil {
		t.Fatalf("write: %v", err)
	}
	page.reply(echo)

	res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo after-bad-frame"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "echo after-bad-frame" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

func TestHubCancelSendsCancelFrame(t *testing.T) {
	hub, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
	id := api.NewSandboxID()

	page := dialChannel(t, srv, id)
	page.reply(func(api.RunRequest) (api.RunResponse, bool) {
		// A long command: the answer comes when the run is cancelled, not before.
		return api.RunResponse{}, false
	})

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	runErr := make(chan error, 1)
	go func() {
		_, err := hub.Run(ctx, id, api.RunRequest{Command: "sleep 5"})
		runErr <- err
	}()

	run := page.next(t)
	if run.event.Command != "sleep 5" {
		t.Fatalf("first frame = %+v, want the run", run)
	}

	cancelled := page.next(t)
	if !cancelled.cancel || cancelled.id != run.id {
		t.Fatalf("second frame = %+v, want a cancel of %d", cancelled, run.id)
	}
	if err := <-runErr; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run err = %v, want DeadlineExceeded", err)
	}
}

// Two processes, one sandbox: a run issued on one is answered by the socket on the other.
func TestHubRunReachesTheSocketOnAnotherProcess(t *testing.T) {
	pubsub := wsfanout.NewMemoryPubSub()
	here, _ := newTestHub(t, pubsub, allowAll)
	_, thereSrv := newTestHub(t, pubsub, allowAll)

	id := api.NewSandboxID()
	page := dialChannel(t, thereSrv, id)
	page.reply(echo)

	res, err := here.Run(t.Context(), id, api.RunRequest{Command: "echo elsewhere"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "echo elsewhere" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

// The page reloads and lands on another process: the runs keep working, from the process that
// asked and from the one that now holds the socket.
func TestHubRunAfterReconnectToAnotherProcess(t *testing.T) {
	pubsub := wsfanout.NewMemoryPubSub()
	first, firstSrv := newTestHub(t, pubsub, allowAll)
	second, secondSrv := newTestHub(t, pubsub, allowAll)

	id := api.NewSandboxID()
	firstPage := dialChannel(t, firstSrv, id)
	firstPage.reply(echo)
	if _, err := first.Run(t.Context(), id, api.RunRequest{Command: "echo first"}); err != nil {
		t.Fatalf("run on the first socket: %v", err)
	}

	_ = firstPage.conn.Close()
	waitForWatching(t, first, id, 0)

	secondPage := dialChannel(t, secondSrv, id)
	secondPage.reply(echo)

	for name, hub := range map[string]*Hub{"the same process": second, "another process": first} {
		res, err := hub.Run(t.Context(), id, api.RunRequest{Command: "echo reconnected"})
		if err != nil {
			t.Fatalf("%s: run: %v", name, err)
		}
		if res.Stdout != "echo reconnected" {
			t.Fatalf("%s: stdout = %q", name, res.Stdout)
		}
	}
}

// An old socket beside the new one: both receive the run, the first answer wins.
func TestHubTwoSocketsAnswerOnce(t *testing.T) {
	pubsub := wsfanout.NewMemoryPubSub()
	asking, _ := newTestHub(t, pubsub, allowAll)
	_, oneSrv := newTestHub(t, pubsub, allowAll)
	_, twoSrv := newTestHub(t, pubsub, allowAll)

	id := api.NewSandboxID()
	dialChannel(t, oneSrv, id).reply(echo)
	dialChannel(t, twoSrv, id).reply(echo)

	for range 3 {
		res, err := asking.Run(t.Context(), id, api.RunRequest{Command: "echo once"})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if res.Stdout != "echo once" {
			t.Fatalf("stdout = %q", res.Stdout)
		}
	}
}

func TestHubCloseDisconnectsTheSocket(t *testing.T) {
	pubsub := wsfanout.NewMemoryPubSub()
	here, _ := newTestHub(t, pubsub, allowAll)
	_, thereSrv := newTestHub(t, pubsub, allowAll)

	id := api.NewSandboxID()
	page := dialChannel(t, thereSrv, id)
	page.reply(echo)

	if err := here.Close(t.Context(), id); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case _, ok := <-page.frames:
		if ok {
			// A frame that was already in flight.
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the socket is still open")
	}

	if _, err := here.Run(t.Context(), id, api.RunRequest{Command: "echo gone"}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("run after close: %v, want ErrNotReady", err)
	}
}

func TestHubChannelOrigin(t *testing.T) {
	t.Run("same origin by default", func(t *testing.T) {
		_, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
		dialChannelOrigin(t, srv, api.NewSandboxID(), srv.URL)
	})

	t.Run("cross origin rejected by default", func(t *testing.T) {
		_, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), allowAll)
		dialChannelStatus(t, srv, api.NewSandboxID(), "http://elsewhere", http.StatusForbidden)
	})

	t.Run("allowed origin", func(t *testing.T) {
		_, srv := newTestHubConfig(t, Config{
			PingInterval:   time.Second,
			ReadTimeout:    5 * time.Second,
			AllowedOrigins: []string{"http://elsewhere"},
		}.WithDefaults(), wsfanout.NewMemoryPubSub(), allowAll)
		dialChannelOrigin(t, srv, api.NewSandboxID(), "http://elsewhere")
	})
}

func TestHubRejectsBadToken(t *testing.T) {
	reject := func(string, api.SandboxID) error { return errors.New("nope") }
	_, srv := newTestHub(t, wsfanout.NewMemoryPubSub(), reject)

	id := api.NewSandboxID()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/browser/sandboxes/" + id.String() + "/channel" + "?token=bad"
	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("dial with a bad token succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func waitForWatching(t *testing.T, hub *Hub, id api.SandboxID, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		n, err := hub.fanout.Watching(t.Context(), id)
		if err != nil {
			t.Fatalf("watching: %v", err)
		}
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("watching = %d, want %d", n, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSandboxIDOf(t *testing.T) {
	key, _, err := jwt.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %s", err)
	}
	id := api.NewSandboxID()

	token, err := jwt.Sign(key, id.String(), time.Minute)
	if err != nil {
		t.Fatalf("Sign: %s", err)
	}

	got, err := SandboxIDOf(token)
	if err != nil {
		t.Fatalf("SandboxIDOf: %s", err)
	}
	if got != id {
		t.Fatalf("id = %s, want %s", got, id)
	}

	for name, bad := range map[string]string{
		"empty":      "",
		"two parts":  "a.b",
		"bad base64": "a.!!!.c",
		"no subject": func() string {
			claims := base64.RawURLEncoding.EncodeToString([]byte(`{"iat":1,"exp":2}`))
			return "hdr." + claims + ".sig"
		}(),
	} {
		if _, err := SandboxIDOf(bad); err == nil {
			t.Fatalf("%s: no error", name)
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	config := (Config{}).WithDefaults()
	if config.Generator == 0 {
		t.Fatal("the defaults leave the generator unset")
	}
	if config.AttachPollInterval == 0 || config.KeysTimeout == 0 {
		t.Fatalf("the defaults leave timings unset: %+v", config)
	}
	if (Config{Generator: 5}).WithDefaults().Generator != 5 {
		t.Fatal("the defaults overwrite a generator that was set")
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
	verify := NewControlPlaneVerifier(keys, time.Second)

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
