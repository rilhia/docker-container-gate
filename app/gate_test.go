package main

import (
	"bufio"
	"context"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"tailscale.com/client/tailscale/apitype"
	"testing"
	"time"

	"tailscale.com/ipn"
)

var (
	owner = &identity{Login: "richard@x.com", Node: "mac"}
	alice = &identity{Login: "alice@x.com", Node: "alices-laptop"}
	bob   = &identity{Login: "bob@y.com", Node: "bobs-laptop"}
)

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// env is a gateway in front of a test backend. Who is calling is set with
// e.id, which stands in for the Tailscale identity lookup.
type testEnv struct {
	g      *gate
	srv    *httptest.Server // the portal and owner page
	appSrv *httptest.Server // stands in for the app's own gateway port
	store  *store
	log    *syncBuf
	id     *identity
	ip     string
	port   int
}

func hostPort(t *testing.T, raw string) (string, int) {
	t.Helper()
	u, _ := url.Parse(raw)
	h, p, _ := net.SplitHostPort(u.Host)
	n, _ := strconv.Atoi(p)
	return h, n
}

func newEnv(t *testing.T, backend http.Handler, hosts hostSet) *testEnv {
	t.Helper()
	if backend == nil {
		backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Seen-Path", r.URL.Path)
			w.Header().Set("X-Seen-User", r.Header.Get("X-Tailscale-User"))
			w.Write([]byte("hello"))
		})
	}
	be := httptest.NewServer(backend)
	t.Cleanup(be.Close)
	ip, port := hostPort(t, be.URL)
	e := &testEnv{ip: ip, port: port, log: &syncBuf{}, id: owner}
	var err error
	if e.store, err = openStore(filepath.Join(t.TempDir(), "store.json")); err != nil {
		t.Fatal(err)
	}
	reg := newRegistry(e.store)
	reg.update(map[string]*container{
		"web":   {Name: "web", Image: "nginx", IP: ip, Ports: []int{port}},
		"loose": {Name: "loose", Image: "redis", Ports: []int{6379}, Networks: []string{"bridge"}},
		"quiet": {Name: "quiet", Image: "busybox", IP: ip},
	})
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(reg, nil, tmpl)
	g.store, g.network, g.host = e.store, "gate-net", "gate.tail1234.ts.net"
	g.owner = "richard@x.com"
	g.hosts = hosts
	g.alog = newAccessLog(e.log)
	e.g = g
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Replace the Tailscale lookup with the identity under test.
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, e.id))
		g.alog.middleware(g.routes()).ServeHTTP(w, r)
	}))
	t.Cleanup(e.srv.Close)
	e.appSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, e.id))
		g.alog.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rt, ok := g.reg.get("web")
			if !ok {
				http.Error(w, "not exposed", http.StatusNotFound)
				return
			}
			g.serveApp(w, r, rt)
		})).ServeHTTP(w, r)
	}))
	t.Cleanup(e.appSrv.Close)
	return e
}

func (e *testEnv) do(t *testing.T, method, path, body string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	base := e.srv.URL
	if strings.HasPrefix(path, "/apps/web") { // only a label in these tests: the web app is really reached on its own test server
		base, path = e.appSrv.URL, "/"+strings.TrimPrefix(strings.TrimPrefix(path, "/apps/web"), "/")
	}
	req, _ := http.NewRequest(method, base+path, rd)
	if method != http.MethodGet {
		req.Header.Set(ownerHeader, "1")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// set saves an app's rule through the owner page, as the owner.
func (e *testEnv) set(t *testing.T, mode accessMode, people string) {
	t.Helper()
	prev := e.id
	e.id = owner
	body := `{"mode":"` + string(mode) + `","people":"` + people + `","port":` + strconv.Itoa(e.port) + `}`
	st, out, _ := e.do(t, "POST", "/owner/api/apps/web", body, nil)
	e.id = prev
	if st != 200 {
		t.Fatalf("set %s %q: %d %s", mode, people, st, out)
	}
}

func (e *testEnv) open(t *testing.T, as *identity, path string) int {
	t.Helper()
	prev := e.id
	e.id = as
	defer func() { e.id = prev }()
	st, _, _ := e.do(t, "GET", path, "", nil)
	return st
}

// ---- who may open what ----

func TestParsePeople(t *testing.T) {
	got, err := parsePeople("Alice@X.com, *@y.com;alice@x.com\nbob@z.com")
	if err != nil || strings.Join(got, "|") != "alice@x.com|*@y.com|bob@z.com" {
		t.Fatalf("got %v %v", got, err)
	}
	for _, bad := range []string{"alice", "*", "*@", "@x.com", "a*@x.com", "*@*.com", "a@b@c.com", "*.x.com"} {
		if _, err := parsePeople(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestAllows(t *testing.T) {
	guest := guestIdentity("1.2.3.4")
	cases := []struct {
		name string
		rt   route
		id   *identity
		want bool
	}{
		{"private shuts out a tailnet user", route{Mode: modePrivate}, alice, false},
		{"tailnet lets a user in", route{Mode: modeTailnet}, alice, true},
		{"tailnet shuts out a guest", route{Mode: modeTailnet}, guest, false},
		{"public lets a guest in", route{Mode: modePublic}, guest, true},
		{"people lets a listed login in", route{Mode: modePeople, People: []string{"alice@x.com"}}, alice, true},
		{"people shuts out an unlisted login", route{Mode: modePeople, People: []string{"alice@x.com"}}, bob, false},
		{"domain wildcard matches", route{Mode: modePeople, People: []string{"*@y.com"}}, bob, true},
		{"domain wildcard needs the whole domain", route{Mode: modePeople, People: []string{"*@y.com"}}, &identity{Login: "eve@evil-y.com"}, false},
		{"domain wildcard ignores a subdomain", route{Mode: modePeople, People: []string{"*@y.com"}}, &identity{Login: "eve@sub.y.com"}, false},
		{"people shuts out a guest", route{Mode: modePeople, People: []string{"*@y.com"}}, guest, false},
		{"an empty mode is private", route{}, alice, false},
	}
	for _, c := range cases {
		if got := c.rt.allows(c.id); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestIsOwner(t *testing.T) {
	g := &gate{owner: "Richard@x.com"}
	for id, want := range map[*identity]bool{
		owner: true, alice: false, guestIdentity(""): false, {}: false, nil: false,
	} {
		if got := g.isOwner(id); got != want {
			t.Errorf("%+v: got %v", id, got)
		}
	}
	if (&gate{}).isOwner(&identity{}) || (&gate{}).isOwner(alice) {
		t.Error("a node with no owner has no owner page")
	}
}

func TestHostSet(t *testing.T) {
	h := newHostSet("gate.tail1234.ts.net.", []netip.Addr{netip.MustParseAddr("100.64.0.1")})
	for host, want := range map[string]bool{
		"gate.tail1234.ts.net": true, "GATE.tail1234.ts.net:443": true, "gate": true, "100.64.0.1": true,
		"evil.com": false, "gate.evil.com": false, "": false,
	} {
		if got := h.allows(host); got != want {
			t.Errorf("%q: got %v", host, got)
		}
	}
}

// ---- the gateway end to end ----

func TestNothingIsExposedUntilSaved(t *testing.T) {
	e := newEnv(t, nil, nil)
	for _, id := range []*identity{owner, alice, guestIdentity("9.9.9.9")} {
		if st := e.open(t, id, "/apps/web/"); st != 404 {
			t.Errorf("%+v on an unsaved container: %d", id, st)
		}
	}
	e.set(t, modePrivate, "")
	if st := e.open(t, alice, "/apps/web/"); st != 403 {
		t.Errorf("tailnet user on a private app: %d", st)
	}
	if st := e.open(t, guestIdentity("9.9.9.9"), "/apps/web/"); st != 403 {
		t.Errorf("guest on a private app: %d", st)
	}
	if st := e.open(t, owner, "/apps/web/"); st != 200 {
		t.Errorf("owner on a private app: %d", st)
	}
}

func TestModesThroughTheOwnerPage(t *testing.T) {
	e := newEnv(t, nil, nil)
	guest := guestIdentity("9.9.9.9")
	check := func(label string, id *identity, want int) {
		t.Helper()
		if st := e.open(t, id, "/apps/web/"); st != want {
			t.Errorf("%s: got %d want %d", label, st, want)
		}
	}
	e.set(t, modeTailnet, "")
	check("tailnet, alice", alice, 200)
	check("tailnet, guest", guest, 403)
	e.set(t, modePeople, "alice@x.com, *@y.com")
	check("people, alice", alice, 200)
	check("people, bob at y.com", bob, 200)
	check("people, stranger", &identity{Login: "eve@z.com"}, 403)
	check("people, guest", guest, 403)
	e.set(t, modePublic, "")
	check("public, guest", guest, 200)
	check("public, stranger", &identity{Login: "eve@z.com"}, 200)
}

func TestPublicVisitorsAreAlwaysGuests(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.set(t, modePublic, "")
	// The proxy tells the app who is calling, and a guest has no login.
	prev := e.id
	e.id = guestIdentity("9.9.9.9")
	_, _, h := e.do(t, "GET", "/apps/web/", "", map[string]string{"X-Tailscale-User": "richard@x.com"})
	e.id = prev
	if got := h.Get("X-Seen-User"); got != "" {
		t.Errorf("a guest must not carry a spoofed identity to the app, got %q", got)
	}
	// And a guest can never use the owner page, whatever they claim.
	e.id = guestIdentity("9.9.9.9")
	if st, _, _ := e.do(t, "GET", "/owner", "", nil); st != 403 {
		t.Errorf("guest on the owner page: %d", st)
	}
	e.id = owner
}

func TestFunnelConnectionIsAGuest(t *testing.T) {
	g := &gate{whois: func(context.Context, string) (*apitype.WhoIsResponse, error) {
		t.Fatal("WhoIs must not be asked for Funnel")
		return nil, nil
	}}
	conn := &ipn.FunnelConn{Src: netip.MustParseAddrPort("203.0.113.9:5555")}
	ctx := connContext(context.Background(), conn)
	r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	id := g.identify(r)
	if !id.Guest || id.PublicAddr != "203.0.113.9" || id.Login != "" {
		t.Errorf("got %+v", id)
	}
}

func TestUnidentifiedCallerIsAGuest(t *testing.T) {
	g := &gate{whois: func(context.Context, string) (*apitype.WhoIsResponse, error) { return nil, io.ErrUnexpectedEOF }}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "100.64.0.9:1234"
	id := g.identify(r)
	if !id.Guest || id.Unresolved == "" || id.Peer != "100.64.0.9" {
		t.Errorf("got %+v", id)
	}
}

func TestProxyPassesTheRealLogin(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.set(t, modeTailnet, "")
	e.id = alice
	st, body, h := e.do(t, "GET", "/apps/web/deep/page", "", map[string]string{"X-Tailscale-User": "forged@x.com"})
	e.id = owner
	if st != 200 || body != "hello" {
		t.Fatalf("%d %q", st, body)
	}
	if h.Get("X-Seen-Path") != "/deep/page" {
		t.Errorf("the path should arrive unchanged, got %q", h.Get("X-Seen-Path"))
	}
	if h.Get("X-Seen-User") != "alice@x.com" {
		t.Errorf("the app should see the real login, got %q", h.Get("X-Seen-User"))
	}
}

func TestHomePageShowsOnlyWhatYouMayOpen(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.id = alice
	_, body, _ := e.do(t, "GET", "/", "", nil)
	if strings.Contains(body, ":9001/") || !strings.Contains(body, "alice@x.com") {
		t.Errorf("alice should see her identity and no apps:\n%s", body)
	}
	e.set(t, modeTailnet, "")
	e.id = alice
	_, body, _ = e.do(t, "GET", "/", "", nil)
	if !strings.Contains(body, "https://gate.tail1234.ts.net:9001/") {
		t.Error("alice should now see the app, linked to its own gateway port")
	}
	e.id = owner
	_, body, _ = e.do(t, "GET", "/", "", nil)
	if !strings.Contains(body, "Node owner") || !strings.Contains(body, `href="/owner"`) {
		t.Error("the owner should see their role and the owner page link")
	}
}

// ---- taking access away ----

func TestNarrowingTurnsOthersAway(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.set(t, modeTailnet, "")
	if st := e.open(t, bob, "/apps/web/"); st != 200 {
		t.Fatal(st)
	}
	for _, c := range []struct {
		mode   accessMode
		people string
	}{{modePeople, "alice@x.com"}, {modePeople, "*@z.com"}, {modePrivate, ""}} {
		e.set(t, c.mode, c.people)
		for _, p := range []string{"/apps/web/", "/apps/web/deep/asset.js"} {
			if st := e.open(t, bob, p); st != 403 {
				t.Errorf("%s %q: bob got %d on %s", c.mode, c.people, st, p)
			}
		}
	}
	e.set(t, modePeople, "alice@x.com")
	if st := e.open(t, alice, "/apps/web/"); st != 200 {
		t.Errorf("alice: %d", st)
	}
}

// What an app says about caching must not let a browser serve a copy to
// someone who is no longer allowed. Every request has to come back here.
func TestBrowsersMustAskTheGatewayEveryTime(t *testing.T) {
	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nostore":
			w.Header().Set("Cache-Control", "no-store")
		default:
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.Header().Set("Expires", "Wed, 01 Jan 2031 00:00:00 GMT")
			w.Header().Set("ETag", `"v1"`)
		}
		w.Write([]byte("secret"))
	}), nil)
	e.set(t, modeTailnet, "")
	_, _, h := e.do(t, "GET", "/apps/web/app.js", "", nil)
	cc := h.Get("Cache-Control")
	if !strings.Contains(cc, "no-cache") || strings.Contains(cc, "max-age") || strings.Contains(cc, "public") {
		t.Errorf("Cache-Control = %q", cc)
	}
	if h.Get("Expires") != "" || h.Get("ETag") != `"v1"` {
		t.Errorf("Expires %q ETag %q", h.Get("Expires"), h.Get("ETag"))
	}
	if _, _, h := e.do(t, "GET", "/apps/web/nostore", "", nil); h.Get("Cache-Control") != "no-store" {
		t.Errorf("no-store should be kept, got %q", h.Get("Cache-Control"))
	}
}

func TestTurnedAwayBrowsersAreToldToForget(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.set(t, modePrivate, "")
	e.id = bob
	st, _, h := e.do(t, "GET", "/apps/web/", "", nil)
	if st != 403 || h.Get("Clear-Site-Data") != `"cache"` || !strings.Contains(h.Get("Cache-Control"), "no-store") {
		t.Errorf("%d %v", st, h)
	}
}

// Changing who may open an app ends the open connections of anyone no longer
// allowed, such as a live stream, and leaves the others alone.
func TestRevokingAccessEndsOpenConnections(t *testing.T) {
	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
				w.Write([]byte("tick\n"))
				fl.Flush()
			}
		}
	}), nil)
	e.set(t, modeTailnet, "")
	open := func(as *identity) *bufio.Reader {
		e.id = as
		resp, err := http.Get(e.appSrv.URL + "/stream")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		r := bufio.NewReader(resp.Body)
		if line, err := r.ReadString('\n'); err != nil || line != "tick\n" {
			t.Fatalf("stream did not start: %q %v", line, err)
		}
		return r
	}
	rb, ra := open(bob), open(alice)
	e.id = owner
	e.set(t, modePeople, "alice@x.com")

	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := rb.ReadString('\n'); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("bob's stream was still open after his access was removed")
	}
	if line, err := ra.ReadString('\n'); err != nil || line != "tick\n" {
		t.Fatalf("alice should still be connected: %q %v", line, err)
	}
	time.Sleep(50 * time.Millisecond)
	if !strings.Contains(e.log.String(), "kicked") {
		t.Error("the disconnection is not in the log")
	}
}

// ---- the owner page ----

func TestOwnerPageIsForOwnersOnly(t *testing.T) {
	e := newEnv(t, nil, nil)
	for _, id := range []*identity{alice, guestIdentity("9.9.9.9")} {
		e.id = id
		for _, p := range []string{"/owner", "/owner/api/state"} {
			if st, _, _ := e.do(t, "GET", p, "", nil); st != 403 {
				t.Errorf("%+v on %s: %d", id, p, st)
			}
		}
		if st, _, _ := e.do(t, "POST", "/owner/api/apps/web", `{"mode":"public"}`, nil); st != 403 {
			t.Errorf("%+v could change an app: %d", id, st)
		}
	}
	e.id = owner
	if st, body, _ := e.do(t, "GET", "/owner", "", nil); st != 200 || !strings.Contains(body, "Owner page") {
		t.Errorf("owner: %d", st)
	}
}

func TestOwnerPageProtections(t *testing.T) {
	e := newEnv(t, nil, hostSet{"gate.tail1234.ts.net": true})
	body := `{"mode":"public"}`
	cases := []struct {
		name string
		hdr  map[string]string
		body string
	}{
		{"no custom header", map[string]string{ownerHeader: ""}, body},
		{"wrong content type", map[string]string{"Content-Type": "text/plain"}, body},
		{"cross site", map[string]string{"Sec-Fetch-Site": "cross-site"}, body},
		{"foreign origin", map[string]string{"Origin": "https://evil.example"}, body},
	}
	for _, c := range cases {
		if st, _, _ := e.do(t, "POST", "/owner/api/apps/web", c.body, c.hdr); st != 403 {
			t.Errorf("%s: %d", c.name, st)
		}
	}
	// The test server's Host is 127.0.0.1:port, which is not an allowed name.
	if st, _, _ := e.do(t, "GET", "/owner", "", nil); st != 403 {
		t.Errorf("unexpected Host should be refused: %d", st)
	}
	if got, _ := e.store.app("web"); got.Mode != "" {
		t.Error("nothing should have been saved")
	}
}

func TestOwnerPageValidation(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.g.probe = dialProbe
	bad := []string{
		`{"mode":"everyone"}`,
		`{"mode":"people","people":""}`,
		`{"mode":"people","people":"not a login"}`,
		`{"mode":"public","port":70000}`,
		`{"mode":"public","extra":1}`,
		`{"mode":"public","port":1}`, // nothing listens on port 1
	}
	for _, b := range bad {
		if st, _, _ := e.do(t, "POST", "/owner/api/apps/web", b, nil); st != 400 {
			t.Errorf("%s: %d", b, st)
		}
	}
	if st, _, _ := e.do(t, "POST", "/owner/api/apps/nope", `{"mode":"public"}`, nil); st != 404 {
		t.Errorf("unknown container: %d", st)
	}
}

func TestOwnerStateAndReset(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.g.probe = dialProbe
	e.set(t, modePeople, "alice@x.com")
	_, out, _ := e.do(t, "GET", "/owner/api/state", "", nil)
	for _, want := range []string{`"web"`, `"people"`, `alice@x.com`, "docker network connect gate-net loose"} {
		if !strings.Contains(out, want) {
			t.Errorf("state is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"quiet"`) {
		t.Error("a container with no exposed ports should not be listed")
	}
	if st, _, _ := e.do(t, "DELETE", "/owner/api/apps/web", "", nil); st != 200 {
		t.Fatal(st)
	}
	if st := e.open(t, alice, "/apps/web/"); st != 404 {
		t.Errorf("after a reset the app is no longer exposed: %d", st)
	}
}

// ---- the store ----

func TestStoreSurvivesRestartAndBadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	s, _ := openStore(path)
	if err := s.setApp("web", appConfig{Mode: modePeople, People: []string{"a@b.com"}}); err != nil {
		t.Fatal(err)
	}
	s2, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := s2.app("web"); !ok || c.Mode != modePeople || c.People[0] != "a@b.com" {
		t.Errorf("got %+v %v", c, ok)
	}
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	s3, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s3.app("web"); ok {
		t.Error("a bad file should start empty")
	}
	if m, _ := filepath.Glob(path + ".corrupt-*"); len(m) != 1 {
		t.Errorf("the bad file should be moved aside, found %v", m)
	}
}

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o600) }

// ---- apps on their own gateway port ----

// An app is given its own gateway port, served at the root with the same rules.
func TestAppsGetTheirOwnPorts(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.set(t, modeTailnet, "")
	if rt, ok := e.g.reg.get("web"); !ok || rt.RootPort != 9001 || e.g.href(rt) != "https://gate.tail1234.ts.net:9001/" {
		t.Fatalf("route %+v", rt)
	}
	if rt, _ := e.g.reg.byRootPort(9001); rt == nil || rt.Name != "web" {
		t.Error("the port should find the app")
	}
	// The app sees the path as the visitor sent it, with nothing stripped.
	_, _, h := e.do(t, "GET", "/apps/web/deep/page", "", nil)
	if h.Get("X-Seen-Path") != "/deep/page" {
		t.Errorf("app saw %q", h.Get("X-Seen-Path"))
	}
}

func TestGatewayPortChoice(t *testing.T) {
	e := newEnv(t, nil, nil)
	p := `,"port":` + strconv.Itoa(e.port)
	post := func(body string) (int, string) {
		st, out, _ := e.do(t, "POST", "/owner/api/apps/web", body, nil)
		return st, out
	}
	for _, b := range []string{`{"mode":"tailnet","root_port":80` + p + `}`, `{"mode":"tailnet","root_port":70000` + p + `}`} {
		if st, _ := post(b); st != 400 {
			t.Errorf("%s: %d", b, st)
		}
	}
	// A public app gets a Funnel port, whatever was asked for.
	if st, out := post(`{"mode":"public","root_port":9005` + p + `}`); st != 200 || !strings.Contains(out, `"root_port":8443`) {
		t.Errorf("public: %d %s", st, out)
	}
	// An owner can choose a port for the others, and nobody can take it from another app.
	if st, out := post(`{"mode":"tailnet","root_port":9050` + p + `}`); st != 200 || !strings.Contains(out, `"root_port":9050`) {
		t.Errorf("chosen port: %d %s", st, out)
	}
	if port, msg := e.g.pickRootPort("other", 9050, modeTailnet); port != 0 || !strings.Contains(msg, "already used") {
		t.Errorf("got %d %q", port, msg)
	}
	if port, _ := e.g.pickRootPort("other", 0, modeTailnet); port != 9001 {
		t.Errorf("automatic port %d", port)
	}
	if port, _ := e.g.pickRootPort("other", 0, modePublic); port != 8443 {
		t.Errorf("automatic public port %d", port)
	}
}

// Listeners follow the routes: opened for an app with a port, reopened when it
// becomes public, and closed when the port is removed.
func TestRootPortListeners(t *testing.T) {
	e := newEnv(t, nil, nil)
	var mu sync.Mutex
	var calls []string
	rp := newRootPorts(e.g.reg, func(port int, public bool) (net.Listener, error) {
		mu.Lock()
		calls = append(calls, strconv.Itoa(port)+" public="+strconv.FormatBool(public))
		mu.Unlock()
		return net.Listen("tcp", "127.0.0.1:0")
	}, func(int) http.Handler { return http.NotFoundHandler() })
	save := func(mode accessMode, root int) {
		e.store.setApp("web", appConfig{Port: e.port, RootPort: root, Mode: mode})
		e.g.reg.rebuild()
		rp.sync()
	}
	save(modeTailnet, 9001)
	save(modeTailnet, 9001) // unchanged, nothing reopened
	save(modePublic, 8443)
	save(modePublic, 0)
	mu.Lock()
	got := strings.Join(calls, ", ")
	mu.Unlock()
	if want := "9001 public=false, 8443 public=true"; got != want {
		t.Errorf("listeners opened: %q, want %q", got, want)
	}
	if len(rp.open) != 0 {
		t.Errorf("all listeners should be closed, %d left", len(rp.open))
	}
	// A listener that cannot open is reported, and tried again on the next change.
	rp.listen = func(int, bool) (net.Listener, error) { return nil, io.ErrClosedPipe }
	save(modeTailnet, 9002)
	if rp.err(9002) == "" {
		t.Error("the failure should be reported to the owner page")
	}
}
