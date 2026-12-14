package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The owner page lets the node owner choose, for each running container,
// which port to proxy and who may open it. There is no password or session.
// The caller's Tailscale identity rides on the connection, so the extra checks
// below stop another website from using an owner's browser to make changes.

const ownerHeader = "X-Gate-Owner"

// ownerGuard runs the checks every owner request must pass. On failure it has
// already written the response and returns false.
func (g *gate) ownerGuard(w http.ResponseWriter, r *http.Request) (*identity, bool) {
	id := identityFrom(r)
	note := noteFrom(r.Context())
	if !g.isOwner(id) {
		note.Decision = "deny"
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		if id.Guest {
			fmt.Fprint(w, "403 Forbidden\n\nThe owner page needs a Tailscale identity. Public visitors are anonymous and can never be the node owner.\n")
		} else {
			fmt.Fprintf(w, "403 Forbidden\n\n%s is not the node owner of this gateway.\n\nThe node owner is the Tailscale user who owns the gateway's node.\n", orDash(id.Login))
		}
		return nil, false
	}
	// A hostile page can point its own name at the gateway's tailnet address,
	// so refuse any Host that is not one of the gateway's own names.
	if g.hosts != nil && !g.hosts.allows(r.Host) {
		note.Decision, note.Reason = "deny", "unexpected Host header"
		http.Error(w, "403 Forbidden\n\nUnexpected Host header.", http.StatusForbidden)
		return nil, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if err := checkSameOrigin(r); err != nil {
			note.Decision, note.Reason = "deny", err.Error()
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return nil, false
		}
	}
	return id, true
}

// checkSameOrigin is the CSRF defence. Another site cannot add a custom header
// or send JSON without a CORS preflight, which the gateway never approves.
func checkSameOrigin(r *http.Request) error {
	if r.Header.Get(ownerHeader) != "1" {
		return errors.New("missing " + ownerHeader + " header")
	}
	if r.Method == http.MethodPost {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			return errors.New("content type must be application/json")
		}
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" {
		return errors.New("cross-site request refused")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return errors.New("cross-origin request refused")
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type ownerContainer struct {
	Name       string     `json:"name"`
	Image      string     `json:"image"`
	Ports      []int      `json:"ports"`
	Port       int        `json:"port"` // the port in effect, 0 when it cannot be worked out
	RootPort   int        `json:"root_port"`
	RootError  string     `json:"root_error,omitempty"`
	Mode       accessMode `json:"mode"`
	People     []string   `json:"people"`
	Attached   bool       `json:"attached"`
	ConnectCmd string     `json:"connect_cmd,omitempty"` // how to attach a container that is not on the gateway network
	Href       string     `json:"href,omitempty"`
	UpdatedBy  string     `json:"updated_by,omitempty"`
	UpdatedAt  string     `json:"updated_at,omitempty"`
}

type ownerState struct {
	Me         string           `json:"me"`
	Host       string           `json:"host"`
	Network    string           `json:"network"`
	Containers []ownerContainer `json:"containers"`
}

func (g *gate) ownerContainer(c *container) ownerContainer {
	cfg, has := g.store.app(c.Name)
	port, mode := c.settings(cfg, has)
	oc := ownerContainer{Name: c.Name, Image: c.Image, Ports: append([]int{}, c.Ports...), Port: port,
		Mode: mode, People: []string{}, Attached: c.attached()}
	if has {
		oc.UpdatedBy, oc.UpdatedAt = cfg.UpdatedBy, cfg.UpdatedAt
		oc.RootPort = cfg.RootPort
		oc.RootError = g.roots.err(cfg.RootPort)
		if cfg.People != nil {
			oc.People = cfg.People
		}
	}
	if !c.attached() && g.network != "" {
		oc.ConnectCmd = "docker network connect " + g.network + " " + c.Name
	}
	if rt, ok := g.reg.get(c.Name); ok {
		oc.Href = g.href(rt)
	}
	return oc
}

func (g *gate) handleOwnerPage(w http.ResponseWriter, r *http.Request) {
	id, ok := g.ownerGuard(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
	if err := g.tmpl.ExecuteTemplate(w, "owner.html", g.pageData(id)); err != nil {
		log.Printf("render owner page: %v", err)
	}
}

func (g *gate) handleOwnerState(w http.ResponseWriter, r *http.Request) {
	id, ok := g.ownerGuard(w, r)
	if !ok {
		return
	}
	noteFrom(r.Context()).Skip = true // the page refreshes this every few seconds
	st := ownerState{Me: id.Login, Host: g.host, Network: g.network,
		Containers: []ownerContainer{}}
	for _, c := range g.reg.allContainers() {
		if len(c.Ports) == 0 {
			continue // no exposed ports, so there is nothing to proxy to
		}
		st.Containers = append(st.Containers, g.ownerContainer(c))
	}
	writeJSON(w, http.StatusOK, st)
}

type setRequest struct {
	Port     int        `json:"port"`      // 0 means the container's only exposed port
	RootPort int        `json:"root_port"` // 0 picks one
	Mode     accessMode `json:"mode"`      // private, tailnet, people or public
	People   string     `json:"people"`    // logins and *@domain entries, used when mode is people
}

func (g *gate) handleOwnerSet(w http.ResponseWriter, r *http.Request) {
	id, ok := g.ownerGuard(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	note := noteFrom(r.Context())
	note.App = name
	c, found := g.reg.container(name)
	if !found {
		note.Decision = "not_found"
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no running container named %q", name)})
		return
	}
	var req setRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body: " + err.Error()})
		return
	}
	bad := func(msg string) { writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg}) }
	if !req.Mode.valid() {
		bad("mode must be private, tailnet, people or public")
		return
	}
	if req.Port < 0 || req.Port > 65535 {
		bad("port must be between 1 and 65535, or 0 to choose automatically")
		return
	}
	rootPort, msg := g.pickRootPort(name, req.RootPort, req.Mode)
	if msg != "" {
		bad(msg)
		return
	}
	people, err := parsePeople(req.People)
	if err != nil {
		bad(err.Error())
		return
	}
	if req.Mode == modePeople && len(people) == 0 {
		bad("add at least one login or *@domain, or choose a different option")
		return
	}
	if req.Mode != modePeople {
		people = nil
	}

	prev, hadPrev := g.store.app(name)
	_, prevMode := c.settings(prev, hadPrev)
	cfg := appConfig{Port: req.Port, RootPort: rootPort, Mode: req.Mode, People: people, UpdatedBy: id.Login, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
	// A wrong port breaks the app without any warning, so check something
	// answers there before saving. Containers the gateway cannot reach yet are skipped.
	if eff, _ := c.settings(cfg, true); eff > 0 && c.attached() && g.probe != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		err := g.probe(ctx, c.IP, eff)
		cancel()
		if err != nil {
			note.Decision, note.Reason = "deny", fmt.Sprintf("nothing answered on port %d", eff)
			msg := fmt.Sprintf("Nothing is listening on port %d inside %q. Use the port the app listens on inside the container, not a published host port.", eff, name)
			if len(c.Ports) > 0 {
				msg += " Detected ports: " + joinInts(c.Ports) + "."
			}
			bad(msg)
			return
		}
	}
	if err := g.store.setApp(name, cfg); err != nil {
		log.Printf("owner: saving %s: %v", name, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save: " + err.Error()})
		return
	}
	g.reg.rebuild()
	g.alog.owner(id, "set", name, fmt.Sprintf("access: %s -> %s, people: %s, port: %d, gateway port: %d", prevMode, req.Mode, strings.Join(people, ","), req.Port, rootPort))
	note.Decision = "allow"
	writeJSON(w, http.StatusOK, g.ownerContainer(c))
}

func (g *gate) handleOwnerReset(w http.ResponseWriter, r *http.Request) {
	id, ok := g.ownerGuard(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	note := noteFrom(r.Context())
	note.App = name
	c, found := g.reg.container(name)
	if !found {
		note.Decision = "not_found"
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no running container named %q", name)})
		return
	}
	if err := g.store.deleteApp(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save: " + err.Error()})
		return
	}
	g.reg.rebuild()
	g.alog.owner(id, "reset", name, "back to private")
	note.Decision = "allow"
	writeJSON(w, http.StatusOK, g.ownerContainer(c))
}

// pickRootPort chooses the gateway port an app is served on. Funnel only
// listens on 443, 8443 and 10000, and 443 is the portal, so a public app gets
// 8443 or 10000 (chosen for it if it asks for anything else). Every other app
// gets the first free port from 9001 unless the owner asked for one.
func (g *gate) pickRootPort(app string, want int, mode accessMode) (int, string) {
	public := mode == modePublic
	if want != 0 && (!public || want == 8443 || want == 10000) {
		switch {
		case want < 1024 || want > 65535:
			return 0, "The gateway port must be between 1024 and 65535, or 0 to pick one."
		}
		if other := g.store.portUser(want, app); other != "" {
			return 0, fmt.Sprintf("Gateway port %d is already used by %q.", want, other)
		}
		return want, ""
	}
	candidates := []int{8443, 10000}
	if !public {
		candidates = candidates[:0]
		for p := 9001; p < 9100; p++ {
			candidates = append(candidates, p)
		}
	}
	for _, p := range candidates {
		if g.store.portUser(p, app) == "" {
			return p, ""
		}
	}
	return 0, "No gateway port is free. A public app can only use 8443 or 10000."
}

// dialProbe reports whether something accepts TCP connections at ip:port.
func dialProbe(ctx context.Context, ip string, port int) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return conn.Close()
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}
