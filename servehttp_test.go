package main

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	httpListenTimeout = 15 * time.Second // covers a coverage build's startup on a loaded runner
	httpStopGrace     = 10 * time.Second // SIGTERM to exit; mcptools.ServeHTTP's own shutdown drain is 5s
	httpStartAttempts = 3
	httpServingLog    = "serving Streamable HTTP on" // main.go logs it just before ListenAndServe binds, so it does not prove the bind
)

// httpServer is the real agy-mcp binary serving Streamable HTTP on a loopback
// port, started by startHTTPServer.
type httpServer struct {
	addr       string    // 127.0.0.1:<port>
	url        string    // "http://" + addr
	cmd        *exec.Cmd // started; only the goroutine that closes exited calls Wait
	stderrPath string
	exited     chan struct{} // closed once cmd.Wait has returned
	waitErr    error         // cmd.Wait's result, set before exited is closed
}

// startHTTPServer starts the binary with -http on a free loopback port, followed
// by args, under hermeticServeEnv with env appended last, and returns once the
// server accepts connections. The port comes from listening on 127.0.0.1:0 and
// closing the listener, so another process can take it before the child binds;
// the child then exits naming the listen error, awaitListening reports false, and
// the start is retried on a new port. The child is stopped at cleanup.
func startHTTPServer(t *testing.T, args []string, env ...string) *httpServer {
	t.Helper()
	for attempt := 1; ; attempt++ {
		s := launchHTTPServer(t, args, env)
		if s.awaitListening(t) {
			return s
		}
		out := s.stderr(t)
		if attempt < httpStartAttempts && strings.Contains(out, "http serve: listen ") {
			continue // the port was taken between release and bind
		}
		t.Fatalf("agy-mcp -http exited before it listened (%v); stderr:\n%s", s.waitErr, out)
	}
}

// launchHTTPServer starts one child on a fresh port and registers its stop at
// cleanup, after every temp dir the child uses, so it runs before their removal.
func launchHTTPServer(t *testing.T, args, env []string) *httpServer {
	t.Helper()
	bin, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}
	addr := freeLoopbackAddr(t)
	cmd := exec.Command(bin, append([]string{"-http", addr}, args...)...)
	cmd.Env = hermeticServeEnv(t, env...)
	stderrPath := filepath.Join(t.TempDir(), "stderr.log")
	f, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	// The child keeps its own handle. The parent's must be closed even when Start
	// fails, or Windows cannot remove the temp dir.
	defer func() { _ = f.Close() }()
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatalf("start agy-mcp -http: %v", err)
	}
	s := &httpServer{addr: addr, url: "http://" + addr, cmd: cmd, stderrPath: stderrPath, exited: make(chan struct{})}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() { s.stop(t) })
	return s
}

// awaitListening reports whether the child is serving, and returns false once the
// child has exited. The serving log line is written just before the bind, so a
// dial right after it can reach another process that took the port while the
// child's bind is failing. The child therefore counts as serving only when the
// line is logged, no serve error is, and the port accepts a connection on two
// consecutive polls with the child still running; a failed bind exits the child
// well within one poll, so it takes the exit path and startHTTPServer retries.
func (s *httpServer) awaitListening(t *testing.T) bool {
	t.Helper()
	dialer := &net.Dialer{Timeout: 200 * time.Millisecond} // a Windows dial to a closed port stalls rather than failing fast
	deadline := time.Now().Add(httpListenTimeout)
	dialed := false // the previous poll's dial succeeded
	for time.Now().Before(deadline) {
		select {
		case <-s.exited:
			return false
		default:
		}
		out := s.stderr(t)
		if strings.Contains(out, httpServingLog) && !strings.Contains(out, "http serve: ") {
			conn, err := dialer.DialContext(t.Context(), "tcp", s.addr)
			if err == nil {
				_ = conn.Close()
				if dialed {
					return true
				}
			}
			dialed = err == nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("agy-mcp -http did not listen on %s within %v; stderr:\n%s", s.addr, httpListenTimeout, s.stderr(t))
	return false
}

// stop asks the child to exit with SIGTERM, so a coverage build writes its
// counters, and kills it when the signal fails (always on Windows) or the child
// outlives httpStopGrace. It returns once the child has been reaped.
func (s *httpServer) stop(t *testing.T) {
	t.Helper()
	select {
	case <-s.exited:
		return
	default:
	}
	if s.cmd.Process.Signal(syscall.SIGTERM) == nil {
		select {
		case <-s.exited:
			return
		case <-time.After(httpStopGrace):
		}
	}
	_ = s.cmd.Process.Kill()
	select {
	case <-s.exited:
	case <-time.After(10 * time.Second):
		t.Errorf("agy-mcp -http (pid %d) did not exit after Kill", s.cmd.Process.Pid)
	}
}

// stderr returns what the child has written to stderr so far.
func (s *httpServer) stderr(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// freeLoopbackAddr returns a 127.0.0.1 address whose port was free a moment ago.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// bearerTransport adds an Authorization: Bearer header to every request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(req)
}

// connectHTTP completes the MCP initialize handshake with the server at url,
// sending token as a bearer token unless it is empty, with the given client
// options (nil for the defaults), and closes the session at cleanup (before the
// server started earlier is stopped).
func connectHTTP(t *testing.T, url, token string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	hc := http.DefaultClient
	if token != "" {
		hc = &http.Client{Transport: bearerTransport{token: token}}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "servehttp", Version: "0"}, opts)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatalf("connect with token %q: %v", token, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// postWithAuth POSTs an empty JSON object to url with the given Authorization
// header ("" sends none) and returns the status and the WWW-Authenticate header.
func postWithAuth(t *testing.T, url, auth string) (status int, challenge string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
}

// TestServeHTTPTokenFlagOverridesEnv pins how -http-token combines with
// AGY_MCP_HTTP_TOKEN in the real binary (issue #257): a flag value replaces the
// env token, and an empty flag value turns auth off even when the env token is
// set. The first row is the control: without the flag the env token is enforced,
// so the open server in the empty-flag row is the flag's doing.
func TestServeHTTPTokenFlagOverridesEnv(t *testing.T) {
	tests := []struct {
		name     string
		envToken string
		args     []string
		accepted string   // bearer token a client connects with; "" sends no Authorization header
		rejected []string // Authorization values that must get 401 from the auth layer; "" sends none
	}{
		{name: "env token without flag is enforced", envToken: "s3cret", accepted: "s3cret", rejected: []string{""}},
		{name: "empty flag turns auth off", envToken: "s3cret", args: []string{"-http-token", ""}, accepted: ""},
		{name: "flag token replaces env token", envToken: "a", args: []string{"-http-token", "b"}, accepted: "b", rejected: []string{"Bearer a"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := startHTTPServer(t, tc.args, "AGY_MCP_HTTP_TOKEN="+tc.envToken)
			cs := connectHTTP(t, srv.url, tc.accepted, nil)
			if _, err := cs.ListTools(t.Context(), nil); err != nil {
				t.Fatalf("tools/list: %v", err)
			}
			for _, auth := range tc.rejected {
				if status, challenge := postWithAuth(t, srv.url, auth); status != http.StatusUnauthorized || challenge != "Bearer" {
					t.Errorf("Authorization %q: status %d, WWW-Authenticate %q; want 401 and \"Bearer\"", auth, status, challenge)
				}
			}
		})
	}
}
