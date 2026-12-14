package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// container is one running container as Docker reports it.
type container struct {
	Name     string
	ID       string
	Image    string
	IP       string   // address on the gateway's network, empty when not attached
	Networks []string // every network the container is on
	Ports    []int    // TCP ports the image exposes or publishes
}

func (c *container) attached() bool { return c.IP != "" }

// settings works out the port and mode in effect. A container with no saved
// choice is private, so nothing is ever shared by accident.
func (c *container) settings(cfg appConfig, has bool) (port int, mode accessMode) {
	mode = modePrivate
	if has && cfg.Mode.valid() {
		mode, port = cfg.Mode, cfg.Port
	}
	if port == 0 && len(c.Ports) == 1 {
		port = c.Ports[0]
	}
	return port, mode
}

// registry holds the containers and the routes built from them.
type registry struct {
	mu     sync.RWMutex
	inv    map[string]*container
	routes map[string]*route
	store  *store
	subs   []func()
}

func newRegistry(store *store) *registry {
	return &registry{store: store, inv: map[string]*container{}, routes: map[string]*route{}}
}

// subscribe registers a function run (on its own goroutine) after every change.
func (r *registry) subscribe(fn func()) {
	r.mu.Lock()
	r.subs = append(r.subs, fn)
	r.mu.Unlock()
}

// update replaces the container list and rebuilds the routes.
func (r *registry) update(inv map[string]*container) {
	r.mu.Lock()
	r.inv = inv
	r.mu.Unlock()
	r.rebuild()
}

// rebuild recomputes the routes. The owner page calls it after every change so
// the new rule applies at once.
func (r *registry) rebuild() {
	r.mu.Lock()
	routes := make(map[string]*route, len(r.inv))
	for name, c := range r.inv {
		if !c.attached() {
			continue
		}
		cfg, has := r.store.app(name)
		if !has || cfg.RootPort == 0 {
			continue // nothing is exposed until the owner saves it
		}
		port, mode := c.settings(cfg, true)
		if port == 0 {
			continue
		}
		routes[name] = &route{Name: name, IP: c.IP, Port: port, RootPort: cfg.RootPort, Mode: mode, People: cfg.People, Image: c.Image}
	}
	prev := r.routes
	r.routes = routes
	subs := append([]func(){}, r.subs...)
	r.mu.Unlock()

	for _, fn := range subs {
		go fn()
	}
	for name, rt := range routes {
		if old, ok := prev[name]; !ok || old.target() != rt.target() || old.Mode != rt.Mode {
			log.Printf("route %s -> %s, access: %s", name, rt.target(), rt.Mode)
		}
	}
}

func (r *registry) get(name string) (*route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rt, ok := r.routes[name]
	return rt, ok
}

func (r *registry) container(name string) (*container, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.inv[name]
	return c, ok
}

// byRootPort returns the route served at the root of a gateway port.
func (r *registry) byRootPort(port int) (*route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rt := range r.routes {
		if rt.RootPort == port {
			return rt, true
		}
	}
	return nil, false
}

// allRoutes returns every route, sorted by name.
func (r *registry) allRoutes() []*route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*route, 0, len(r.routes))
	for _, rt := range r.routes {
		out = append(out, rt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// allContainers returns every running container, sorted by name.
func (r *registry) allContainers() []*container {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*container, 0, len(r.inv))
	for _, c := range r.inv {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// docker is a minimal client for the docker Engine API over its unix socket.
// It only ever sends GET requests.
type docker struct {
	client  *http.Client
	network string
	self    string // this container's own ID prefix, so the gateway never lists itself
}

func newDocker(socketPath, network string) *docker {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	}
	return &docker{client: &http.Client{Transport: tr}, network: network}
}

func (d *docker) get(ctx context.Context, path string, filters map[string][]string) (*http.Response, error) {
	b, _ := json.Marshal(filters)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path+"?"+url.Values{"filters": {string(b)}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("docker GET %s: %s", path, resp.Status)
	}
	return resp, nil
}

// containers lists every running container.
func (d *docker) containers(ctx context.Context) (map[string]*container, error) {
	resp, err := d.get(ctx, "/containers/json", map[string][]string{"status": {"running"}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var list []struct {
		ID    string `json:"Id"`
		Names []string
		Image string
		Ports []struct {
			PrivatePort int
			Type        string
		}
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode containers: %w", err)
	}
	out := map[string]*container{}
	for _, s := range list {
		if len(s.Names) == 0 || (d.self != "" && strings.HasPrefix(s.ID, d.self)) {
			continue
		}
		name := strings.TrimPrefix(s.Names[0], "/")
		c := &container{Name: name, ID: s.ID, Image: s.Image}
		for n, nw := range s.NetworkSettings.Networks {
			c.Networks = append(c.Networks, n)
			if n == d.network {
				c.IP = nw.IPAddress
			}
		}
		sort.Strings(c.Networks)
		seen := map[int]bool{}
		for _, p := range s.Ports {
			if (p.Type == "" || p.Type == "tcp") && p.PrivatePort > 0 && !seen[p.PrivatePort] {
				seen[p.PrivatePort] = true
				c.Ports = append(c.Ports, p.PrivatePort)
			}
		}
		sort.Ints(c.Ports)
		out[name] = c
	}
	return out, nil
}

func (d *docker) sync(ctx context.Context, reg *registry) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	inv, err := d.containers(ctx)
	if err != nil {
		return err
	}
	reg.update(inv)
	return nil
}

// watch keeps the registry in step with Docker. Any container or network event
// triggers a full resync, and a slow timer covers a missed event.
func (d *docker) watch(ctx context.Context, reg *registry) {
	poke := make(chan struct{}, 1)
	go func() {
		for ctx.Err() == nil {
			select {
			case poke <- struct{}{}:
			default:
			}
			resp, err := d.get(ctx, "/events", map[string][]string{
				"type":  {"container", "network"},
				"event": {"start", "die", "stop", "connect", "disconnect"},
			})
			if err == nil {
				dec := json.NewDecoder(resp.Body)
				for {
					var ev struct{}
					if err = dec.Decode(&ev); err != nil {
						break
					}
					select {
					case poke <- struct{}{}:
					default:
					}
				}
				resp.Body.Close()
			}
			if ctx.Err() != nil {
				return
			}
			log.Printf("docker event stream ended: %v (reconnecting)", err)
			time.Sleep(2 * time.Second)
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-poke:
			time.Sleep(150 * time.Millisecond) // let a burst such as a compose stack starting settle
			select {
			case <-poke:
			default:
			}
		}
		if err := d.sync(ctx, reg); err != nil && ctx.Err() == nil {
			log.Printf("docker sync failed: %v", err)
		}
	}
}
