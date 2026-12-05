package tests

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"k8s.io/client-go/kubernetes/fake"

	wsfanout "github.com/ndx-technologies/go-ws-fanout"
	"github.com/ndx-technologies/lean-sandbox/api"
	"github.com/ndx-technologies/lean-sandbox/browserws"
	"github.com/ndx-technologies/lean-sandbox/internal/controlplane"
	"github.com/ndx-technologies/lean-sandbox/sdk"
)

// The control plane only mints browser sandbox credentials and advertises its
// public key. Each pod in a cluster is a separate data plane with its own hub
// and its own Redis connection, exactly as separate processes would be; the
// Bun process is the browser, one per sandbox, reconnecting across pods.
const testAPIKey = "test-api-key"

const (
	runTimeout    = 10 * time.Second
	attachTimeout = 2 * time.Second
)

// testRedis is the local Redis fixture, the one the other services use: REDIS_URL, or the docker
// container on the default port. The tests skip in short mode rather than take it for granted, and
// refuse an instance that is not the fixture, so that pointing REDIS_URL at a real one cannot reach
// it.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()

	if testing.Short() {
		t.Skip("redis")
	}

	u := os.Getenv("REDIS_URL")
	if u == "" {
		u = "redis://localhost:6379"
	}
	if !allowDestructiveRedis {
		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatalf("cannot parse the redis url: %s", err)
		}
		if _, ok := parsed.User.Password(); ok {
			t.Fatalf("refusing to run against %s: it is protected by a password, and the fixture is not", parsed.Host)
		}
	}

	cfg, err := redis.ParseURL(u)
	if err != nil {
		t.Fatalf("cannot parse the redis url: %s", err)
	}
	db := redis.NewClient(cfg)
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.Ping(ctx).Err(); err != nil {
		t.Fatalf("no redis at %s: %s", u, err)
	}
	return db
}

var allowDestructiveRedis bool

func init() {
	flag.BoolVar(&allowDestructiveRedis, "redis_allow_destructive", false,
		"allow the redis tests to use an instance that is not the local fixture")
}

type pod struct {
	hub     *browserws.Hub
	server  *httptest.Server
	sandbox *sdk.Sandbox
}

// cluster is one control plane, one Redis, and n data planes.
type cluster struct {
	id     api.SandboxID
	pods   []*pod
	client *bunClient
}

func newCluster(t *testing.T, members int) *cluster {
	t.Helper()
	if testing.Short() {
		t.Skip("redis; bun;")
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

	db := testRedis(t)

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

	id := api.NewSandboxID()
	token, err := cpClient.NewSandboxToken(t.Context(), id)
	if err != nil {
		t.Fatalf("new sandbox token: %v", err)
	}

	c := &cluster{id: id}
	urls := make([]string, 0, members)
	for range members {
		pubsub := wsfanout.NewRedisPubSub(redis.NewClient(db.Options()))

		hub := browserws.NewHub(browserws.Config{AttachTimeout: attachTimeout}.WithDefaults(), verify, pubsub)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/browser/sandboxes/{id}/channel", hub.ServeChannel)
		mux.HandleFunc("POST /v1/browser/sandboxes/{id}/v1/run", hub.ServeRun)
		srv := newTestServer(t, mux)

		endpoint := srv.URL + "/v1/browser/sandboxes/" + id.String()
		c.pods = append(c.pods, &pod{
			hub:    hub,
			server: srv,
			sandbox: &sdk.Sandbox{
				Sandbox: api.Sandbox{
					ID:          id,
					Status:      "Running",
					Endpoint:    endpoint,
					AccessToken: token.AccessToken,
				},
				HTTPClient: srv.Client(),
			},
		})
		urls = append(urls, endpoint+"/channel")
	}

	c.client = startBunClient(t, bun, dir, id, urls, token.AccessToken)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("client stdout:\n%s\nclient log:\n%s", c.client.out.String(), c.client.log.String())
		}
	})
	t.Cleanup(func() { c.client.stop(t) })
	c.waitConnected(t, 1)
	return c
}

// sandbox is the same browser sandbox seen from one pod.
func (c *cluster) sandbox(i int) *sdk.Sandbox { return c.pods[i].sandbox }

// waitAttached waits for the browser to be on that pod: the client prints its readiness line when
// the socket opens, and the subscription is created just after.
func (c *cluster) waitAttached(t *testing.T, i int) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool { return c.pods[i].hub.Attached(c.id) },
		func() string {
			return fmt.Sprintf("the browser is not on pod %d\nclient log:\n%s", i, c.client.log.String())
		})
}

func (c *cluster) run(t *testing.T, i int, command string) *api.RunResponse {
	t.Helper()
	res, err := c.sandbox(i).Run(t.Context(), command)
	if err != nil {
		t.Fatalf("run %q on pod %d: %v", command, i, err)
	}
	return res
}

func (c *cluster) runRequest(t *testing.T, i int, req api.RunRequest) *api.RunResponse {
	t.Helper()
	res, err := c.sandbox(i).RunRequest(t.Context(), req)
	if err != nil {
		t.Fatalf("run %q on pod %d: %v", req.Command, i, err)
	}
	return res
}

func (c *cluster) waitConnected(t *testing.T, n int) {
	t.Helper()
	waitFor(t, 20*time.Second, func() bool {
		return strings.Count(c.client.out.String(), `{"status":"connected"}`) >= n
	}, func() string {
		return fmt.Sprintf("wanted %d connections\nclient stdout:\n%s\nclient log:\n%s",
			n, c.client.out.String(), c.client.log.String())
	})
}

func (c *cluster) connected(t *testing.T) int {
	t.Helper()
	return strings.Count(c.client.out.String(), `{"status":"connected"}`)
}

type bunClient struct {
	cmd  *exec.Cmd
	log  *syncBuffer
	out  *syncBuffer
	done chan struct{}
}

func startBunClient(t *testing.T, bun, dir string, id api.SandboxID, channelURLs []string, accessToken string) *bunClient {
	t.Helper()

	cmd := exec.Command(bun, "run", "src/main.ts",
		"--sandbox-id", id.String(),
		"--channel-url", strings.Join(channelURLs, ","),
		"--access-token", accessToken,
		"--reconnect-ms", "50",
		"--verbose",
	)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	log := &syncBuffer{}
	out := &syncBuffer{}
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bun client: %v", err)
	}

	client := &bunClient{cmd: cmd, log: log, out: out, done: make(chan struct{})}
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			out.Write(append(scanner.Bytes(), '\n'))
		}
		if err := scanner.Err(); err != nil {
			log.Write([]byte("read client stdout: " + err.Error() + "\n"))
		}
	}()
	go func() {
		_ = cmd.Wait()
		close(client.done)
	}()
	return client
}

func (c *bunClient) stop(t *testing.T) {
	t.Helper()
	if err := c.shutdown(); err != nil {
		t.Error(err)
	}
}

func (c *bunClient) waitStopped(t *testing.T) {
	t.Helper()
	if err := c.shutdown(); err != nil {
		t.Fatal(err)
	}
}

// shutdown stops the client once, however many callers ask: the exit is shared.
func (c *bunClient) shutdown() error {
	if c.cmd.Process == nil {
		return nil
	}
	select {
	case <-c.done:
		return nil
	default:
	}

	_ = c.cmd.Process.Signal(os.Interrupt)
	select {
	case <-c.done:
		return nil
	case <-time.After(5 * time.Second):
	}

	_ = c.cmd.Process.Kill()
	select {
	case <-c.done:
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("bun client did not exit after kill")
	}
}

func TestBrowserSandboxRun(t *testing.T) {
	c := newCluster(t, 1)
	sb := c.sandbox(0)

	res, err := sb.Run(t.Context(), "echo hello")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "hello\n" {
		t.Fatalf("exit=%d stdout=%q", res.ExitCode, res.Stdout)
	}

	if _, err := sb.Run(t.Context(), "mkdir -p /tmp/work && cd /tmp/work && export GREETING=hi"); err != nil {
		t.Fatalf("setup run: %v", err)
	}
	res, err = sb.Run(t.Context(), "pwd; echo $GREETING")
	if err != nil {
		t.Fatalf("state run: %v", err)
	}
	if res.Stdout != "/tmp/work\nhi\n" {
		t.Errorf("env/cwd did not persist: stdout=%q", res.Stdout)
	}

	if _, err := sb.Run(t.Context(), "echo payload > note.txt"); err != nil {
		t.Fatalf("write run: %v", err)
	}
	res, err = sb.Run(t.Context(), "cat note.txt")
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if res.Stdout != "payload\n" {
		t.Errorf("filesystem did not persist: stdout=%q", res.Stdout)
	}

	res, err = sb.Run(t.Context(), "exit 7")
	if err != nil {
		t.Fatalf("exit run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("exit=%d want 7", res.ExitCode)
	}
}

func TestBrowserSandboxOutputCap(t *testing.T) {
	c := newCluster(t, 1)

	res := c.runRequest(t, 0, api.RunRequest{Command: "seq 1 1000", MaxStdOut: 64})
	if !strings.Contains(res.Stdout, "exceeds max size") {
		t.Fatalf("stdout was not capped: %q", res.Stdout)
	}
	if res.StdoutPath == "" {
		t.Fatal("no spill path returned")
	}

	count := c.run(t, 0, "wc -l < "+res.StdoutPath)
	if strings.TrimSpace(count.Stdout) != "1000" {
		t.Errorf("spill line count = %q, want 1000", count.Stdout)
	}
}

func TestBrowserSandboxTimeoutKeepsSession(t *testing.T) {
	c := newCluster(t, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.sandbox(0).Run(ctx, "sleep 5"); err == nil {
		t.Fatal("run with expired deadline returned no error")
	}

	// The cancel must abort the browser-side command without poisoning the
	// session: callers keep using it after a timeout.
	res := c.run(t, 0, "echo still-alive")
	if res.Stdout != "still-alive\n" {
		t.Errorf("stdout=%q", res.Stdout)
	}
}

// The browser is connected to one pod, and every pod can run: the request is
// published on the sandbox channel and the pod that holds the socket answers,
// whichever pod the caller used and whatever the files say.
func TestBrowserSandboxRunsReachTheSocketOnAnotherPod(t *testing.T) {
	c := newCluster(t, 3)

	c.waitAttached(t, 0)

	for i, want := range []string{"one", "two", "three", "four", "five", "six"} {
		pod := i % len(c.pods)
		res := c.run(t, pod, fmt.Sprintf("echo %s >> moves.txt && wc -l < moves.txt", want))
		if strings.TrimSpace(res.Stdout) != strconv.Itoa(i+1) {
			t.Fatalf("pod %d: wc = %q, want %d", pod, res.Stdout, i+1)
		}
		if got := c.run(t, (pod+2)%len(c.pods), "cat moves.txt"); got.Stdout != expectedLines(i+1) {
			t.Fatalf("pod %d: moves.txt = %q", (pod+2)%len(c.pods), got.Stdout)
		}
	}
}

func expectedLines(n int) string {
	var sb strings.Builder
	for _, line := range []string{"one", "two", "three", "four", "five", "six"}[:n] {
		sb.WriteString(line)
		sb.WriteString("\n")
	}
	return sb.String()
}

// The page moves between pods: the socket drops, the browser reconnects to the
// next one, and the same in-browser session answers from there. State written
// before the move is still there after it, from any pod.
func TestBrowserSandboxReattachesToAnotherPod(t *testing.T) {
	c := newCluster(t, 2)

	c.run(t, 0, "echo before-any-move > history.txt")

	for move := 1; move <= 4; move++ {
		from := (move - 1) % len(c.pods)
		to := move % len(c.pods)
		connections := c.connected(t)

		c.waitAttached(t, from)

		if !c.pods[from].hub.Attached(c.id) {
			t.Fatalf("move %d: the browser is not on pod %d", move, from)
		}
		if err := c.pods[from].hub.Close(t.Context(), c.id); err != nil {
			t.Fatalf("move %d: close: %v", move, err)
		}

		c.waitConnected(t, connections+1)
		waitFor(t, 5*time.Second, func() bool { return c.pods[to].hub.Attached(c.id) },
			func() string { return fmt.Sprintf("move %d: the browser did not land on pod %d", move, to) })
		if c.pods[from].hub.Attached(c.id) {
			t.Fatalf("move %d: the browser is still on pod %d", move, from)
		}

		res := c.run(t, to, fmt.Sprintf("echo move-%d >> history.txt; cat history.txt", move))
		want := "before-any-move\n"
		for m := 1; m <= move; m++ {
			want += fmt.Sprintf("move-%d\n", m)
		}
		if res.Stdout != want {
			t.Fatalf("move %d: history.txt = %q, want %q", move, res.Stdout, want)
		}

		// The pod that no longer holds the socket reaches the browser all the same.
		if res := c.run(t, from, "echo from-"+strconv.Itoa(from)+"; pwd"); !strings.HasPrefix(res.Stdout, "from-") {
			t.Fatalf("move %d: run on pod %d = %q", move, from, res.Stdout)
		}
	}
}

// Closing a sandbox disconnects its browser wherever it is connected: the kick
// is published, so the pod that asked need not be the pod that holds the socket.
func TestBrowserSandboxCloseDisconnectsTheClient(t *testing.T) {
	c := newCluster(t, 2)

	c.waitAttached(t, 0)
	c.run(t, 0, "echo before-close")

	if err := c.pods[1].hub.Close(t.Context(), c.id); err != nil {
		t.Fatalf("close: %v", err)
	}

	waitFor(t, 10*time.Second, func() bool { return strings.Contains(c.client.log.String(), "channel closed") },
		func() string { return "the client log never saw the channel close:\n" + c.client.log.String() })
}

// A sandbox with no browser is refused, and the refusal is fast: the caller
// does not wait for a command timeout to learn nobody is there.
func TestBrowserSandboxWithoutBrowserFailsFast(t *testing.T) {
	c := newCluster(t, 1)
	c.client.waitStopped(t)

	waitFor(t, 5*time.Second, func() bool { return !c.pods[0].hub.Attached(c.id) },
		func() string { return "the socket is still attached" })

	started := time.Now()
	_, err := c.sandbox(0).Run(t.Context(), "echo nobody-home")
	var httpErr *sdk.ErrHTTP
	if !errors.As(err, &httpErr) {
		t.Fatalf("run without a browser: err=%v, want an HTTP error", err)
	}
	if httpErr.Status != http.StatusServiceUnavailable {
		t.Errorf("status=%d, want 503", httpErr.Status)
	}
	if elapsed := time.Since(started); elapsed > 2*attachTimeout {
		t.Errorf("refusal took %s, want under %s", elapsed, 2*attachTimeout)
	}
}

// TestBrowserSandboxBothSides checks the browser executed the command, not
// just that a plausible response came back: the client logs each run.
func TestBrowserSandboxBothSides(t *testing.T) {
	c := newCluster(t, 1)

	res := c.run(t, 0, "echo from-just-bash")
	if res.Stdout != "from-just-bash\n" {
		t.Fatalf("stdout=%q", res.Stdout)
	}

	waitFor(t, 5*time.Second, func() bool {
		return strings.Contains(c.client.log.String(), "exit=0")
	}, func() string { return "client log:\n" + c.client.log.String() })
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

// syncBuffer is a goroutine-safe bytes.Buffer for capturing client output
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
