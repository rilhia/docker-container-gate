// Command docker-container-gate is a small identity-aware gateway for Docker
// containers. It joins a tailnet with tsnet, finds the running containers
// through the Docker socket, and lets the node owner choose, for each one,
// whether it is private, open to everyone, open to all Tailscale users, or
// open to specific people. Identity comes from Tailscale, so there are no
// passwords and no user database.
package main

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tailscale.com/tsnet"
)

//go:embed templates/*.html
var templateFS embed.FS

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		hostname   = env("TS_HOSTNAME", "docker-container-gate")
		stateDir   = env("TS_STATE_DIR", "/var/lib/tsnet")
		dockerSock = env("DOCKER_SOCKET", "/var/run/docker.sock")
		network    = env("GATE_NETWORK", "gate-net")
		storePath  = env("GATE_STORE", filepath.Join(stateDir, "gate-store.json"))
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := openStore(storePath)
	if err != nil {
		log.Fatalf("open store %s: %v", storePath, err)
	}
	docker := newDocker(dockerSock, network)
	if h, err := os.Hostname(); err == nil {
		docker.self = h // inside a container the hostname is the short container ID
	}
	reg := newRegistry(store)
	if err := docker.sync(ctx, reg); err != nil {
		log.Fatalf("cannot read containers from %s (is the socket mounted?): %v", dockerSock, err)
	}
	go docker.watch(ctx, reg)

	srv := &tsnet.Server{
		Hostname: hostname,
		Dir:      stateDir,
		UserLogf: log.Printf, // prints the sign in URL on first start
		Logf:     func(string, ...any) {},
	}
	defer srv.Close()

	log.Printf("joining tailnet as %q", hostname)
	status, err := srv.Up(ctx)
	if err != nil {
		log.Fatalf("tailscale up: %v", err)
	}
	lc, err := srv.LocalClient()
	if err != nil {
		log.Fatalf("local client: %v", err)
	}
	fqdn := ""
	if status.Self != nil {
		fqdn = strings.TrimSuffix(status.Self.DNSName, ".")
	}
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		log.Fatalf("parse templates: %v", err)
	}

	// Funnel is always on. It also carries tailnet traffic, so one listener serves everyone.
	ln, err := srv.ListenFunnel("tcp", ":443")
	if err != nil {
		log.Fatalf("Funnel is not available: %v\nTurn on HTTPS certificates and Funnel for this node in the Tailscale admin console, then restart.", err)
	}
	go redirectHTTP(srv, fqdn)

	gate := newGate(reg, lc, tmpl)
	gate.store, gate.host, gate.network = store, fqdn, network
	gate.owner = ownerFromStatus(status)
	gate.hosts = newHostSet(fqdn, status.TailscaleIPs)
	gate.probe = dialProbe
	gate.alog = newAccessLog(os.Stdout) // JSON lines on stdout, operational logs stay on stderr
	if gate.owner == "" {
		log.Printf("WARNING: this node has no owner (it may be tagged), so nobody can use the owner page. Start it with an untagged login.")
	}
	gate.roots = newRootPorts(reg, func(port int, public bool) (net.Listener, error) {
		if public {
			return srv.ListenFunnel("tcp", ":"+strconv.Itoa(port))
		}
		return srv.ListenTLS("tcp", ":"+strconv.Itoa(port))
	}, gate.rootHandler)
	reg.subscribe(gate.roots.sync)
	go gate.roots.sync()
	log.Printf("ready: https://%s node owner: %s, watching network %q", fqdn, gate.owner, network)

	httpSrv := &http.Server{
		Handler:           gate.handler(),
		ConnContext:       connContext,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0), // TLS handshake noise from peers
	}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(c)
	}()
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

// redirectHTTP sends plain HTTP visitors on the tailnet to the HTTPS name. The
// target is the node's own name, never the request's Host header.
func redirectHTTP(srv *tsnet.Server, fqdn string) {
	ln, err := srv.Listen("tcp", ":80")
	if err != nil {
		log.Printf("http redirect listener: %v", err)
		return
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+fqdn+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	if err := hs.Serve(ln); err != nil {
		log.Printf("http redirect: %v", err)
	}
}
