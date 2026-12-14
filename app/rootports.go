package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

// rootPorts gives apps their own gateway port, so an app is served at the root
// of that port and needs no path prefix. It opens and closes listeners to match
// the routes, whenever they change.
type rootPorts struct {
	mu     sync.Mutex
	reg    *registry
	listen func(port int, public bool) (net.Listener, error)
	handle func(port int) http.Handler
	open   map[int]*rootListener
}

type rootListener struct {
	public bool
	srv    *http.Server // nil when the listener could not be opened
	err    string
}

func newRootPorts(reg *registry, listen func(int, bool) (net.Listener, error), handle func(int) http.Handler) *rootPorts {
	return &rootPorts{reg: reg, listen: listen, handle: handle, open: map[int]*rootListener{}}
}

// sync makes the open listeners match the routes. A public app listens through
// Funnel and every other app stays on the tailnet.
func (r *rootPorts) sync() {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := map[int]bool{}
	for _, rt := range r.reg.allRoutes() {
		if rt.RootPort > 0 {
			want[rt.RootPort] = rt.Mode == modePublic
		}
	}
	for port, l := range r.open {
		if pub, ok := want[port]; !ok || l.srv == nil || pub != l.public {
			if l.srv != nil {
				l.srv.Close() // also ends open connections
			}
			delete(r.open, port)
		}
	}
	for port, public := range want {
		if r.open[port] != nil {
			continue
		}
		l := &rootListener{public: public}
		r.open[port] = l
		ln, err := r.listen(port, public)
		if err != nil {
			l.err = err.Error()
			log.Printf("cannot listen on gateway port %d: %v", port, err)
			continue
		}
		l.srv = &http.Server{Handler: r.handle(port), ConnContext: connContext,
			ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
		go l.srv.Serve(ln)
	}
}

// err returns why a port could not be opened, or "". It is safe on a nil receiver.
func (r *rootPorts) err(port int) string {
	if r == nil || port == 0 {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.open[port]; l != nil {
		return l.err
	}
	return ""
}
