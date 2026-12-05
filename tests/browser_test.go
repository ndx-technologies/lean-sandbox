package tests

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/browserws"
	"github.com/ndx-technologies/lean-sandbox/internal/controlplane"
	"github.com/ndx-technologies/lean-sandbox/sdk"
)

// The control plane only mints browser sandbox credentials and advertises its
// public key. The data plane is a relay mounted in this process, exactly as a
// data-plane host mounts it; the Bun process is the browser.
const testAPIKey = "test-api-key"

type bunClient struct {
	cmd  *exec.Cmd
	log  *syncBuffer
	wait chan error
}

func startBrowserSandbox(t *testing.T) (*sdk.Sandbox, *bunClient, *browserws.Hub) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping browser sandbox test")
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not installed: skipping browser sandbox test")
	}

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	dir := filepath.Join(filepath.Dir(file), "..", "browser")

	cp, err := controlplane.NewWithKube(controlplane.Config{Namespace: "test"}.WithDefaults(), fake.NewSimpleClientset())
	if err != nil {
		t.Fatal(err)
	}
	cpHTTP := newTestServer(t, controlplane.NewServer(cp, testAPIKey).Handler())
	cpClient := &sdk.ControlPlane{BaseURL: cpHTTP.URL, APIKey: testAPIKey, HTTPClient: cpHTTP.Client()}

	publicKey, err := cpClient.PublicKey(t.Context())
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	verify := browserws.NewVerifier(publicKey)

	hub := browserws.NewHub(browserws.Config{}.WithDefaults(), verify)
	dataMux := http.NewServeMux()
	dataMux.HandleFunc("GET /v1/browser/sandboxes/{id}/channel", hub.ServeChannel)
	dataMux.HandleFunc("POST /v1/browser/sandboxes/{id}/v1/run", hub.ServeRun)
	dataHTTP := newTestServer(t, dataMux)

	id := api.NewSandboxID()
	token, err := cpClient.NewSandboxToken(t.Context(), id)
	if err != nil {
		t.Fatalf("new sandbox token: %v", err)
	}
	hub.Register(id)

	sb := &sdk.Sandbox{
		Sandbox: api.Sandbox{
			ID:          id,
			Status:      "Running",
			Endpoint:    dataHTTP.URL + "/v1/browser/sandboxes/" + id.String(),
			AccessToken: token.AccessToken,
		},
		HTTPClient: dataHTTP.Client(),
	}

	channelURL := dataHTTP.URL + "/v1/browser/sandboxes/" + id.String() + "/channel"
	client := startBunClient(t, bun, dir, channelURL, token.AccessToken)
	t.Cleanup(func() { client.stop(t) })
	t.Cleanup(func() { _ = hub.Close(id) })
	return sb, client, hub
}

func startBunClient(t *testing.T, bun, dir, channelURL, accessToken string) *bunClient {
	t.Helper()

	cmd := exec.Command(bun, "run", "src/main.ts",
		"--channel-url", channelURL,
		"--access-token", accessToken,
		"--verbose",
	)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	log := &syncBuffer{}
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bun client: %v", err)
	}

	client := &bunClient{cmd: cmd, log: log, wait: make(chan error, 1)}
	go func() { client.wait <- cmd.Wait() }()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read client readiness: %v\nclient log:\n%s", err, log.String())
	}
	if strings.TrimSpace(line) != `{"status":"connected"}` {
		t.Fatalf("client readiness line = %q", line)
	}
	return client
}

func (c *bunClient) stop(t *testing.T) {
	t.Helper()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-c.wait:
		return
	case <-time.After(3 * time.Second):
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.wait:
	case <-time.After(10 * time.Second):
		t.Error("bun client did not exit after kill")
	}
}

func TestBrowserSandboxRun(t *testing.T) {
	sb, _, _ := startBrowserSandbox(t)
	ctx := t.Context()

	res, err := sb.Run(ctx, "echo hello")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "hello\n" {
		t.Fatalf("exit=%d stdout=%q", res.ExitCode, res.Stdout)
	}

	if _, err := sb.Run(ctx, "mkdir -p /tmp/work && cd /tmp/work && export GREETING=hi"); err != nil {
		t.Fatalf("setup run: %v", err)
	}
	res, err = sb.Run(ctx, "pwd; echo $GREETING")
	if err != nil {
		t.Fatalf("state run: %v", err)
	}
	if res.Stdout != "/tmp/work\nhi\n" {
		t.Errorf("env/cwd did not persist: stdout=%q", res.Stdout)
	}

	if _, err := sb.Run(ctx, "echo payload > note.txt"); err != nil {
		t.Fatalf("write run: %v", err)
	}
	res, err = sb.Run(ctx, "cat note.txt")
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if res.Stdout != "payload\n" {
		t.Errorf("filesystem did not persist: stdout=%q", res.Stdout)
	}

	res, err = sb.Run(ctx, "exit 7")
	if err != nil {
		t.Fatalf("exit run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("exit=%d want 7", res.ExitCode)
	}
}

func TestBrowserSandboxOutputCap(t *testing.T) {
	sb, _, _ := startBrowserSandbox(t)
	ctx := t.Context()

	res, err := sb.RunRequest(ctx, api.RunRequest{Command: "seq 1 1000", MaxStdOut: 64})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(res.Stdout, "exceeds max size") {
		t.Fatalf("stdout was not capped: %q", res.Stdout)
	}
	if res.StdoutPath == "" {
		t.Fatal("no spill path returned")
	}

	count, err := sb.Run(ctx, "wc -l < "+res.StdoutPath)
	if err != nil {
		t.Fatalf("read spill: %v", err)
	}
	if strings.TrimSpace(count.Stdout) != "1000" {
		t.Errorf("spill line count = %q, want 1000", count.Stdout)
	}
}

func TestBrowserSandboxTimeoutKeepsSession(t *testing.T) {
	sb, _, _ := startBrowserSandbox(t)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := sb.Run(ctx, "sleep 5"); err == nil {
		t.Fatal("run with expired deadline returned no error")
	}

	// The cancel must abort the browser-side command without poisoning the
	// session: callers keep using it after a timeout.
	res, err := sb.Run(t.Context(), "echo still-alive")
	if err != nil {
		t.Fatalf("run after timeout: %v", err)
	}
	if res.Stdout != "still-alive\n" {
		t.Errorf("stdout=%q", res.Stdout)
	}
}

func TestBrowserSandboxDeleteStopsClient(t *testing.T) {
	sb, _, hub := startBrowserSandbox(t)

	if _, err := sb.Run(t.Context(), "echo before-delete"); err != nil {
		t.Fatalf("run: %v", err)
	}

	if err := hub.Close(sb.Sandbox.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	_, err := sb.Run(t.Context(), "echo after-delete")
	var httpErr *sdk.ErrHTTP
	if !errors.As(err, &httpErr) {
		t.Fatalf("run after delete: err=%v, want HTTP error", err)
	}
	if httpErr.Status != 404 && httpErr.Status != 410 {
		t.Errorf("status=%d, want 404 or 410", httpErr.Status)
	}
}

// TestBrowserSandboxBothSides checks the browser executed the command, not
// just that a plausible response came back: the client logs each run.
func TestBrowserSandboxBothSides(t *testing.T) {
	sb, client, _ := startBrowserSandbox(t)

	res, err := sb.Run(t.Context(), "echo from-just-bash")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Stdout != "from-just-bash\n" {
		t.Fatalf("stdout=%q", res.Stdout)
	}

	waitFor(t, 5*time.Second, func() bool {
		return strings.Contains(client.log.String(), "exit=0")
	}, func() string { return "client log:\n" + client.log.String() })
}

func newTestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func waitFor(t *testing.T, timeout time.Duration, check func() bool, detail func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s\n%s", timeout, detail())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing client stderr
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
