package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// liveReq is a request that is being served right now. Authorization happens
// when a request starts, so a long lived one (a stream, a websocket) would
// otherwise carry on after the person's access was taken away.
type liveReq struct {
	app    string
	id     *identity
	cancel context.CancelFunc
}

type liveSet struct {
	mu sync.Mutex
	m  map[*liveReq]struct{}
}

func newLiveSet() *liveSet { return &liveSet{m: map[*liveReq]struct{}{}} }

func (l *liveSet) add(r *liveReq) {
	l.mu.Lock()
	l.m[r] = struct{}{}
	l.mu.Unlock()
}

func (l *liveSet) remove(r *liveReq) {
	l.mu.Lock()
	delete(l.m, r)
	l.mu.Unlock()
}

func (l *liveSet) snapshot() []*liveReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*liveReq, 0, len(l.m))
	for r := range l.m {
		out = append(out, r)
	}
	return out
}

// track registers an allowed request so it can be ended later. The returned
// function must be called when the request finishes.
func (g *gate) track(r *http.Request, app string, id *identity) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	lr := &liveReq{app: app, id: id, cancel: cancel}
	g.live.add(lr)
	return r.WithContext(ctx), func() {
		g.live.remove(lr)
		cancel()
	}
}

// revalidate runs whenever the set of routes or their rules changes. It checks
// every open request against the rules as they are now and ends the ones that
// would be refused. Anyone turned away this way gets the normal 403 the next
// time they ask. The change is written to the audit log.
func (g *gate) revalidate() {
	kicked := map[string][]string{}
	for _, lr := range g.live.snapshot() {
		if rt, ok := g.reg.get(lr.app); ok {
			if g.authorize(rt, lr.id) {
				continue
			}
		}
		lr.cancel()
		who := "anonymous guest"
		if !lr.id.Guest {
			who = lr.id.Login
		}
		kicked[lr.app] = append(kicked[lr.app], who)
	}
	for app, who := range kicked {
		sort.Strings(who)
		g.alog.owner(nil, "kicked", app, fmt.Sprintf("ended %d open connections no longer allowed: %s", len(who), strings.Join(dedupe(who), ", ")))
	}
}

func dedupe(s []string) []string {
	out := s[:0:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}
