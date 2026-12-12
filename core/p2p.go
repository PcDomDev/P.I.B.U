package core

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

// Internet mode: peers find each other through a public mailbox (ntfy) whose
// messages are encrypted with a key derived from the code, learn their public
// addresses from public STUN servers, punch through NAT with UDP and talk over
// QUIC. No file data ever touches those services.

var (
	rendezvousBase = "https://ntfy.sh"
	stunServers    = []string{"stun.l.google.com:19302", "stun1.l.google.com:19302", "stun.cloudflare.com:3478"}
	testLoopback   bool // tests only
	lanDiscovery   = true
)

const p2pALPN = "pibu/1"

// ---------- STUN ----------

func stunRequest() []byte {
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:], 0x0001)
	binary.BigEndian.PutUint32(req[4:], 0x2112A442)
	rand.Read(req[8:])
	return req
}

func parseStun(b []byte) (string, bool) {
	if len(b) < 20 || binary.BigEndian.Uint16(b) != 0x0101 {
		return "", false
	}
	n := int(binary.BigEndian.Uint16(b[2:]))
	if 20+n > len(b) {
		return "", false
	}
	attrs := b[20 : 20+n]
	for len(attrs) >= 4 {
		t := binary.BigEndian.Uint16(attrs)
		l := int(binary.BigEndian.Uint16(attrs[2:]))
		if 4+l > len(attrs) {
			break
		}
		v := attrs[4 : 4+l]
		if (t == 0x0020 || t == 0x0001) && l >= 8 {
			port := binary.BigEndian.Uint16(v[2:])
			xor := t == 0x0020
			if xor {
				port ^= 0x2112
			}
			var ip net.IP
			switch {
			case v[1] == 1:
				ip = append(net.IP{}, v[4:8]...)
			case v[1] == 2 && l >= 20:
				ip = append(net.IP{}, v[4:20]...)
			}
			if ip != nil {
				if xor {
					for i := range ip {
						ip[i] ^= b[4+i]
					}
				}
				return net.JoinHostPort(ip.String(), strconv.Itoa(int(port))), true
			}
		}
		adv := 4 + (l+3)&^3
		if adv > len(attrs) {
			break
		}
		attrs = attrs[adv:]
	}
	return "", false
}

func stunTargets() []net.Addr {
	var out []net.Addr
	for _, s := range stunServers {
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			continue
		}
		p, _ := strconv.Atoi(port)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		if err != nil {
			continue
		}
		var got4, got6 bool
		for _, ip := range ips {
			if ip.IP.To4() != nil && !got4 {
				out, got4 = append(out, &net.UDPAddr{IP: ip.IP, Port: p}), true
			} else if ip.IP.To4() == nil && !got6 {
				out, got6 = append(out, &net.UDPAddr{IP: ip.IP, Port: p}), true
			}
		}
	}
	return out
}

func stunReflexive(pc net.PacketConn, targets []net.Addr, d time.Duration) []string {
	req := stunRequest()
	for _, t := range targets {
		pc.WriteTo(req, t)
	}
	seen := map[string]bool{}
	var out []string
	buf := make([]byte, 1500)
	end := time.Now().Add(d)
	answers := 0
	for time.Now().Before(end) && answers < len(targets) {
		pc.SetReadDeadline(end)
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			break
		}
		if a, ok := parseStun(buf[:n]); ok {
			answers++
			if !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
			// the servers that are going to answer do so within a moment of each other
			if e := time.Now().Add(400 * time.Millisecond); answers >= 1 && e.Before(end) {
				end = e
			}
		}
	}
	pc.SetReadDeadline(time.Time{})
	return out
}

// primaryLocalIP is the address the system would use to reach the internet (nothing is sent).
func primaryLocalIP() string {
	c, err := net.Dial("udp4", "8.8.8.8:9")
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

func isCGNAT(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 100 && v4[1]&0xC0 == 64
	}
	return false
}

// localCandidates lists our own addresses, best first: global IPv6 (no NAT at all), the
// address the system really uses to reach the internet, then everything else. PCs often
// carry many virtual adapters (VPNs, Hyper-V, WSL, docker); they must not push the useful
// ones out of the list.
func localCandidates(port int) []string {
	p := strconv.Itoa(port)
	var v6, first, rest []string
	if ifs, err := net.Interfaces(); err == nil {
		for _, ifc := range ifs {
			if ifc.Flags&net.FlagUp == 0 {
				continue
			}
			as, _ := ifc.Addrs()
			for _, a := range as {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() == nil && n.IP.IsGlobalUnicast() && !n.IP.IsPrivate() {
					v6 = append(v6, net.JoinHostPort(n.IP.String(), p))
				}
			}
		}
	}
	main := primaryLocalIP()
	for _, ip := range localAddrs() {
		if ip == main {
			first = append(first, net.JoinHostPort(ip, p))
		} else {
			rest = append(rest, net.JoinHostPort(ip, p))
		}
	}
	out := append(append(v6, first...), rest...)
	if testLoopback {
		out = append(out, net.JoinHostPort("127.0.0.1", p))
	}
	return out
}

const maxCands = 14

// gatherCandidates collects every address a peer could reach us on, most promising first:
// a port the router opened for us (UPnP), what STUN saw from outside, IPv6, then local
// addresses. release removes the router mapping again.
func gatherCandidates(pc net.PacketConn, targets []net.Addr) (cands []string, release func(), symmetric bool) {
	port := pc.LocalAddr().(*net.UDPAddr).Port
	type mres struct {
		addr string
		rel  func()
	}
	mc := make(chan mres, 1)
	go func() { a, r := mapPort(port); mc <- mres{a, r} }()
	refl := stunReflexive(pc, targets, 1500*time.Millisecond)
	var m mres
	select {
	case m = <-mc:
	case <-time.After(2500 * time.Millisecond):
		go func() { // late answer: undo it
			if r := <-mc; r.rel != nil {
				r.rel()
			}
		}()
	}
	var all []string
	if m.addr != "" {
		all = append(all, m.addr)
	}
	ports := map[string]bool{}
	for _, r := range refl {
		if _, p, err := net.SplitHostPort(r); err == nil {
			ports[p] = true
		}
	}
	symmetric = len(ports) > 1 // different outside ports for different servers: a symmetric NAT
	all = append(all, refl...)
	all = append(all, localCandidates(port)...)
	seen := map[string]bool{}
	for _, c := range all {
		if !seen[c] && len(cands) < maxCands {
			seen[c] = true
			cands = append(cands, c)
		}
	}
	release = func() {
		if m.rel != nil {
			m.rel()
		}
	}
	return cands, release, symmetric
}

// ---------- rendezvous mailbox ----------

type rvMsg struct {
	R string   `json:"r"` // h = host, g = guest
	C []string `json:"c"`
	T int64    `json:"t"`
	I string   `json:"i"`
}

type rendezvous struct {
	base, topic string
	aead        cipher.AEAD
	hc          *http.Client
	reached     atomic.Bool // the mailbox answered at least once
}

// timings of the mailbox watcher (variables so that tests can speed them up)
var (
	watchRetry = 1500 * time.Millisecond // pause between polls when streaming is not available
	streamIdle = 100 * time.Second       // a stream that stays silent this long is dead
)

// open decrypts one mailbox message.
func (r *rendezvous) openMsg(msg string) (rvMsg, bool) {
	var m rvMsg
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(msg))
	if err != nil || len(raw) < r.aead.NonceSize()+16 {
		return m, false
	}
	ns := r.aead.NonceSize()
	plain, err := r.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil || json.Unmarshal(plain, &m) != nil || time.Since(time.Unix(m.T, 0)) > 15*time.Minute {
		return m, false
	}
	return m, true
}

// stream holds one streaming request open and reports every message the moment it arrives.
func (r *rendezvous) stream(ctx context.Context, seen map[string]bool, fn func(rvMsg)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/"+r.topic+"/json?since=15m", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New("mailbox: " + resp.Status)
	}
	r.reached.Store(true)
	idle := time.AfterFunc(streamIdle, func() { resp.Body.Close() })
	defer idle.Stop()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		idle.Reset(streamIdle)
		var ev struct {
			Event   string `json:"event"`
			Message string `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Event != "message" {
			continue
		}
		if m, ok := r.openMsg(ev.Message); ok && !seen[m.I] {
			seen[m.I] = true
			fn(m)
		}
	}
	return sc.Err()
}

// watch delivers every message of the topic (also the ones from the last 15 minutes) to fn
// until ctx ends. It keeps one streaming request open, which is instant and does not eat
// the server's request limit; where streaming does not work it falls back to polling.
func (r *rendezvous) watch(ctx context.Context, fn func(rvMsg)) {
	seen := map[string]bool{}
	for ctx.Err() == nil {
		started := time.Now()
		r.stream(ctx, seen, fn)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) < 3*time.Second { // the server does not hold the stream: poll instead
			if msgs, err := r.poll(); err == nil {
				for _, m := range msgs {
					if !seen[m.I] {
						seen[m.I] = true
						fn(m)
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchRetry):
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
}

func newRendezvous(code string) (*rendezvous, error) {
	dk, err := pbkdf2.Key(sha256.New, code, []byte("pibu-p2p-v1"), 300000, 64)
	if err != nil {
		return nil, err
	}
	blk, _ := aes.NewCipher(dk[32:])
	g, _ := cipher.NewGCM(blk)
	return &rendezvous{base: rendezvousBase, topic: "pibu-" + hex.EncodeToString(dk[:16]), aead: g,
		hc: &http.Client{Timeout: 8 * time.Second}}, nil
}

func (r *rendezvous) publish(role string, cands []string) error {
	id := make([]byte, 6)
	rand.Read(id)
	plain, _ := json.Marshal(rvMsg{R: role, C: cands, T: time.Now().Unix(), I: hex.EncodeToString(id)})
	nonce := make([]byte, r.aead.NonceSize())
	rand.Read(nonce)
	body := base64.RawURLEncoding.EncodeToString(r.aead.Seal(nonce, nonce, plain, nil))
	resp, err := r.hc.Post(r.base+"/"+r.topic, "text/plain", strings.NewReader(body))
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New("mailbox: " + resp.Status)
	}
	return nil
}

// poll returns every valid message from the last 15 minutes (oldest first).
func (r *rendezvous) poll() ([]rvMsg, error) {
	resp, err := r.hc.Get(r.base + "/" + r.topic + "/json?poll=1&since=15m")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, errors.New("mailbox: " + resp.Status)
	}
	r.reached.Store(true)
	var out []rvMsg
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var ev struct {
			Event   string `json:"event"`
			Message string `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Event != "message" {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(ev.Message))
		if err != nil || len(raw) < r.aead.NonceSize()+16 {
			continue
		}
		ns := r.aead.NonceSize()
		plain, err := r.aead.Open(nil, raw[:ns], raw[ns:], nil)
		if err != nil {
			continue
		}
		var m rvMsg
		if json.Unmarshal(plain, &m) == nil && time.Since(time.Unix(m.T, 0)) < 15*time.Minute {
			out = append(out, m)
		}
	}
	return out, nil
}

// ---------- QUIC as a net.Conn ----------

type quicNetConn struct {
	c *quic.Conn
	s *quic.Stream
}

func (q *quicNetConn) Read(b []byte) (int, error)         { return q.s.Read(b) }
func (q *quicNetConn) Write(b []byte) (int, error)        { return q.s.Write(b) }
func (q *quicNetConn) LocalAddr() net.Addr                { return q.c.LocalAddr() }
func (q *quicNetConn) RemoteAddr() net.Addr               { return q.c.RemoteAddr() }
func (q *quicNetConn) SetDeadline(t time.Time) error      { return q.s.SetDeadline(t) }
func (q *quicNetConn) SetReadDeadline(t time.Time) error  { return q.s.SetReadDeadline(t) }
func (q *quicNetConn) SetWriteDeadline(t time.Time) error { return q.s.SetWriteDeadline(t) }
func (q *quicNetConn) Close() error {
	q.s.CancelRead(0)
	q.s.Close()
	return q.c.CloseWithError(0, "")
}

func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 30 * time.Second,
		KeepAlivePeriod:                8 * time.Second,
		HandshakeIdleTimeout:           10 * time.Second,
		InitialStreamReceiveWindow:     4 << 20,
		MaxStreamReceiveWindow:         32 << 20,
		InitialConnectionReceiveWindow: 8 << 20,
		MaxConnectionReceiveWindow:     64 << 20,
	}
}

func serverTLS() *tls.Config {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pibu"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos: []string{p2pALPN}, MinVersion: tls.VersionTLS13}
}

func clientTLS() *tls.Config {
	// authenticity comes from the code-based handshake that runs inside the stream
	return &tls.Config{InsecureSkipVerify: true, NextProtos: []string{p2pALPN}, ServerName: "pibu", MinVersion: tls.VersionTLS13}
}

type closeFn func() error

func (f closeFn) Close() error { return f() }

// ---------- host (sender) ----------

func (a *App) p2pHost(s *Session, code string, onConn func(net.Conn)) {
	rv, err := newRendezvous(code)
	if err != nil {
		return
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return
	}
	s.addCloser(pc)
	targets := stunTargets()
	cands, release, _ := gatherCandidates(pc, targets)
	s.addCloser(closeFn(func() error { release(); return nil }))
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(serverTLS(), quicConfig())
	if err != nil {
		return
	}
	s.addCloser(ln)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-s.cancel; cancel() }()

	go func() {
		for {
			c, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func() {
				st, err := c.AcceptStream(ctx)
				if err != nil {
					c.CloseWithError(1, "")
					return
				}
				st.SetReadDeadline(time.Now().Add(15 * time.Second))
				var hello [1]byte
				if _, err := io.ReadFull(st, hello[:]); err != nil {
					c.CloseWithError(1, "")
					return
				}
				st.SetReadDeadline(time.Time{})
				onConn(&quicNetConn{c, st})
			}()
		}
	}()

	// the mailbox tells us the moment a guest shows up, and we punch towards it at once
	go rv.watch(ctx, func(m rvMsg) {
		if m.R == "g" {
			go punch(ctx, pc, m.C)
		}
	})
	rv.publish("h", cands)
	if s.p2pReady != nil {
		s.p2pReady()
	}
	last, ka := time.Now(), time.Now()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.cancel:
			return
		case <-t.C:
		}
		if time.Since(ka) > 15*time.Second && len(targets) > 0 { // keep the NAT mapping alive
			pc.WriteTo(stunRequest(), targets[0])
			ka = time.Now()
		}
		if time.Since(last) > 60*time.Second {
			rv.publish("h", cands)
			last = time.Now()
		}
	}
}

// punch sends small packets to the guest so our NAT lets its QUIC handshake in.
func punch(ctx context.Context, pc net.PacketConn, cands []string) {
	var addrs []net.Addr
	for _, c := range cands {
		if ap, err := net.ResolveUDPAddr("udp", c); err == nil {
			addrs = append(addrs, ap)
		}
	}
	end := time.Now().Add(25 * time.Second)
	for time.Now().Before(end) && ctx.Err() == nil {
		for _, a := range addrs {
			pc.WriteTo([]byte("PIBU-PUNCH"), a)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// ---------- guest (receiver) ----------

var (
	errP2PNotFound = errors.New("p2p: sender not found")
	errMailbox     = errors.New("p2p: the address exchange server is not reachable")
	errP2PBlocked  = errors.New("p2p: found the sender but no direct path opened")
)

func (a *App) p2pDial(s *Session, code string) (net.Conn, error) {
	rv, err := newRendezvous(code)
	if err != nil {
		return nil, err
	}
	// listen to the mailbox: the sender's addresses arrive the moment they are published
	wctx, wcancel := context.WithCancel(context.Background())
	defer wcancel()
	hostMsgs := make(chan rvMsg, 8)
	go rv.watch(wctx, func(m rvMsg) {
		if m.R == "h" {
			select {
			case hostMsgs <- m:
			default:
			}
		}
	})
	var host rvMsg
	select {
	case host = <-hostMsgs:
	case <-time.After(15 * time.Second):
		if !rv.reached.Load() {
			return nil, errMailbox
		}
		return nil, errP2PNotFound
	case <-s.cancel:
		return nil, errCancelled
	}
	// older announcements of the same code may still be queued: the newest one counts
	for settle := time.After(300 * time.Millisecond); ; {
		select {
		case m := <-hostMsgs:
			if m.T >= host.T {
				host = m
			}
			continue
		case <-settle:
		}
		break
	}
	hostC := host.C
	if len(hostC) == 0 {
		return nil, errP2PNotFound
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, err
	}
	s.addCloser(pc)
	mine, release, symmetric := gatherCandidates(pc, stunTargets())
	s.addCloser(closeFn(func() error { release(); return nil }))
	if err := rv.publish("g", mine); err != nil {
		return nil, errMailbox
	}
	tr := &quic.Transport{Conn: pc}
	s.addCloser(closeFn(tr.Close))

	dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer dcancel()
	go func() {
		select {
		case <-s.cancel:
			dcancel()
		case <-dctx.Done():
		}
	}()
	if len(hostC) > maxCands {
		hostC = hostC[:maxCands]
	}
	// Every address is tried in rounds: while the sender's router has not yet let us in, a
	// round fails quietly and the next one starts, so the handshake lands as soon as the
	// sender's own punching opens the way.
	var mu sync.Mutex
	var win *quic.Conn
	var wg sync.WaitGroup
	for _, h := range hostC {
		ap, err := net.ResolveUDPAddr("udp", h)
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dctx.Err() == nil {
				rctx, rcancel := context.WithTimeout(dctx, 6*time.Second)
				c, err := tr.Dial(rctx, ap, clientTLS(), quicConfig())
				rcancel()
				if err != nil {
					continue
				}
				mu.Lock()
				if win == nil {
					win = c
					dcancel()
				} else {
					c.CloseWithError(0, "")
				}
				mu.Unlock()
				return
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	got := win
	mu.Unlock()
	if got == nil {
		if s.isCancelled() {
			return nil, errCancelled
		}
		if symmetric {
			return nil, fmt.Errorf("%w (this network changes the outside port for every address)", errP2PBlocked)
		}
		return nil, errP2PBlocked
	}
	st, err := got.OpenStreamSync(context.Background())
	if err != nil {
		got.CloseWithError(1, "")
		return nil, err
	}
	if _, err := st.Write([]byte{0}); err != nil {
		got.CloseWithError(1, "")
		return nil, err
	}
	return &quicNetConn{got, st}, nil
}

var _ = url.Parse
