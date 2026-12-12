package core

import (
	"net"
	"net/http"
	"time"
)

// NetReport is the result of "Check the connection": what kind of network we are behind and
// whether people elsewhere on the internet can reach us directly.
type NetReport struct {
	Running bool   `json:"running"`
	Done    bool   `json:"done"`
	Mailbox bool   `json:"mailbox"` // the address exchange server answers
	MS      int    `json:"ms"`      // ... within this many milliseconds
	UDP     bool   `json:"udp"`     // STUN answers (UDP gets out)
	Ext     string `json:"ext"`     // our public address as the outside sees it
	NAT     string `json:"nat"`     // open | cone | symmetric
	CGNAT   bool   `json:"cgnat"`   // the provider shares one public address between customers
	IPv6    bool   `json:"ipv6"`
	UPnP    bool   `json:"upnp"`    // the router can open ports for us
	Verdict string `json:"verdict"` // ok | v6 | nomailbox | noudp | cgnat | symmetric
}

// NetCheckStart runs the check in the background (see NetCheckGet).
func (h *Hub) NetCheckStart() {
	h.mu.Lock()
	if h.netRep.Running {
		h.mu.Unlock()
		return
	}
	h.netRep = NetReport{Running: true}
	h.mu.Unlock()
	go func() {
		r := runNetCheck()
		r.Done = true
		h.mu.Lock()
		h.netRep = r
		h.mu.Unlock()
	}()
}

func (h *Hub) NetCheckGet() NetReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.netRep
}

func runNetCheck() NetReport {
	var r NetReport
	done := make(chan struct{}, 3)
	// the address exchange server
	go func() {
		t0 := time.Now()
		resp, err := (&http.Client{Timeout: 6 * time.Second}).Get(rendezvousBase + "/pibu-netcheck/json?poll=1&since=1s")
		if err == nil {
			resp.Body.Close()
			r.Mailbox = resp.StatusCode < 300
			r.MS = int(time.Since(t0).Milliseconds())
		}
		done <- struct{}{}
	}()
	// STUN: what the outside sees, and whether the answer depends on who asks
	var routerExt string
	go func() {
		defer func() { done <- struct{}{} }()
		pc, err := net.ListenPacket("udp", ":0")
		if err != nil {
			return
		}
		defer pc.Close()
		refl := stunReflexive(pc, stunTargets(), 2500*time.Millisecond)
		if len(refl) == 0 {
			return
		}
		r.UDP, r.Ext = true, refl[0]
		ports := map[string]bool{}
		for _, a := range refl {
			if _, p, err := net.SplitHostPort(a); err == nil {
				ports[p] = true
			}
		}
		r.NAT = "cone"
		if len(ports) > 1 {
			r.NAT = "symmetric"
		}
		host, _, _ := net.SplitHostPort(r.Ext)
		for _, ip := range localAddrs() {
			if ip == host {
				r.NAT = "open" // the public address is on this very PC
			}
		}
	}()
	// the router
	go func() {
		defer func() { done <- struct{}{} }()
		if g := findIGD(1500 * time.Millisecond); g != nil {
			r.UPnP = true
			routerExt = g.externalIP()
		}
	}()
	for i := 0; i < 3; i++ {
		<-done
	}
	if ifs, err := net.Interfaces(); err == nil {
		for _, ifc := range ifs {
			if ifc.Flags&net.FlagUp == 0 {
				continue
			}
			as, _ := ifc.Addrs()
			for _, a := range as {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() == nil && n.IP.IsGlobalUnicast() && !n.IP.IsPrivate() {
					r.IPv6 = true
				}
			}
		}
	}
	// a router whose own "outside" address is private/shared (or differs from what STUN saw)
	// is itself behind the provider's NAT
	if ip := net.ParseIP(routerExt); ip != nil {
		host, _, _ := net.SplitHostPort(r.Ext)
		r.CGNAT = ip.IsPrivate() || isCGNAT(ip) || (r.UDP && host != "" && host != routerExt)
	}
	if h, _, err := net.SplitHostPort(r.Ext); err == nil {
		if ip := net.ParseIP(h); ip != nil && isCGNAT(ip) {
			r.CGNAT = true
		}
	}
	switch {
	case !r.Mailbox:
		r.Verdict = "nomailbox"
	case !r.UDP:
		r.Verdict = "noudp"
	case (r.CGNAT || r.NAT == "symmetric") && !r.IPv6:
		r.Verdict = map[bool]string{true: "cgnat", false: "symmetric"}[r.CGNAT]
		if r.NAT == "symmetric" && !r.CGNAT && r.UPnP {
			r.Verdict = "ok" // the router can open a port, so strictness does not matter
		}
	case r.CGNAT || r.NAT == "symmetric":
		r.Verdict = "v6"
	default:
		r.Verdict = "ok"
	}
	return r
}
