package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
)

type ctxKey struct{}
type funnelKey struct{}

// gate wires the registry, the Tailscale local client and the HTTP handlers.
type gate struct {
	reg      *registry
	whois    func(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) // nil means nobody can be identified
	whoisLog sync.Map                                                               // address to last time a failure was logged
	live     *liveSet                                                               // requests being served now, ended when access is removed
	tmpl     *template.Template
	trans    *http.Transport
	alog     *accessLog
	store    *store
	owner    string  // the Tailscale login that owns the gateway node, empty when the node is tagged
	hosts    hostSet // Host values the owner page accepts, nil skips the check
	host     string  // the gateway's MagicDNS name
	network  string  // the shared Docker network
	probe    func(ctx context.Context, ip string, port int) error
	roots    *rootPorts
}

func newGate(reg *registry, lc *local.Client, tmpl *template.Template) *gate {
	g := &gate{
		reg:  reg,
		tmpl: tmpl,
		live: newLiveSet(),
		trans: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		},
	}
	if lc != nil {
		g.whois = lc.WhoIs
	}
	reg.subscribe(g.revalidate)
	return g
}

// connContext marks connections that arrived over Tailscale Funnel. They reach
// the listener as an *ipn.FunnelConn inside the TLS conn, and this is the only
// trusted signal for "public visitor". WhoIs cannot be used for that, because
// the remote address of a Funnel connection is the Funnel ingress node.
func connContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if fc, ok := c.(*ipn.FunnelConn); ok {
		return context.WithValue(ctx, funnelKey{}, fc.Src)
	}
	return ctx
}

func (g *gate) handler() http.Handler {
	return g.withIdentity(g.alog.middleware(g.routes()))
}

// routes is the URL space without the identity layer, which tests replace.
func (g *gate) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", g.handleIndex)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		noteFrom(r.Context()).Skip = true
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /owner", g.handleOwnerPage)
	mux.HandleFunc("GET /owner/api/state", g.handleOwnerState)
	mux.HandleFunc("POST /owner/api/apps/{name}", g.handleOwnerSet)
	mux.HandleFunc("DELETE /owner/api/apps/{name}", g.handleOwnerReset)
	return mux
}

// identify decides who is calling. Funnel connections are always anonymous
// guests. Everyone else is looked up with WhoIs, and anything that cannot be
// resolved to a real tailnet identity is also a guest, the least privileged outcome.
func (g *gate) identify(r *http.Request) *identity {
	if src, ok := r.Context().Value(funnelKey{}).(netip.AddrPort); ok {
		return guestIdentity(src.Addr().String())
	}
	if g.whois == nil {
		return guestIdentity("")
	}
	who, err := g.whois(r.Context(), r.RemoteAddr)
	var why string
	switch {
	case err != nil:
		why = err.Error()
	case who == nil || who.Node == nil:
		why = "Tailscale returned no device for this address"
	case who.Node.UnsignedPeerAPIOnly:
		why = "the device is not a full member of the tailnet"
	}
	if why != "" {
		id := guestIdentity("")
		id.Unresolved, id.Peer = why, peerAddr(r)
		if last, ok := g.whoisLog.Load(id.Peer); !ok || time.Since(last.(time.Time)) > time.Minute {
			g.whoisLog.Store(id.Peer, time.Now())
			log.Printf("could not identify %s: %s", id.Peer, why)
		}
		return id
	}
	return identityFromWhoIs(who)
}

func (g *gate) withIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := g.identify(r)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

// isOwner reports whether id is the Tailscale user who owns the gateway's node.
// There is no password. Tailscale says who is calling, and guests never match.
func (g *gate) isOwner(id *identity) bool {
	return g.owner != "" && id != nil && !id.Guest && strings.EqualFold(id.Login, g.owner)
}

func identityFrom(r *http.Request) *identity {
	if id, _ := r.Context().Value(ctxKey{}).(*identity); id != nil {
		return id
	}
	return guestIdentity("")
}

// authorize applies the app's own rule. The node owner is always let in, so a
// new private container can be opened and tried by the person deciding who
// else may see it.
func (g *gate) authorize(rt *route, id *identity) bool {
	return rt.allows(id) || g.isOwner(id)
}

// serveApp checks the rule and proxies the request. The rule is checked on
// every request, including WebSocket upgrades.
func (g *gate) serveApp(w http.ResponseWriter, r *http.Request, rt *route) {
	id := identityFrom(r)
	note := noteFrom(r.Context())
	note.App, note.Mode = rt.Name, string(rt.Mode)
	if !g.authorize(rt, id) {
		note.Decision = "deny"
		writeForbidden(w, id, rt)
		return
	}
	note.Decision = "allow"
	r, done := g.track(r, rt.Name, id)
	defer done()
	g.proxy(rt, id).ServeHTTP(w, r)
}

// rootHandler serves the one app that owns a gateway port, at the root of it.
func (g *gate) rootHandler(port int) http.Handler {
	return g.withIdentity(g.alog.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt, ok := g.reg.byRootPort(port)
		if !ok {
			noteFrom(r.Context()).Decision = "not_found"
			http.Error(w, "404 Not Found\n\nNothing is served on this port.", http.StatusNotFound)
			return
		}
		g.serveApp(w, r, rt)
	})))
}

// href is where an app is opened from.
func (g *gate) href(rt *route) string {
	return fmt.Sprintf("https://%s:%d/", g.host, rt.RootPort)
}

// forceRevalidation makes a browser ask the gateway before it reuses a
// response. An app's own caching headers would otherwise let someone keep
// opening a copy they fetched while allowed, long after their access was
// removed, without the request ever reaching the gateway. ETag is kept, so
// revalidating is cheap when nothing changed.
func forceRevalidation(resp *http.Response) {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return
	}
	h := resp.Header
	if strings.Contains(strings.ToLower(h.Get("Cache-Control")), "no-store") {
		return
	}
	h.Set("Cache-Control", "private, no-cache")
	h.Del("Expires")
	h.Del("Pragma")
}

func writeForbidden(w http.ResponseWriter, id *identity, rt *route) {
	// A refusal is never kept, and a browser holding pages from when the
	// person was allowed in is told to drop them.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Clear-Site-Data", `"cache"`)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)

	if id.Guest {
		fmt.Fprintf(w, "403 Forbidden\n\nYou are visiting as an anonymous public guest.\n%q is not public. Connect to Tailscale on your device and open this same address from there.\n", rt.Name)
		if id.Unresolved != "" {
			fmt.Fprintf(w, "\nThis request came from inside the tailnet but could not be identified: %s\n", id.Unresolved)
		}
		return
	}
	fmt.Fprintf(w, "403 Forbidden\n\nYou are signed in as %s, and %q is not shared with you.\nThis app is: %s\n\nAsk the node owner to add you.\n", orDash(id.Login), rt.Name, rt.badge())
}

func orDash(s string) string {
	if s == "" {
		return "(unknown)"
	}
	return s
}

// proxy builds a reverse proxy for one route. httputil.ReverseProxy handles
// WebSocket upgrades itself.
func (g *gate) proxy(rt *route, id *identity) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: rt.target()}
	return &httputil.ReverseProxy{
		Transport:     g.trans,
		FlushInterval: -1, // stream responses such as server-sent events straight through
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host
			if id.PublicAddr != "" {
				pr.Out.Header.Set("X-Forwarded-For", id.PublicAddr) // the socket peer is the Funnel ingress node
			}
			// Never trust identity headers supplied by the client.
			for k := range pr.Out.Header {
				lk := strings.ToLower(k)
				if strings.HasPrefix(lk, "x-tailscale-") || strings.HasPrefix(lk, "tailscale-") {
					delete(pr.Out.Header, k)
				}
			}
			pr.Out.Header.Set("X-Tailscale-User", id.Login)
			pr.Out.Header.Set("X-Tailscale-Node", id.Node)
			pr.Out.Header.Set("X-Tailscale-Auth-Mode", id.authMode())
		},
		ModifyResponse: func(resp *http.Response) error {
			forceRevalidation(resp)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy error for %s (%s): %v", rt.Name, rt.target(), err)
			http.Error(w, fmt.Sprintf("502 Bad Gateway\n\nCould not reach %q at %s.\nIs the app listening on port %d?", rt.Name, rt.target(), rt.Port), http.StatusBadGateway)
		},
	}
}

// ---- home page ----

type appView struct {
	Name, Image, Badge, Mode, Href string
	Port                           int
}

type pageData struct {
	Me    *identity
	Apps  []appView
	Owner bool
	Host  string
}

func (g *gate) pageData(id *identity) pageData {
	d := pageData{Me: id, Owner: g.isOwner(id), Host: g.host}
	for _, rt := range g.reg.allRoutes() {
		if g.authorize(rt, id) {
			d.Apps = append(d.Apps, appView{Name: rt.Name, Image: rt.Image, Badge: rt.badge(), Mode: string(rt.Mode), Href: g.href(rt), Port: rt.Port})
		}
	}
	return d
}

func (g *gate) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := g.tmpl.ExecuteTemplate(w, "index.html", g.pageData(identityFrom(r))); err != nil {
		log.Printf("render index: %v", err)
	}
}
