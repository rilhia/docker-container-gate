package main

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
)

// identity says who is calling. It is either a Tailscale user, worked out with
// WhoIs, or an anonymous guest who arrived over Funnel.
type identity struct {
	Guest       bool   // anonymous visitor, no Tailscale identity
	PublicAddr  string // a Funnel guest's address, empty otherwise
	Unresolved  string // set when the caller was on the tailnet but Tailscale could not say who it was
	Peer        string // the caller's address when Unresolved is set
	Login       string
	DisplayName string
	PicURL      string
	Node        string
}

func guestIdentity(addr string) *identity { return &identity{Guest: true, PublicAddr: addr} }

func (id *identity) authMode() string {
	if id.Guest {
		return "public-funnel"
	}
	return "tailnet"
}

func identityFromWhoIs(w *apitype.WhoIsResponse) *identity {
	id := &identity{}
	if w.UserProfile != nil {
		id.Login, id.DisplayName, id.PicURL = w.UserProfile.LoginName, w.UserProfile.DisplayName, w.UserProfile.ProfilePicURL
	}
	if w.Node != nil {
		id.Node = w.Node.ComputedName
		if id.Node == "" {
			id.Node = strings.TrimSuffix(w.Node.Name, ".")
		}
	}
	return id
}

// accessMode is who may open an app.
type accessMode string

const (
	modePrivate accessMode = "private" // the node owner only, the default
	modeTailnet accessMode = "tailnet" // any signed in Tailscale user
	modePeople  accessMode = "people"  // the Tailscale users listed
	modePublic  accessMode = "public"  // anyone, including anonymous Funnel visitors
)

func (m accessMode) valid() bool {
	return m == modePrivate || m == modeTailnet || m == modePeople || m == modePublic
}

// parsePeople turns "alice@example.com, *@example.com" into a clean list.
// An entry is a login or *@domain. Anything else is refused, so a typo can
// never widen access.
func parsePeople(s string) ([]string, error) {
	var out []string
	for _, t := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t' }) {
		p := strings.ToLower(t)
		domain := strings.HasPrefix(p, "*@") && len(p) > 2 && !strings.ContainsAny(p[2:], "@*")
		login := strings.Count(p, "@") == 1 && !strings.HasPrefix(p, "@") && !strings.HasSuffix(p, "@") && !strings.Contains(p, "*")
		if !domain && !login {
			return nil, fmt.Errorf("%q is not a login like alice@example.com or a domain like *@example.com", t)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func personMatches(entry, login string) bool {
	login = strings.ToLower(login)
	if strings.HasPrefix(entry, "*@") {
		return strings.HasSuffix(login, entry[1:])
	}
	return login == entry
}

// route is one container the gateway can proxy to.
type route struct {
	Name     string
	IP       string
	Port     int
	RootPort int
	Mode     accessMode
	People   []string
	Image    string
}

func (rt *route) target() string { return fmt.Sprintf("%s:%d", rt.IP, rt.Port) }

// allows applies the app's own rule. Guests only ever get public apps.
func (rt *route) allows(id *identity) bool {
	switch rt.Mode {
	case modePublic:
		return true
	case modeTailnet:
		return !id.Guest
	case modePeople:
		if id.Guest {
			return false
		}
		for _, p := range rt.People {
			if personMatches(p, id.Login) {
				return true
			}
		}
	}
	return false
}

// badge is the short label on an app card.
func (rt *route) badge() string {
	switch rt.Mode {
	case modePublic:
		return "Everyone (public)"
	case modeTailnet:
		return "All Tailscale users"
	case modePeople:
		return "Specific people"
	}
	return "Node owner only"
}

// ownerFromStatus finds the user who owns this node. A node started with a
// tagged key has no owner, so the result is empty and nobody can use the owner page.
func ownerFromStatus(st *ipnstate.Status) string {
	if st == nil || st.Self == nil || (st.Self.Tags != nil && st.Self.Tags.Len() > 0) {
		return ""
	}
	up, ok := st.User[st.Self.UserID]
	if !ok || up.LoginName == "tagged-devices" {
		return ""
	}
	return up.LoginName
}

// hostSet holds the Host header values the owner page accepts. Checking it
// stops DNS rebinding, where a hostile site points its own name at the
// gateway's tailnet address and then talks to it as the visitor.
type hostSet map[string]bool

func newHostSet(fqdn string, ips []netip.Addr) hostSet {
	h := hostSet{}
	if fqdn = strings.ToLower(strings.TrimSuffix(fqdn, ".")); fqdn != "" {
		h[fqdn] = true
		if short, _, ok := strings.Cut(fqdn, "."); ok {
			h[short] = true
		}
	}
	for _, ip := range ips {
		h[ip.String()] = true
	}
	return h
}

func (h hostSet) allows(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(host, "[") { // IPv6 literal
		end := strings.Index(host, "]")
		return end > 0 && h[host[1:end]]
	}
	if strings.Count(host, ":") == 1 {
		host = host[:strings.LastIndex(host, ":")]
	}
	return h[host]
}
