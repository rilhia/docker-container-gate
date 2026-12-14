package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// accessLog writes one JSON object per line to stdout, so it can be piped into
// jq. Operational messages go to stderr. A nil *accessLog does nothing.
//
//	docker logs docker-container-gate 2>/dev/null | jq .
type accessLog struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func newAccessLog(w io.Writer) *accessLog {
	if w == nil {
		return nil
	}
	return &accessLog{enc: json.NewEncoder(w)}
}

// logEntry is one log line. Empty fields are left out.
type logEntry struct {
	Time     string `json:"time"`
	Event    string `json:"event"`              // access or owner
	Decision string `json:"decision,omitempty"` // allow, deny, not_found, bad_gateway, kicked, set, reset
	Reason   string `json:"reason,omitempty"`
	App      string `json:"app,omitempty"`
	Mode     string `json:"mode,omitempty"` // the app's access mode
	Method   string `json:"method,omitempty"`
	Path     string `json:"path,omitempty"`
	Status   int    `json:"status,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
	Millis   int64  `json:"ms,omitempty"`
	User     string `json:"user,omitempty"`
	Node     string `json:"node,omitempty"`
	Guest    bool   `json:"guest,omitempty"`
	Remote   string `json:"remote,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

func (l *accessLog) write(e logEntry) {
	if l == nil {
		return
	}
	e.Time = time.Now().UTC().Format(time.RFC3339Nano)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.enc.Encode(e)
}

// owner records a change made on the owner page, or people being disconnected.
func (l *accessLog) owner(id *identity, action, app, detail string) {
	e := logEntry{Event: "owner", Decision: action, App: app, Detail: detail}
	if id != nil {
		e.User, e.Node = id.Login, id.Node
	}
	l.write(e)
}

// reqNote carries what a handler learned about a request back to the middleware.
type reqNote struct {
	App, Mode, Decision, Reason string
	Skip                        bool // do not log this request
}

type noteKey struct{}

func noteFrom(ctx context.Context) *reqNote {
	if n, _ := ctx.Value(noteKey{}).(*reqNote); n != nil {
		return n
	}
	return &reqNote{}
}

// statusWriter records the status and size of a response, and forwards Flush
// and Hijack so streams and websockets keep working.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil && w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return c, rw, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// middleware logs every request that a handler has not marked Skip.
func (l *accessLog) middleware(next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		note := &reqNote{}
		sw := &statusWriter{ResponseWriter: w}
		r = r.WithContext(context.WithValue(r.Context(), noteKey{}, note))
		next.ServeHTTP(sw, r)
		if note.Skip {
			return
		}
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		id := identityFrom(r)
		e := logEntry{Event: "access", Decision: note.Decision, Reason: note.Reason, App: note.App, Mode: note.Mode,
			Method: r.Method, Path: r.URL.Path, Status: sw.status, Bytes: sw.bytes,
			Millis: time.Since(start).Milliseconds(), User: id.Login, Node: id.Node, Guest: id.Guest, Remote: peerAddr(r)}
		if id.Guest && id.PublicAddr != "" {
			e.Remote = id.PublicAddr
		}
		if id.Unresolved != "" {
			e.Detail = "not identified: " + id.Unresolved
		}
		if e.Decision == "" {
			switch {
			case sw.status == http.StatusForbidden:
				e.Decision = "deny"
			case sw.status == http.StatusNotFound:
				e.Decision = "not_found"
			case sw.status == http.StatusBadGateway:
				e.Decision = "bad_gateway"
			default:
				e.Decision = "allow"
			}
		}
		l.write(e)
	})
}

func peerAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
