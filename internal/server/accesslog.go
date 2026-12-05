package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// LogRequests writes one line per finished request to w, for example:
//
//	2026-12-05T12:00:00+03:00 POST /v1/agent/stream 200 41.2s from=127.0.0.1 session=web-1 run=run-ab12 result=ok
//
// The line has no query string, headers, prompts or answers, so keys,
// tokens and row values never reach the log. Successful health checks are
// left out, since probes call it every few seconds. A nil w turns it off.
func (s *Server) LogRequests(w io.Writer) {
	s.accessLog = w
}

type reqNoteKey struct{}

// reqNote collects what the handlers learn about a request (session, run,
// outcome) for its log line. Stream errors come after the 200 status, so
// the outcome is what tells a failed stream from a finished one.
type reqNote struct {
	mu      sync.Mutex
	session string
	run     string
	result  string
}

func noteOf(ctx context.Context) *reqNote {
	n, _ := ctx.Value(reqNoteKey{}).(*reqNote)
	return n
}

func noteRun(ctx context.Context, session, run string) {
	if n := noteOf(ctx); n != nil {
		n.mu.Lock()
		n.session, n.run = session, run
		n.mu.Unlock()
	}
}

func noteResult(ctx context.Context, result string) {
	if n := noteOf(ctx); n != nil {
		n.mu.Lock()
		n.result = result
		n.mu.Unlock()
	}
}

// runResult names how a run ended: ok, canceled (client gone or replaced by
// a newer turn in the same session) or error.
func runResult(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return "ok"
	case ctx.Err() != nil:
		return "canceled"
	default:
		return "error"
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (sw *statusWriter) WriteHeader(code int) {
	if sw.status == 0 {
		sw.status = code
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(b []byte) (int, error) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	n, err := sw.ResponseWriter.Write(b)
	sw.bytes += int64(n)
	return n, err
}

// Flush keeps SSE streaming working through the wrapper.
func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

func accessLogMiddleware(out io.Writer, next http.Handler) http.Handler {
	if out == nil {
		return next
	}
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		note := &reqNote{}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), reqNoteKey{}, note)))

		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		if r.URL.Path == "/v1/health" && status == http.StatusOK {
			return
		}

		var b strings.Builder
		fmt.Fprintf(&b, "%s %s %s %d %s from=%s",
			start.Format(time.RFC3339), r.Method, logSafe(r.URL.Path), status,
			roundDuration(time.Since(start)), clientHost(r.RemoteAddr))
		note.mu.Lock()
		if note.session != "" {
			fmt.Fprintf(&b, " session=%s", logSafe(note.session))
		}
		if note.run != "" {
			fmt.Fprintf(&b, " run=%s", note.run)
		}
		if note.result != "" {
			fmt.Fprintf(&b, " result=%s", note.result)
		}
		note.mu.Unlock()
		b.WriteByte('\n')

		mu.Lock()
		_, _ = io.WriteString(out, b.String())
		mu.Unlock()
	})
}

func roundDuration(d time.Duration) time.Duration {
	switch {
	case d >= 10*time.Second:
		return d.Round(time.Second)
	case d >= time.Second:
		return d.Round(100 * time.Millisecond)
	default:
		return d.Round(time.Millisecond)
	}
}

func clientHost(remote string) string {
	if i := strings.LastIndexByte(remote, ':'); i > 0 {
		remote = remote[:i]
	}
	return strings.Trim(remote, "[]")
}

// logSafe keeps a client-chosen value on one line and short.
func logSafe(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ' ' {
			return '_'
		}
		return r
	}, s)
	if len(s) > 128 {
		s = s[:128] + "…"
	}
	return s
}
