package mcptools

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// stdioStopGrace is how long a stdio session stays open after ctx is cancelled,
// so the still-running results of waits that the stop ended can be written
// before go-sdk closes the session (issue #267).
const stdioStopGrace = time.Second

// ServeStdio runs the server over stdio until the client disconnects or ctx is
// cancelled, and returns nil in the second case. stdout is the JSON-RPC stream;
// callers must keep all logging on stderr. When ctx is cancelled, agy_wait and
// agy_run_sync calls blocked at that moment return their still-running result
// at once, an agy_run still waiting for its conversation id returns its job_id
// without one, and the session stays open for stdioStopGrace so those responses
// can be written (see serveSession).
func ServeStdio(ctx context.Context, mgr *manager.Manager) error {
	return serveSession(ctx, mgr, &mcp.StdioTransport{}, stdioStopGrace)
}

// serveSession runs one MCP session over t until the client disconnects, or
// until grace has passed since ctx was cancelled. Cancelling ctx fires the
// tools' shutdown signal at once, so blocked waits answer while the session can
// still write. go-sdk v1.9.1's Run closes the session as soon as its own context
// is done, refuses every response written after that, and offers no way to wait
// for pending writes (MEASURED against go-sdk 1.9.1: without a grace the
// response of a wait ended by the stop was usually lost). The grace is therefore
// a bound, not a guarantee: a call that has not answered by then gets no
// response, and Run's close waits for its handler to return. The session also
// still accepts requests during the grace, so a job started then may never have
// its id reach the client; repeating the call with the same idempotency_key
// finds it. It returns nil when the session ended because ctx was cancelled. A
// timer that fires after Run already returned (stdin EOF inside the grace) only
// cancels a finished context.
func serveSession(ctx context.Context, mgr *manager.Manager, t mcp.Transport, grace time.Duration) error {
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRun()
	stopAfter := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancelRun) })
	defer stopAfter()
	err := NewServer(mgr, ctx.Done()).Run(runCtx, t)
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// HTTPHandler returns an http.Handler that serves the agy tools over the
// Streamable HTTP transport. The same manager backs every session. stopping
// closes when the server begins shutting down; agy_wait and agy_run_sync calls
// blocked at that moment return the job's still-running state with a note
// (see awaitJob), and an agy_run still waiting for its conversation id returns
// its job_id without one. A nil stopping never closes.
//
// The handler is wrapped with cross-origin protection: a state-changing
// cross-origin browser POST (signalled by Sec-Fetch-Site or a mismatched Origin)
// is rejected with 403. Requests with no Origin/Sec-Fetch-Site (the normal
// non-browser MCP clients) are treated as same-origin and pass through, so this
// hardening does not affect Claude Code, Cursor, or the go-sdk client.
//
// When token is non-empty, a bearer-token check is applied in front of the
// cross-origin protection: a request without a matching Authorization: Bearer
// <token> header is rejected with 401. An empty token leaves HTTP mode
// unauthenticated (the default).
//
// Behind both, the go-sdk Streamable handler (v1.9.1, ServeHTTP in mcp/streamable.go:362-371)
// rejects with 403 a request that arrived on a loopback address but
// whose Host header is neither localhost nor a loopback IP (protection against
// DNS rebinding). It is on because the handler is built with nil options, and
// TestHTTPRejectsNonLoopbackHost pins it.
func HTTPHandler(mgr *manager.Manager, token string, stopping <-chan struct{}) http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return NewServer(mgr, stopping)
	}, nil)
	return withBearerAuth(token, http.NewCrossOriginProtection().Handler(streamable))
}

// withBearerAuth wraps h to require Authorization: Bearer <token>. An empty token
// disables the check and returns h unchanged.
//
// The auth-scheme is matched case-insensitively (RFC 7235 makes it case-insensitive,
// so "bearer"/"BEARER" are accepted). The token is compared by its fixed-size SHA-256
// digest rather than its raw bytes: subtle.ConstantTimeCompare returns early when the
// lengths differ, which would leak the expected token's length through timing. Hashing
// both sides to 32 bytes keeps the comparison constant-time regardless of the supplied
// length, and SHA-256's preimage resistance means comparing digests does not weaken it.
func withBearerAuth(token string, h http.Handler) http.Handler {
	if token == "" {
		return h
	}
	wantHash := sha256.Sum256([]byte(token))
	const prefix = "Bearer "
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gotHash := sha256.Sum256([]byte(auth[len(prefix):]))
		if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// shutdownDrain bounds how long ServeHTTP lets in-flight responses drain after
// ctx is cancelled.
const shutdownDrain = 5 * time.Second

// ServeHTTP runs the Streamable HTTP server on addr until ctx is cancelled. It
// then stops accepting connections, ends blocked agy_wait and agy_run_sync calls
// with their still-running result, lets in-flight responses drain for up to 5s,
// and returns only after that, so the caller can exit without cutting a response
// off (issue #255). A client's open standalone event stream keeps the drain
// running to its deadline: go-sdk v1.9.1 has no graceful way to end it, and
// ServerSession.Close drops in-flight responses. A non-empty token requires
// Authorization: Bearer <token> on every request; an empty token leaves HTTP
// mode unauthenticated.
func ServeHTTP(ctx context.Context, mgr *manager.Manager, addr, token string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, ln, shutdownDrain, func(stopping <-chan struct{}) http.Handler {
		return HTTPHandler(mgr, token, stopping)
	})
}

// serveHTTP serves the handler newHandler builds on ln until ctx is cancelled,
// then shuts down with drain as the deadline and returns after the shutdown
// does. newHandler receives a channel that closes when the shutdown begins.
func serveHTTP(ctx context.Context, ln net.Listener, drain time.Duration, newHandler func(stopping <-chan struct{}) http.Handler) error {
	// Derive a cancelable context so the shutdown goroutine runs, and the stop
	// signal fires, even if Serve returns on its own.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{Handler: newHandler(ctx.Done()), ReadHeaderTimeout: 10 * time.Second}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, c := context.WithTimeout(context.Background(), drain)
		defer c()
		// HTTP mode, so logging to stderr is safe (no stdio JSON-RPC stream).
		if err := srv.Shutdown(shutCtx); errors.Is(err, context.DeadlineExceeded) {
			log.Printf("http shutdown: drain window of %s ended with connections still open (a client's idle event stream, or a call still running); they close as the server exits", drain)
		} else if err != nil {
			log.Printf("http shutdown: %v", err)
		}
	}()
	err := srv.Serve(ln)
	cancel() // start the shutdown when Serve returns first
	// Serve returns as soon as Shutdown closes the listener, long before the
	// drain ends; returning then would let main exit mid-drain (issue #255).
	<-shutdownDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
