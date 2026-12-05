package tests

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	wsfanout "github.com/ndx-technologies/go-ws-fanout"
	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/browserws"
	"github.com/redis/go-redis/v9"
)

// The relay over real Redis without a browser in the picture: a Go socket plays the page.
func TestHubOverRedis(t *testing.T) {
	cfg := testRedis(t).Options()

	allowAll := func(string, api.SandboxID) error { return nil }
	newPod := func() (*browserws.Hub, *httptest.Server) {
		pubsub := wsfanout.NewRedisPubSub(redis.NewClient(cfg))
		hub := browserws.NewHub(browserws.Config{AttachTimeout: 5 * time.Second}.WithDefaults(), allowAll, pubsub)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/browser/sandboxes/{id}/channel", hub.ServeChannel)
		mux.HandleFunc("POST /v1/browser/sandboxes/{id}/v1/run", hub.ServeRun)
		return hub, newTestServer(t, mux)
	}

	asking, _ := newPod()
	_, holdingSrv := newPod()

	id := api.NewSandboxID()
	conn, resp, err := websocket.DefaultDialer.Dial(
		"ws"+strings.TrimPrefix(holdingSrv.URL, "http")+"/v1/browser/sandboxes/"+id.String()+"/channel?token=t", nil)
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, resp)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		for {
			var wire wsfanout.Envelope
			if err := conn.ReadJSON(&wire); err != nil {
				return
			}
			var event api.RunRequest
			if err := json.Unmarshal(wire.Request, &event); err != nil {
				return
			}
			answer, err := json.Marshal(api.RunResponse{Stdout: event.Command, ExitCode: 0})
			if err != nil {
				return
			}
			_ = conn.WriteJSON(wsfanout.Envelope{ID: wire.ID, Result: answer})
		}
	}()

	res, err := asking.Run(t.Context(), id, api.RunRequest{Command: "echo over-redis"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "echo over-redis" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}
