package core

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- manifest ----------

type fileEntry struct {
	P  string `json:"p"`
	S  int64  `json:"s"`
	id string
}

type manifest struct {
	Av    *Avatar     `json:"av,omitempty"`
	Name  string      `json:"name"`
	Files []fileEntry `json:"files"`
	Total int64       `json:"total"`
	Kind  string      `json:"kind,omitempty"` // "text" = a text message instead of files
	Text  string      `json:"text,omitempty"`
	ID    string      `json:"id,omitempty"`  // message id, lets the receiver drop duplicates
	Bio   string      `json:"bio,omitempty"` // "about me" of the sender
	Re    string      `json:"re,omitempty"`  // text message: id of the message it answers
	Rq    string      `json:"rq,omitempty"`  // ... and a short quote of it
	Op    string      `json:"op,omitempty"`  // Kind "op": edit | del of the message with this ID
}

func buildManifest(fsys FS, items []string, name string) (*manifest, error) {
	m := &manifest{Name: name}
	used := map[string]bool{}
	uniq := func(n string) string {
		base, i := n, 2
		for used[strings.ToLower(n)] {
			n = fmt.Sprintf("%s (%d)", base, i)
			i++
		}
		used[strings.ToLower(n)] = true
		return n
	}
	for _, it := range items {
		refs, err := fsys.Expand(it)
		if err != nil {
			return nil, err
		}
		orig := fsys.Name(it)
		top := uniq(orig)
		for _, r := range refs {
			rel := top + strings.TrimPrefix(r.Rel, orig)
			m.Files = append(m.Files, fileEntry{P: rel, S: r.Size, id: r.ID})
			m.Total += r.Size
		}
	}
	if len(m.Files) == 0 {
		return nil, errors.New("no files")
	}
	return m, nil
}

func scanPaths(fsys FS, items []string) (files int, bytes int64) {
	for _, it := range items {
		refs, err := fsys.Expand(it)
		if err != nil {
			continue
		}
		for _, r := range refs {
			files++
			bytes += r.Size
		}
	}
	return
}

var reserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}

func cleanPart(p string) (string, bool) {
	if p == "" || p == "." || p == ".." {
		return "", false
	}
	p = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"\|?*`, r) {
			return '_'
		}
		return r
	}, p)
	p = strings.TrimRight(p, ". ")
	if p == "" {
		p = "_"
	}
	stem := strings.ToUpper(strings.SplitN(p, ".", 2)[0])
	if reserved[stem] || ((strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && len(stem) == 4 && stem[3] >= '1' && stem[3] <= '9') {
		p = "_" + p
	}
	return p, true
}

func uniqueName(dir, name string, isDir bool) string {
	if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
		return name
	}
	stem, ext := name, ""
	if !isDir {
		ext = filepath.Ext(name)
		stem = strings.TrimSuffix(name, ext)
	}
	for i := 1; ; i++ {
		n := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			return n
		}
	}
}

// ---------- network helpers ----------

func localAddrs() []string {
	var out []string
	netMu.RLock()
	if len(netAddrs) > 0 {
		out = append(out, netAddrs...)
		netMu.RUnlock()
		sortAddrs(out)
		return out
	}
	netMu.RUnlock()
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := ifc.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				if ip := n.IP.To4(); ip != nil && !ip.IsLinkLocalUnicast() {
					out = append(out, ip.String())
				}
			}
		}
	}
	sortAddrs(out)
	return out
}

func sortAddrs(out []string) {
	sort.SliceStable(out, func(i, j int) bool {
		return strings.HasPrefix(out[i], "26.") && !strings.HasPrefix(out[j], "26.")
	})
}

func broadcastTargets() []string {
	t := []string{"255.255.255.255"}
	netMu.RLock()
	if len(netBcast) > 0 {
		t = append(t, netBcast...)
		netMu.RUnlock()
		return t
	}
	netMu.RUnlock()
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := ifc.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				ip := n.IP.To4()
				if ip == nil || len(n.Mask) != 4 && len(n.Mask) != 16 {
					continue
				}
				m := n.Mask
				if len(m) == 16 {
					m = m[12:]
				}
				b := make(net.IP, 4)
				for i := range b {
					b[i] = ip[i] | ^m[i]
				}
				t = append(t, b.String())
			}
		}
	}
	return t
}

type cand struct {
	ip   string
	port int
}

func discover(d time.Duration, cancel <-chan struct{}) []cand {
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil
	}
	defer pc.Close()
	targets := broadcastTargets()
	probe := func() {
		for _, t := range targets {
			if ua, err := net.ResolveUDPAddr("udp4", fmt.Sprintf("%s:%d", t, discPort)); err == nil {
				pc.WriteTo([]byte("TOBU?"), ua)
			}
		}
	}
	probe()
	// Some networks (phone hotspots, guest Wi-Fi) drop broadcasts, so on the second
	// round also ask every neighbour in our /24 directly.
	sweep := func() {
		done := map[string]bool{}
		n := 0
		for _, ip := range localAddrs() {
			p := net.ParseIP(ip).To4()
			if p == nil || n >= 3 {
				continue
			}
			pre := fmt.Sprintf("%d.%d.%d.", p[0], p[1], p[2])
			if done[pre] {
				continue
			}
			done[pre] = true
			n++
			for i := 1; i < 255; i++ {
				if i == int(p[3]) {
					continue
				}
				if ua, err := net.ResolveUDPAddr("udp4", fmt.Sprintf("%s%d:%d", pre, i, discPort)); err == nil {
					pc.WriteTo([]byte("TOBU?"), ua)
				}
			}
		}
	}
	rounds := 0
	end := time.Now().Add(d)
	seen := map[cand]bool{}
	var out []cand
	buf := make([]byte, 64)
	next := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(end) {
		select {
		case <-cancel:
			return out
		default:
		}
		pc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, from, err := pc.ReadFrom(buf)
		if time.Now().After(next) {
			probe()
			if rounds == 0 {
				sweep()
			}
			rounds++
			next = time.Now().Add(700 * time.Millisecond)
		}
		if err != nil {
			continue
		}
		msg := string(buf[:n])
		if strings.HasPrefix(msg, "TOBU!") {
			if port, e := strconv.Atoi(msg[5:]); e == nil {
				if ua, ok := from.(*net.UDPAddr); ok {
					c := cand{ua.IP.String(), port}
					if !seen[c] {
						seen[c] = true
						out = append(out, c)
					}
				}
			}
		}
	}
	return out
}

func answerDiscovery(port int, stop <-chan struct{}) {
	pc, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", discPort))
	if err != nil {
		return
	}
	go func() { <-stop; pc.Close() }()
	buf := make([]byte, 64)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if string(buf[:n]) == "TOBU?" {
			pc.WriteTo([]byte(fmt.Sprintf("TOBU!%d", port)), from)
		}
	}
}

// Android cannot enumerate interfaces from Go (netlink is blocked), so the app
// supplies the addresses; desktop leaves these empty.
var (
	netMu    sync.RWMutex
	netAddrs []string
	netBcast []string
)

func SetNetInfo(addrs, bcast []string) {
	netMu.Lock()
	netAddrs, netBcast = addrs, bcast
	netMu.Unlock()
}
