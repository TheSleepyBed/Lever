package provider

// Transient-failure retry + idle (not total-duration) timeout.
//
// A local model endpoint behind a tunnel/proxy fails transiently all
// the time: connection resets, 524/530 from Cloudflare, a stream cut
// mid-reply, or reasoning eating the whole budget so content comes
// back empty. One attempt per call turned each of those into a hard
// chat error, so Chat/ChatConversation retry transient failures up
// to maxChatAttempts total attempts with a short backoff. Permanent
// failures (400 and friends, bad config, caller cancellation) are
// never retried; the one pre-existing exception — a 400 rejecting
// the thinking fields, retried once plain — lives in conversation.go
// and does not consume this budget.
//
// RequestTimeoutMs is an IDLE timeout: it bounds how long we wait
// for response headers and how long the stream may go without a
// byte, not how long a generation may run. A model that keeps
// streaming (long thinking included) is never killed by it; 0 means
// no idle limit. An idle expiry still surfaces as
// context.DeadlineExceeded via errors.Is.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// maxChatAttempts is the total number of attempts (initial + retries)
// for a transiently failing chat call.
const maxChatAttempts = 3

// retryBackoffs[i] is slept before attempt i+2. A var so tests can
// shrink it; production values are ~0.6s then ~1.8s.
var retryBackoffs = []time.Duration{600 * time.Millisecond, 1800 * time.Millisecond}

// Sentinels classifying failures for the retry policy. They are
// wrapped into the returned error, never returned bare.
var (
	// errEmptyContent: the reply carried no answer text (reasoning
	// consumed the budget). Retrying with thinking off usually fixes it.
	errEmptyContent = errors.New("empty content")
	// errStreamInterrupted: the response stream broke mid-reply
	// (transport cut, unexpected EOF, truncated body).
	errStreamInterrupted = errors.New("stream interrupted")
	// errTransientServer: the server reported an error in-band
	// (error chunk in the stream / error object in a 200 body) or
	// sent a body we could not decode.
	errTransientServer = errors.New("transient server error")
)

func isEmptyContent(err error) bool { return errors.Is(err, errEmptyContent) }

// isRetryableErr reports whether err is a transient failure worth
// another attempt: connection reset/refused/EOF and other transport
// errors, HTTP 408/409/425/429/5xx (524/530 included), a cut stream,
// an in-band server error, or empty content. Caller cancellation and
// deadline expiry (parent ctx or our idle timeout) are never
// retried, and neither are other 4xx (400 etc.).
func isRetryableErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if IsContextTooLong(err) {
		// Deterministic: the identical prompt overflows again.
		// The caller shrinks history instead (api/chat.go).
		return false
	}
	if errors.Is(err, errEmptyContent) ||
		errors.Is(err, errStreamInterrupted) ||
		errors.Is(err, errTransientServer) {
		return true
	}
	var he *httpStatusError
	if errors.As(err, &he) {
		switch he.code {
		case http.StatusRequestTimeout, // 408
			http.StatusConflict,        // 409
			http.StatusTooEarly,        // 425
			http.StatusTooManyRequests: // 429
			return true
		}
		return he.code >= 500
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// Transport failures that arrive only as strings (HTTP/2 stream
	// errors, proxy phrasing). HTTP-status errors returned above, so
	// an error body cannot smuggle itself in here.
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"connection reset", "connection refused", "broken pipe",
		"connection closed", "server closed", "stream error",
		"unexpected eof", "reset by peer",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// sleepBackoff waits the backoff before the next attempt (attempt is
// the attempt that just failed, 1-based). It returns false if ctx
// ended first.
func sleepBackoff(ctx context.Context, attempt int) bool {
	d := time.Duration(0)
	if attempt-1 < len(retryBackoffs) {
		d = retryBackoffs[attempt-1]
	} else if len(retryBackoffs) > 0 {
		d = retryBackoffs[len(retryBackoffs)-1]
	}
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// contextTooLongFragments are the phrasings local/OpenAI-compatible
// servers use when the prompt exceeds the context window. Matching
// is deliberately forgiving: the response is only to halve the
// history and try again, so a false positive costs one shorter
// retry, while a miss surfaces a hard error to the user.
var contextTooLongFragments = []string{
	"context_length_exceeded",
	"context length",
	"maximum context",
	"context window",
	"context limit",
	"exceeds the context",
	"prompt is too long",
	"input is too long",
	"too many tokens",
	"maximum number of tokens",
	"tokens exceed",
	"上下文超",
	"上下文过长",
	"超过上下文",
	"上下文上限",
	"上下文长度",
}

// IsContextTooLong reports whether err says the prompt exceeded the
// model's context window (HTTP 413, or a 400/other error carrying
// one of the known phrasings). Callers use it to shrink history and
// retry instead of surfacing the error.
func IsContextTooLong(err error) bool {
	if err == nil {
		return false
	}
	var he *httpStatusError
	if errors.As(err, &he) {
		if he.code == http.StatusRequestEntityTooLarge {
			return true
		}
		// The upstream body is internal classification input
		// only; it no longer appears in Error() text.
		body := strings.ToLower(he.body)
		for _, frag := range contextTooLongFragments {
			if strings.Contains(body, frag) {
				return true
			}
		}
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range contextTooLongFragments {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// idleGuard implements the idle timeout: a child context cancelled
// when no activity (response headers, then body bytes) has been seen
// for the configured duration. touch() is called on every body read
// that returns bytes, so a continuously streaming reply — however
// long — never trips it.
type idleGuard struct {
	parent context.Context
	cancel context.CancelFunc // nil when idle <= 0 (no limit)
	idle   time.Duration
	fired  atomic.Bool
	last   atomic.Int64 // unix nanos of last activity
	done   chan struct{}
	once   sync.Once
}

// newIdleGuard returns the guard and the context to run the request
// under. idle <= 0 means no idle limit (the parent ctx is used as-is).
func newIdleGuard(parent context.Context, idle time.Duration) (*idleGuard, context.Context) {
	g := &idleGuard{parent: parent, idle: idle, done: make(chan struct{})}
	g.last.Store(time.Now().UnixNano())
	if idle <= 0 {
		return g, parent
	}
	ctx, cancel := context.WithCancel(parent)
	g.cancel = cancel
	interval := idle / 4
	if interval < 2*time.Millisecond {
		interval = 2 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-g.done:
				return
			case now := <-t.C:
				if now.UnixNano()-g.last.Load() >= int64(idle) {
					g.fired.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	return g, ctx
}

// touch records activity (headers received / body bytes read).
func (g *idleGuard) touch() { g.last.Store(time.Now().UnixNano()) }

// stop ends the guard; call when the attempt is done.
func (g *idleGuard) stop() {
	g.once.Do(func() {
		close(g.done)
		if g.cancel != nil {
			g.cancel()
		}
	})
}

// wrapErr converts an attempt failure into the error to return:
// idle expiry becomes context.DeadlineExceeded, parent cancellation
// stays recognisable, anything else passes through unchanged (its
// sentinel/HTTP classification must survive for the retry policy).
func (g *idleGuard) wrapErr(err error) error {
	if g.fired.Load() {
		return fmt.Errorf("provider: idle timeout (no data for %s): %w",
			g.idle, context.DeadlineExceeded)
	}
	if perr := g.parent.Err(); perr != nil {
		return fmt.Errorf("provider: %w", perr)
	}
	return err
}

// wrapTransportErr is wrapErr for http.Client.Do failures, which
// arrive as bare *url.Error and need the provider prefix.
func (g *idleGuard) wrapTransportErr(err error) error {
	if g.fired.Load() || g.parent.Err() != nil {
		return g.wrapErr(err)
	}
	return fmt.Errorf("provider: %w", err)
}

// idleReader touches the guard on every read that returns bytes.
type idleReader struct {
	r io.Reader
	g *idleGuard
}

func (ir idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.g.touch()
	}
	return n, err
}
