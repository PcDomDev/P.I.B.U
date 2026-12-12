package core

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Friends.
//
// A friendship is a random 32 byte secret that both devices derive once, from the
// session key of a normal code pairing. Everything afterwards is built on it:
//   - connections use the same PAKE handshake as codes, with a password derived from the secret;
//   - "online" on the same network is a UDP beacon that only the friend can recognise;
//   - "online" over the internet is a tiny encrypted note on a topic that only the two share;
//   - the internet connection itself is the same QUIC hole punching as for codes.
// There is no account and no server of our own.

const (
	friendPortBase  = 47810 // TCP ports the hub listens on
	friendPortSpan  = 10
	presPortDefault = 47791 // UDP port for presence beacons
	defaultMailbox  = "https://ntfy.sh"
)

var (
	errOffline     = errors.New("friend is offline")
	mailboxManaged bool

	// timings (variables so that tests can speed them up)
	beaconEvery    = 6 * time.Second
	lanFresh       = 20 * time.Second // a friend counts as online this long after their last beacon
	netFresh       = 5 * time.Minute  // ... or after their last sign of life over the internet
	pingGrace      = 10 * time.Second // a friend that does not answer a "are you there?" within this is gone
	linkIdle       = 3 * time.Minute  // a connection to a friend is kept for messages this long
	errMailboxFull = errors.New("mailbox: the message limit of the server is used up")
	netIdle        = 20 * time.Second // how often the internet mailbox is checked
	netWatch       = 8 * time.Second  // ... while the friend list is on screen
)

type Friend struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Av     *Avatar `json:"av,omitempty"`
	Secret string  `json:"secret"`
	Added  int64   `json:"added"`
	Auto   bool    `json:"auto"`           // accept files from this friend without asking
	Hide   bool    `json:"hide"`           // do not show this friend that I am online
	Mine   bool    `json:"mine"`           // one of my own devices
	Bio    string  `json:"bio,omitempty"`  // their "about me"
	Gone   bool    `json:"gone,omitempty"` // removed by us; kept only until they have been told
	GoneAt int64   `json:"goneAt,omitempty"`
}

func (f Friend) key() []byte {
	b, _ := hex.DecodeString(f.Secret)
	return b
}

type friendFile struct {
	Me      string   `json:"me"`
	Friends []Friend `json:"friends"`
}

type presence struct {
	ip   string
	port int
	lan  time.Time
	net  time.Time
}

func (p *presence) online(now time.Time) (bool, string) {
	if p == nil {
		return false, ""
	}
	if now.Sub(p.lan) < lanFresh {
		return true, "lan"
	}
	if now.Sub(p.net) < netFresh {
		return true, "net"
	}
	return false, ""
}

type hubRun struct {
	wg      sync.WaitGroup // every background goroutine of this run
	stop    chan struct{}
	once    sync.Once
	closers []func()
}

func (r *hubRun) spawn(f func()) {
	r.wg.Add(1)
	go func() { defer r.wg.Done(); f() }()
}

func (r *hubRun) close() {
	r.once.Do(func() {
		close(r.stop)
		for _, c := range r.closers {
			c()
		}
	})
}

type Hub struct {
	a      *App
	path   string
	ctl    sync.Mutex // serialises apply()
	closed bool       // StopHub was called: never start again

	mu        sync.Mutex
	me        string
	friends   []Friend
	pres      map[string]*presence
	rvs       map[string]*rendezvous
	seen      map[string]time.Time
	nonces    map[string]time.Time
	pinged    map[string]time.Time
	announced map[string]time.Time
	presT     map[string]int64 // time of the newest presence note per friend (an old note must not undo a new one)
	limitedAt time.Time        // the mailbox server refused a message (daily limit) at this time
	links     map[string]*link
	conns     map[net.Conn]struct{} // connections from friends being served
	linkLocks map[string]*sync.Mutex
	active    bool // the app is on screen (always true on a PC); a phone in the background is offline unless it stays online on purpose
	wasShown  bool // what we last told friends
	inflight  map[string]bool
	run       *hubRun
	tcpPort   int
	watch     time.Time
	lastPoll  time.Time
	netRep    NetReport
	backoff   time.Time

	basePort int // tests override these
	presPort int
	extra    []string // extra beacon targets "ip:port" (tests)

	chat *chatStore
	seq  atomic.Int64
	kick chan struct{}
	sem  chan struct{}
	hc   *http.Client
}

func newHub(a *App, dir string) *Hub {
	h := &Hub{a: a, pres: map[string]*presence{}, rvs: map[string]*rendezvous{}, seen: map[string]time.Time{},
		nonces: map[string]time.Time{}, pinged: map[string]time.Time{}, announced: map[string]time.Time{}, presT: map[string]int64{}, links: map[string]*link{}, conns: map[net.Conn]struct{}{}, linkLocks: map[string]*sync.Mutex{}, active: true, inflight: map[string]bool{},
		basePort: friendPortBase, presPort: presPortDefault,
		kick: make(chan struct{}, 1), sem: make(chan struct{}, 8), hc: &http.Client{Timeout: 10 * time.Second}}
	h.chat = &chatStore{keep: func() bool { return a.Settings().KeepHistory }}
	if dir != "" {
		h.path = filepath.Join(dir, "pibu.friends.json")
		if b, err := os.ReadFile(h.path); err == nil {
			var ff friendFile
			if json.Unmarshal(b, &ff) == nil {
				h.me, h.friends = ff.Me, ff.Friends
			}
		}
		h.chat.load(chatPath(dir))
	}
	if h.me == "" {
		h.me = randHex(8)
		h.saveLocked()
	}
	return h
}

func (h *Hub) meID() string { h.mu.Lock(); defer h.mu.Unlock(); return h.me }

func (h *Hub) saveLocked() {
	if h.path == "" {
		return
	}
	b, err := json.MarshalIndent(friendFile{Me: h.me, Friends: h.friends}, "", " ")
	if err != nil {
		return
	}
	tmp := h.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil { // the file holds secrets
		os.Rename(tmp, h.path)
	}
}

func (h *Hub) bump() { h.seq.Add(1) }

func (h *Hub) friend(id string) (Friend, bool) {
	f, ok := h.friendAny(id)
	return f, ok && !f.Gone
}

// friendAny also finds friends that have been removed but not yet told.
func (h *Hub) friendAny(id string) (Friend, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, f := range h.friends {
		if f.ID == id {
			return f, true
		}
	}
	return Friend{}, false
}

// count is every friend entry the hub has to watch, including removals still being announced.
func (h *Hub) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.friends) }

// liveCount is the number of real friends.
func (h *Hub) liveCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, f := range h.friends {
		if !f.Gone {
			n++
		}
	}
	return n
}

func (h *Hub) addFriend(f Friend) {
	h.mu.Lock()
	replaced := false
	for i := range h.friends {
		if h.friends[i].ID == f.ID { // pairing again replaces the old secret
			f.Auto, f.Hide, f.Mine = h.friends[i].Auto, h.friends[i].Hide, h.friends[i].Mine
			h.friends[i] = f
			replaced = true
		}
	}
	if !replaced {
		h.friends = append(h.friends, f)
	}
	delete(h.rvs, f.ID)
	h.saveLocked()
	h.mu.Unlock()
	h.bump()
	go h.apply()
}

// removeFriend removes a friend and tells them, so that they disappear from our list on
// their side too. Their entry stays (hidden) until they have heard it.
func (h *Hub) removeFriend(id string) {
	h.mu.Lock()
	var gone Friend
	found := false
	for i := range h.friends {
		if h.friends[i].ID == id && !h.friends[i].Gone {
			h.friends[i].Gone, h.friends[i].GoneAt = true, time.Now().Unix()
			gone, found = h.friends[i], true
		}
	}
	h.saveLocked()
	h.mu.Unlock()
	h.dropLinkFor(id)
	h.chat.clearConv(id)
	h.bump()
	go h.apply()
	if found {
		go h.deliverUnfriend(gone)
	}
}

// forget deletes a friend completely (they removed us, or they have been told).
func (h *Hub) forget(id string) {
	h.mu.Lock()
	out := h.friends[:0]
	for _, f := range h.friends {
		if f.ID != id {
			out = append(out, f)
		}
	}
	h.friends = out
	delete(h.pres, id)
	delete(h.rvs, id)
	delete(h.presT, id)
	h.saveLocked()
	h.mu.Unlock()
	h.dropLinkFor(id)
	h.chat.clearConv(id)
	h.bump()
	go h.apply()
}

// deliverUnfriend tells a removed friend that they are no longer our friend: a note in the
// mailbox (instant if they listen) and a direct message (also reaches a friend who is only on
// our network). It is repeated whenever the friend shows up until one of them gets through.
func (h *Hub) deliverUnfriend(f Friend) {
	key := "unfriend:" + f.ID
	h.mu.Lock()
	if h.inflight[key] {
		h.mu.Unlock()
		return
	}
	h.inflight[key] = true
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.inflight, key); h.mu.Unlock() }()
	set := h.a.Settings()
	if set.Internet {
		h.post(h.rv(f), rvMsg{R: "u", C: []string{h.meID()}})
	}
	if _, err := h.exchange(f, manifest{Kind: "op", Op: "unfriend"}); err == nil || errors.Is(err, errUnfriended) {
		h.forget(f.ID)
	}
}

func (h *Hub) updateFriend(id string, fn func(*Friend)) {
	h.mu.Lock()
	for i := range h.friends {
		if h.friends[i].ID == id {
			fn(&h.friends[i])
			h.saveLocked()
		}
	}
	h.mu.Unlock()
	h.bump()
}

// updateProfile keeps a friend's name and picture fresh from what they send.
func (h *Hub) updateProfile(id, name string, av *Avatar, bio string) {
	name = cleanName(name)
	bio = cleanBio(bio)
	if av != nil && len(av.D) > 60000 {
		av = &Avatar{K: av.K, C: av.C}
	}
	h.mu.Lock()
	changed := false
	for i := range h.friends {
		f := &h.friends[i]
		if f.ID != id {
			continue
		}
		if name != "" && f.Name != name {
			f.Name, changed = name, true
		}
		if av != nil && (f.Av == nil || *f.Av != *av) {
			f.Av, changed = av, true
		}
		if f.Bio != bio && bio != "" || (bio == "" && f.Bio != "" && av != nil) { // an empty "about me" is a change too, but only when a full profile arrived
			f.Bio, changed = bio, true
		}
	}
	if changed {
		h.saveLocked()
	}
	h.mu.Unlock()
	if changed {
		h.bump()
	}
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 32 {
		s = string(r[:32])
	}
	return s
}

// cleanBio keeps "about me" short and free of control characters.
func cleanBio(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r >= 32 && r != 127 {
			return r
		}
		return -1
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

// textFits reports whether a text can travel in one frame once it is escaped for JSON.
func textFits(text string) bool {
	b, _ := json.Marshal(text)
	return len(text) <= maxText && len(b) <= 900<<10
}

func cleanMailbox(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return s
}

// ---------- key derivation ----------

func hmacSum(key []byte, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func friendPass(key []byte) string {
	return hex.EncodeToString(hmacSum(key, []byte("pibu friend pake")))
}

func selectorFor(key, nonce []byte) []byte { return hmacSum(key, []byte("pibu sel"), nonce)[:8] }

func beaconTag(key, nonce []byte, port uint16, minute uint32) []byte {
	var b [6]byte
	binary.BigEndian.PutUint16(b[:2], port)
	binary.BigEndian.PutUint32(b[2:], minute)
	return hmacSum(key, []byte("pibu bcn"), nonce, b[:])[:8]
}

func linkCode(key []byte, id string) string {
	return hex.EncodeToString(hmacSum(key, []byte("pibu link"), []byte(id)))
}

// ---------- internet mailbox (a private topic per friendship) ----------

func newFriendRV(key []byte) *rendezvous {
	topic := hmacSum(key, []byte("pibu mailbox topic"))[:16]
	blk, _ := aes.NewCipher(hmacSum(key, []byte("pibu mailbox key")))
	g, _ := cipher.NewGCM(blk)
	return &rendezvous{base: rendezvousBase, topic: "pibu-f-" + hex.EncodeToString(topic), aead: g,
		hc: &http.Client{Timeout: 8 * time.Second}}
}

func (r *rendezvous) send(m rvMsg) error {
	if m.I == "" {
		m.I = randHex(6)
	}
	if m.T == 0 {
		m.T = time.Now().Unix()
	}
	plain, _ := json.Marshal(m)
	nonce := make([]byte, r.aead.NonceSize())
	rand.Read(nonce)
	body := base64.RawURLEncoding.EncodeToString(r.aead.Seal(nonce, nonce, plain, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+"/"+r.topic, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := r.hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return errMailboxFull
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("mailbox: %s", resp.Status)
	}
	return nil
}

func (r *rendezvous) open(msg string) (rvMsg, bool) {
	var m rvMsg
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(msg))
	if err != nil || len(raw) < r.aead.NonceSize()+16 {
		return m, false
	}
	ns := r.aead.NonceSize()
	plain, err := r.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil || json.Unmarshal(plain, &m) != nil {
		return m, false
	}
	return m, true
}

func (h *Hub) rvLocked(f Friend) *rendezvous {
	r := h.rvs[f.ID]
	if r == nil || r.base != rendezvousBase {
		key := f.key()
		if len(key) != 32 {
			return nil
		}
		r = newFriendRV(key)
		h.rvs[f.ID] = r
	}
	return r
}

func (h *Hub) rv(f Friend) *rendezvous {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rvLocked(f)
}

func applyMailbox(set Settings) {
	if set.Mailbox != "" {
		rendezvousBase, mailboxManaged = set.Mailbox, true
	} else if mailboxManaged {
		rendezvousBase, mailboxManaged = defaultMailbox, false
	}
}

// ---------- lifecycle ----------

// apply starts or stops the background parts to match the settings and the friend list.
func (h *Hub) apply() {
	h.ctl.Lock()
	defer h.ctl.Unlock()
	if h.closed {
		return
	}
	set := h.a.Settings()
	applyMailbox(set)
	h.mu.Lock()
	want := set.Friends && len(h.friends) > 0
	on := h.run != nil
	h.mu.Unlock()
	switch {
	case want && !on:
		h.start()
		h.mu.Lock()
		h.wasShown = set.ShowOnline && (h.active || set.Background)
		h.mu.Unlock()
	case !want && on:
		h.stopAll()
	default:
		if on {
			go h.refreshVisibility() // "show that I am online" may have been switched
		}
	}
	h.chat.prune(set.HistoryDays)
	if !set.KeepHistory {
		h.chat.wipeDisk()
	}
}

// canShow reports whether friends may see us as online right now.
func (h *Hub) canShow(set Settings) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return set.ShowOnline && set.Friends && (h.active || set.Background)
}

// SetActive tells the hub whether the app is on screen. A phone that is in the background
// without "stay online" is not reachable, so friends are told it is gone.
func (a *App) SetActive(active bool) {
	h := a.hub
	h.mu.Lock()
	h.active = active
	h.mu.Unlock()
	go h.refreshVisibility()
}

// refreshVisibility says goodbye (or hello) when what friends may see has changed.
func (h *Hub) refreshVisibility() {
	set := h.a.Settings()
	show := h.canShow(set)
	h.mu.Lock()
	changed := show != h.wasShown
	h.wasShown = show
	running := h.run != nil
	h.mu.Unlock()
	if !changed || !running {
		return
	}
	if show {
		_, byTopic := h.topics()
		h.announce(byTopic)
	} else {
		h.sendBye(nil)
	}
}

// sendBye tells friends (all, or only the given ids) that we are gone, on the network and
// over the internet, so that they do not have to wait for the presence to run out.
func (h *Hub) sendBye(only map[string]bool) {
	h.mu.Lock()
	var friends []Friend
	for _, f := range h.friends {
		if !f.Gone && (only == nil || only[f.ID]) {
			friends = append(friends, f)
		}
	}
	port := h.tcpPort
	me := h.me
	h.mu.Unlock()
	if len(friends) == 0 {
		return
	}
	var wg sync.WaitGroup
	// the network: the same packet as a beacon, but it says "gone"
	if pc, err := net.ListenPacket("udp4", ":0"); err == nil {
		nonce := make([]byte, 8)
		rand.Read(nonce)
		h.mu.Lock()
		h.nonces[string(nonce)] = time.Now()
		h.mu.Unlock()
		minute := uint32(time.Now().Unix() / 60)
		pkt := append([]byte("PBX1"), 0, 0, 0, 0)
		binary.BigEndian.PutUint32(pkt[4:], minute)
		pkt = append(pkt, nonce...)
		p := port
		if p == 0 {
			p = h.basePort
		}
		n := 0
		pkt = append(pkt, byte(p>>8), byte(p), 0)
		for _, f := range friends {
			if k := f.key(); len(k) == 32 && n < 40 {
				pkt = append(pkt, beaconTag(k, nonce, uint16(p), minute)...)
				n++
			}
		}
		pkt[18] = byte(n)
		for rep := 0; rep < 2; rep++ {
			for _, t := range h.beaconTargets() {
				if ua, err := net.ResolveUDPAddr("udp4", t); err == nil {
					pc.WriteTo(pkt, ua)
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		pc.Close()
	}
	// the internet
	if h.a.Settings().Internet {
		for _, f := range friends {
			if rv := h.rv(f); rv != nil {
				wg.Add(1)
				go func() { defer wg.Done(); h.post(rv, rvMsg{R: "x", C: []string{me}}) }()
			}
		}
	}
	wg.Wait()
}

// StartHub brings the friend features up (call once after NewApp).
func (a *App) StartHub() { a.hub.apply() }

// StopHub shuts the friend features down.
func (a *App) StopHub() {
	a.hub.ctl.Lock()
	defer a.hub.ctl.Unlock()
	a.hub.closed = true
	a.hub.stopAll()
}

// KeepAlive reports whether the app has a reason to keep running in the background.
func (a *App) KeepAlive() bool {
	if a.HasSession() {
		return true
	}
	set := a.Settings()
	return set.Background && set.Friends && a.hub.liveCount() > 0
}

func (h *Hub) stopAll() {
	h.mu.Lock()
	wasRunning := h.run != nil
	h.mu.Unlock()
	if wasRunning && h.canShow(h.a.Settings()) {
		h.sendBye(nil) // friends should see us leave right now, not a minute later
	}
	h.dropAllLinks()
	h.mu.Lock()
	for c := range h.conns { // stopping means stopping: friends who are connected to us lose us
		c.Close()
	}
	r := h.run
	h.run = nil
	h.tcpPort = 0
	h.pres = map[string]*presence{}
	h.mu.Unlock()
	if r != nil {
		r.close()
		r.wg.Wait() // nothing of this run is left when stopAll returns
	}
}

func (h *Hub) start() {
	r := &hubRun{stop: make(chan struct{})}
	var ln net.Listener
	port := 0
	for p := h.basePort; p < h.basePort+friendPortSpan; p++ {
		if l, err := net.Listen("tcp4", fmt.Sprintf(":%d", p)); err == nil {
			ln, port = l, p
			break
		}
	}
	if ln != nil {
		r.closers = append(r.closers, func() { ln.Close() })
	}
	pc, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", h.presPort))
	if err != nil { // someone else owns the port: we can still send
		pc, err = net.ListenPacket("udp4", ":0")
	} else {
		r.spawn(func() { h.beaconRecv(pc) })
	}
	if err == nil {
		r.closers = append(r.closers, func() { pc.Close() })
	}
	h.mu.Lock()
	h.run, h.tcpPort = r, port
	h.mu.Unlock()
	if ln != nil {
		r.spawn(func() { h.acceptLoop(ln) })
	}
	if pc != nil && err == nil {
		r.spawn(func() { h.beaconSend(pc, r) })
	}
	r.spawn(func() { h.netLoop(r) })
	r.spawn(func() { h.housekeeping(r) })
}

func (h *Hub) housekeeping(r *hubRun) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			cut := time.Now().Add(-10 * time.Minute)
			h.mu.Lock()
			for k, v := range h.seen {
				if v.Before(cut) {
					delete(h.seen, k)
				}
			}
			for k, v := range h.nonces {
				if v.Before(cut) {
					delete(h.nonces, k)
				}
			}
			var stale []string
			for _, f := range h.friends {
				if f.Gone && time.Since(time.Unix(f.GoneAt, 0)) > 30*24*time.Hour {
					stale = append(stale, f.ID)
				}
			}
			h.mu.Unlock()
			for _, id := range stale {
				h.forget(id)
			}
			h.closeIdleLinks()
			h.chat.prune(h.a.Settings().HistoryDays)
		}
	}
}

// ---------- presence ----------

func (h *Hub) markLAN(id, ip string, port int) {
	h.mu.Lock()
	p := h.pres[id]
	if p == nil {
		p = &presence{}
		h.pres[id] = p
	}
	was, _ := p.online(time.Now())
	p.ip, p.port, p.lan = ip, port, time.Now()
	h.mu.Unlock()
	if !was {
		go h.flush(id)
	}
}

func (h *Hub) markNet(id string) {
	h.mu.Lock()
	p := h.pres[id]
	if p == nil {
		p = &presence{}
		h.pres[id] = p
	}
	was, _ := p.online(time.Now())
	p.net = time.Now()
	h.mu.Unlock()
	if !was {
		go h.flush(id)
	}
}

func (h *Hub) lanAddr(id string) (string, int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.pres[id]; p != nil && p.port > 0 && time.Since(p.lan) < lanFresh {
		return p.ip, p.port, true
	}
	return "", 0, false
}

// watchPulse tells the hub that someone is looking at the friend list, so it checks the
// internet for friends more often.
func (h *Hub) watchPulse() {
	h.mu.Lock()
	was := time.Now().Before(h.watch)
	h.watch = time.Now().Add(15 * time.Second)
	h.mu.Unlock()
	if !was {
		select {
		case h.kick <- struct{}{}:
		default:
		}
	}
}

func (h *Hub) watching() bool { h.mu.Lock(); defer h.mu.Unlock(); return time.Now().Before(h.watch) }

// post publishes a note in a friendship mailbox and remembers when the server refuses (its
// message limit per day is small on the public server).
func (h *Hub) post(rv *rendezvous, m rvMsg) error {
	if rv == nil {
		return errOffline
	}
	err := rv.send(m)
	h.mu.Lock()
	if errors.Is(err, errMailboxFull) {
		h.limitedAt = time.Now()
	} else if err == nil {
		h.limitedAt = time.Time{}
	}
	h.mu.Unlock()
	if errors.Is(err, errMailboxFull) {
		h.bump()
	}
	return err
}

func (h *Hub) beaconTargets() []string {
	var out []string
	for _, t := range broadcastTargets() {
		out = append(out, net.JoinHostPort(t, strconv.Itoa(h.presPort)))
	}
	h.mu.Lock()
	out = append(out, h.extra...)
	h.mu.Unlock()
	return out
}

func (h *Hub) beaconSend(pc net.PacketConn, r *hubRun) {
	t := time.NewTicker(beaconEvery)
	defer t.Stop()
	for n := 0; ; n++ {
		h.beaconOnce(pc, n%5 == 0)
		select {
		case <-r.stop:
			return
		case <-t.C:
		}
	}
}

func (h *Hub) beaconOnce(pc net.PacketConn, sweep bool) {
	set := h.a.Settings()
	if !h.canShow(set) {
		return
	}
	h.mu.Lock()
	var keys [][]byte
	for _, f := range h.friends {
		if k := f.key(); len(k) == 32 && !f.Hide && !f.Gone && len(keys) < 40 {
			keys = append(keys, k)
		}
	}
	port := h.tcpPort
	nonce := make([]byte, 8)
	rand.Read(nonce)
	h.nonces[string(nonce)] = time.Now()
	h.mu.Unlock()
	if len(keys) == 0 || port == 0 {
		return
	}
	minute := uint32(time.Now().Unix() / 60)
	pkt := append([]byte("PBF1"), 0, 0, 0, 0)
	binary.BigEndian.PutUint32(pkt[4:], minute)
	pkt = append(pkt, nonce...)
	pkt = append(pkt, byte(port>>8), byte(port), byte(len(keys)))
	for _, k := range keys {
		pkt = append(pkt, beaconTag(k, nonce, uint16(port), minute)...)
	}
	targets := h.beaconTargets()
	if sweep { // some networks drop broadcasts: also knock on every neighbour
		for _, ip := range localAddrs() {
			if p := net.ParseIP(ip).To4(); p != nil {
				for i := 1; i < 255; i++ {
					if int(p[3]) != i {
						targets = append(targets, fmt.Sprintf("%d.%d.%d.%d:%d", p[0], p[1], p[2], i, h.presPort))
					}
				}
			}
		}
	}
	for _, t := range targets {
		if ua, err := net.ResolveUDPAddr("udp4", t); err == nil {
			pc.WriteTo(pkt, ua)
		}
	}
}

func (h *Hub) beaconRecv(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		h.onBeacon(buf[:n], from)
	}
}

func (h *Hub) onBeacon(b []byte, from net.Addr) {
	if len(b) < 19 || (string(b[:4]) != "PBF1" && string(b[:4]) != "PBX1") {
		return
	}
	bye := string(b[:4]) == "PBX1"
	minute := binary.BigEndian.Uint32(b[4:8])
	nonce := b[8:16]
	port := binary.BigEndian.Uint16(b[16:18])
	n := int(b[18])
	if port == 0 || len(b) < 19+n*8 {
		return
	}
	if d := time.Now().Unix()/60 - int64(minute); d > 2 || d < -2 {
		return
	}
	ua, ok := from.(*net.UDPAddr)
	if !ok {
		return
	}
	h.mu.Lock()
	_, mine := h.nonces[string(nonce)]
	friends := append([]Friend{}, h.friends...)
	h.mu.Unlock()
	if mine {
		return
	}
	for _, f := range friends {
		key := f.key()
		if len(key) != 32 {
			continue
		}
		want := beaconTag(key, nonce, port, minute)
		for i := 0; i < n; i++ {
			if hmac.Equal(b[19+i*8:27+i*8], want) {
				if bye {
					h.mu.Lock()
					if p := h.pres[f.ID]; p != nil {
						p.lan, p.net = time.Time{}, time.Time{}
					}
					h.mu.Unlock()
				} else {
					h.markLAN(f.ID, ua.IP.String(), int(port))
				}
				break
			}
		}
	}
}

// ---------- internet presence and knocks ----------

// netLoop keeps one streaming connection to the friends' mailboxes: questions, answers and
// knocks arrive the moment they are sent. It also asks friends who are not on the network
// whether they are there, while somebody is looking at the list.
func (h *Hub) netLoop(r *hubRun) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-r.stop; cancel() }()
	var key string
	var stop context.CancelFunc
	var streams sync.WaitGroup
	defer func() {
		if stop != nil {
			stop()
		}
		streams.Wait()
	}()
	for first := true; ; first = false {
		if !first { // the first round runs at once so that friends see us right away
			iv := netIdle
			if h.watching() {
				iv = netWatch
			}
			select {
			case <-ctx.Done():
				return
			case <-h.kick:
			case <-time.After(iv):
			}
		}
		set := h.a.Settings()
		topics, byTopic := h.topics()
		want := ""
		if set.Internet && set.Friends && len(topics) > 0 {
			want = strings.Join(topics, ",") + "|" + rendezvousBase
		}
		if want != key { // friends or server changed: restart the stream
			if stop != nil {
				stop()
				stop = nil
			}
			key = want
			if want != "" {
				sctx, c := context.WithCancel(ctx)
				stop = c
				streams.Add(1)
				go func() { defer streams.Done(); h.streamFriends(sctx, topics, byTopic) }()
			}
		}
		if want != "" {
			h.pingFriends(set)
		}
	}
}

func (h *Hub) topics() ([]string, map[string]Friend) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var topics []string
	byTopic := map[string]Friend{}
	for _, f := range h.friends {
		if rv := h.rvLocked(f); rv != nil {
			topics = append(topics, rv.topic)
			byTopic[rv.topic] = f
		}
	}
	sort.Strings(topics)
	return topics, byTopic
}

// pingFriends asks friends we cannot see on the network whether they are there.
func (h *Hub) pingFriends(set Settings) {
	if !h.canShow(set) || !h.watching() {
		return
	}
	me := h.meID()
	type job struct {
		rv *rendezvous
		id string
	}
	h.mu.Lock()
	var todo []job
	for _, f := range h.friends {
		if f.Gone {
			continue
		}
		if p := h.pres[f.ID]; p != nil && time.Since(p.lan) < lanFresh {
			continue
		}
		if time.Since(h.pinged[f.ID]) < 45*time.Second {
			continue
		}
		if rv := h.rvLocked(f); rv != nil {
			h.pinged[f.ID] = time.Now()
			todo = append(todo, job{rv, f.ID})
		}
	}
	h.mu.Unlock()
	for _, j := range todo {
		sent := time.Now()
		go h.post(j.rv, rvMsg{R: "q", C: []string{me}})
		// no answer: the friend is not there (any sign of life since the question keeps them online)
		time.AfterFunc(pingGrace, func() {
			h.mu.Lock()
			if p := h.pres[j.id]; p != nil && p.net.Before(sent) {
				p.net = time.Time{}
			}
			h.mu.Unlock()
		})
	}
}

type ntfyEvent struct {
	ID      string `json:"id"`
	Event   string `json:"event"`
	Topic   string `json:"topic"`
	Message string `json:"message"`
}

// streamFriends listens to all friend mailboxes until ctx ends (reconnecting as needed).
func (h *Hub) streamFriends(ctx context.Context, topics []string, byTopic map[string]Friend) {
	first := true
	for ctx.Err() == nil {
		started := time.Now()
		h.streamOnce(ctx, topics, byTopic, first)
		first = false
		if ctx.Err() != nil {
			return
		}
		wait := 700 * time.Millisecond
		if time.Since(started) < 3*time.Second { // the server does not hold streams: poll instead
			h.pollOnce(topics, byTopic)
			wait = watchRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (h *Hub) streamOnce(ctx context.Context, topics []string, byTopic map[string]Friend, announce bool) {
	since := "3m"
	h.mu.Lock()
	if !h.lastPoll.IsZero() {
		since = strconv.FormatInt(h.lastPoll.Add(-30*time.Second).Unix(), 10)
	}
	h.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rendezvousBase+"/"+strings.Join(topics, ",")+"/json?since="+since, nil)
	if err != nil {
		return
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	if announce { // tell friends we are here, right away
		go h.announce(byTopic)
	}
	idle := time.AfterFunc(streamIdle, func() { resp.Body.Close() })
	defer idle.Stop()
	h.readEvents(resp.Body, byTopic, func() { idle.Reset(streamIdle) })
}

func (h *Hub) readEvents(body io.Reader, byTopic map[string]Friend, tick func()) {
	set := h.a.Settings()
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 256<<10)
	for sc.Scan() {
		if tick != nil {
			tick()
		}
		var ev ntfyEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Event != "message" {
			continue
		}
		f, ok := byTopic[ev.Topic]
		if !ok {
			continue
		}
		h.mu.Lock()
		_, dup := h.seen[ev.ID]
		h.seen[ev.ID] = time.Now()
		h.lastPoll = time.Now()
		h.mu.Unlock()
		if dup {
			continue
		}
		if m, ok := h.rv(f).open(ev.Message); ok {
			h.handleMailbox(f, m, set)
		}
	}
}

// pollOnce is the fallback for servers that do not keep streams open.
func (h *Hub) pollOnce(topics []string, byTopic map[string]Friend) {
	since := "3m"
	h.mu.Lock()
	if !h.lastPoll.IsZero() {
		since = strconv.FormatInt(h.lastPoll.Add(-30*time.Second).Unix(), 10)
	}
	back := h.backoff
	h.mu.Unlock()
	if time.Now().Before(back) {
		return
	}
	resp, err := h.hc.Get(rendezvousBase + "/" + strings.Join(topics, ",") + "/json?poll=1&since=" + since)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests { // public ntfy is rate limited
		h.mu.Lock()
		h.backoff = time.Now().Add(time.Minute)
		h.mu.Unlock()
		return
	}
	if resp.StatusCode >= 300 {
		return
	}
	h.readEvents(resp.Body, byTopic, nil)
}

// announce tells friends that we are online (at most once in a while per friend).
func (h *Hub) announce(byTopic map[string]Friend) {
	set := h.a.Settings()
	if !h.canShow(set) {
		return
	}
	me := h.meID()
	for _, f := range byTopic {
		h.mu.Lock()
		skip := f.Hide || f.Gone || time.Since(h.announced[f.ID]) < 2*time.Minute
		if !skip {
			h.announced[f.ID] = time.Now()
		}
		rv := h.rvLocked(f)
		h.mu.Unlock()
		if !skip && rv != nil {
			go h.post(rv, rvMsg{R: "a", C: []string{me}})
		}
	}
}

func (h *Hub) handleMailbox(f Friend, m rvMsg, set Settings) {
	me := h.meID()
	if len(m.C) == 0 || m.C[0] == me { // our own note
		return
	}
	age := time.Since(time.Unix(m.T, 0))
	if age > 2*time.Minute || age < -2*time.Minute {
		return
	}
	switch m.R {
	case "u": // the friend removed us: we disappear from their list, so they disappear from ours
		if !f.Gone {
			h.forget(f.ID)
		}
		h.post(h.rv(f), rvMsg{R: "v", C: []string{me}}) // "understood": they can stop telling us
		return
	case "v":
		if f.Gone {
			h.forget(f.ID)
		}
		return
	}
	if f.Gone {
		if m.R == "a" || m.R == "q" { // they are around: tell them now
			go h.flush(f.ID)
		}
		return
	}
	// presence notes count in the order they were written, not the order they arrive
	h.mu.Lock()
	if m.T < h.presT[f.ID] && (m.R == "a" || m.R == "x" || m.R == "q") {
		h.mu.Unlock()
		return
	}
	if m.R == "a" || m.R == "x" || m.R == "q" {
		h.presT[f.ID] = m.T
	}
	h.mu.Unlock()
	switch m.R {
	case "q": // "are you there?"
		h.markNet(f.ID)
		if h.canShow(set) && !f.Hide {
			go h.post(h.rv(f), rvMsg{R: "a", C: []string{me}})
		}
	case "a":
		if age < netFresh {
			h.mu.Lock()
			was, _ := h.pres[f.ID].online(time.Now())
			h.mu.Unlock()
			h.markNet(f.ID)
			// a friend who has just appeared does not know that we are here: tell them once
			if !was && h.canShow(set) && !f.Hide {
				h.mu.Lock()
				skip := time.Since(h.announced[f.ID]) < 2*time.Minute
				if !skip {
					h.announced[f.ID] = time.Now()
				}
				h.mu.Unlock()
				if !skip {
					go h.post(h.rv(f), rvMsg{R: "a", C: []string{me}})
				}
			}
		}
	case "x": // the friend closed the app
		h.mu.Lock()
		if p := h.pres[f.ID]; p != nil {
			p.net = time.Time{}
		}
		h.mu.Unlock()
	case "k": // a friend wants to connect
		if age < time.Minute && set.Friends {
			go h.incomingNet(f, m.I)
		}
	}
}

// ---------- connecting ----------

// connect opens a secure channel to a friend: over the local network if we can see them
// there, otherwise over the internet. s owns the connection (cancel, cleanup).
func (h *Hub) connect(s *Session, f Friend, set Settings) (*secConn, error) {
	key := f.key()
	if len(key) != 32 {
		return nil, errors.New("bad friend key")
	}
	pass := friendPass(key)
	if ip, port, ok := h.lanAddr(f.ID); ok {
		if sc, err := h.dialLAN(s, ip, port, key, pass); err == nil {
			return sc, nil
		}
	}
	select {
	case <-s.cancel:
		return nil, errCancelled
	default:
	}
	if !set.Internet {
		return nil, errOffline
	}
	s.update(func(st *State) { st.Net = "internet" })
	return h.dialNet(s, f, key, pass)
}

func (h *Hub) dialLAN(s *Session, ip string, port int, key []byte, pass string) (*secConn, error) {
	c, err := net.DialTimeout("tcp4", net.JoinHostPort(ip, strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		return nil, err
	}
	s.addCloser(c)
	nonce := make([]byte, 8)
	rand.Read(nonce)
	if err := writeRaw(c, append(nonce, selectorFor(key, nonce)...)); err != nil {
		c.Close()
		return nil, err
	}
	sc, err := handshake(c, pass, 1)
	if err != nil {
		c.Close()
		return nil, err
	}
	return sc, nil
}

// dialNet knocks on the friendship mailbox and hosts a QUIC rendezvous for the friend to join.
func (h *Hub) dialNet(s *Session, f Friend, key []byte, pass string) (*secConn, error) {
	rv := h.rv(f)
	if rv == nil {
		return nil, errOffline
	}
	id := randHex(6)
	me := h.meID()
	got := make(chan net.Conn, 1)
	go h.a.p2pHost(s, linkCode(key, id), func(c net.Conn) {
		s.addCloser(c)
		select {
		case got <- c:
		default:
			c.Close()
		}
	})
	knock := func() { go h.post(rv, rvMsg{R: "k", I: id, C: []string{me}}) }
	knock()
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	again := time.NewTicker(15 * time.Second)
	defer again.Stop()
	for {
		select {
		case c := <-got:
			sc, err := handshake(c, pass, 0)
			if err != nil {
				c.Close()
				return nil, err
			}
			return sc, nil
		case <-again.C:
			knock()
		case <-deadline.C:
			return nil, errOffline
		case <-s.cancel:
			return nil, errCancelled
		}
	}
}

// incomingNet answers a knock: join the friend's rendezvous and serve what they send.
func (h *Hub) incomingNet(f Friend, id string) {
	h.mu.Lock()
	k := "knock:" + id
	_, dup := h.seen[k]
	h.seen[k] = time.Now()
	h.mu.Unlock()
	if dup || id == "" {
		return
	}
	key := f.key()
	if len(key) != 32 {
		return
	}
	cs := newSession("link", nil)
	c, err := h.a.p2pDial(cs, linkCode(key, id))
	if err != nil {
		cs.kill()
		return
	}
	cs.addCloser(c)
	sc, err := handshake(c, friendPass(key), 1)
	if err != nil {
		cs.kill()
		return
	}
	h.markNet(f.ID)
	h.serve(sc, f, cs)
}

func (h *Hub) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case h.sem <- struct{}{}:
			go func() {
				defer func() { <-h.sem }()
				h.incomingLAN(c)
			}()
		default:
			c.Close()
		}
	}
}

func (h *Hub) matchSelector(sel []byte) (Friend, bool) {
	if len(sel) != 16 {
		return Friend{}, false
	}
	h.mu.Lock()
	friends := append([]Friend{}, h.friends...)
	h.mu.Unlock()
	for _, f := range friends {
		if key := f.key(); len(key) == 32 && hmac.Equal(selectorFor(key, sel[:8]), sel[8:]) {
			return f, true
		}
	}
	return Friend{}, false
}

func (h *Hub) incomingLAN(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	sel, err := readRaw(c)
	if err != nil {
		c.Close()
		return
	}
	f, ok := h.matchSelector(sel)
	if !ok {
		c.Close()
		return
	}
	c.SetReadDeadline(time.Time{})
	sc, err := handshake(c, friendPass(f.key()), 0)
	if err != nil {
		c.Close()
		return
	}
	h.serve(sc, f, nil)
}

// serve handles one authenticated connection from a friend: a text message or a file offer.
func (h *Hub) serve(sc *secConn, f Friend, cs *Session) {
	closeAll := func() {
		sc.conn.Close()
		if cs != nil {
			cs.kill()
		}
	}
	h.mu.Lock()
	h.conns[sc.conn] = struct{}{}
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.conns, sc.conn); h.mu.Unlock() }()
	wait := 20 * time.Second
	for {
		sc.conn.SetReadDeadline(time.Now().Add(wait))
		typ, data, bp, err := sc.recv()
		sc.conn.SetReadDeadline(time.Time{})
		if err != nil || typ != fManifest {
			putBuf(bp)
			closeAll()
			return
		}
		raw := append([]byte{}, data...)
		putBuf(bp)
		var m manifest
		cur, known := h.friendAny(f.ID)
		if json.Unmarshal(raw, &m) != nil || !known {
			closeAll()
			return
		}
		if cur.Gone { // we removed them: tell them so (they remove us in return)
			sc.send(fError, []byte("unfriend"))
			time.Sleep(200 * time.Millisecond)
			closeAll()
			return
		}
		f = cur
		switch m.Kind {
		case "text": // messages arrive one after another on a connection that stays open
			h.receiveText(sc, f, &m)
		case "op":
			h.receiveOp(sc, f, &m)
		default: // files: a normal receiving session takes the connection over
			h.updateProfile(f.ID, m.Name, m.Av, m.Bio)
			if !h.a.adoptFriend(sc, f, raw, cs) {
				sc.send(fError, []byte("busy"))
				time.Sleep(200 * time.Millisecond)
				closeAll()
			}
			return
		}
		wait = linkIdle + 30*time.Second
	}
}

func (h *Hub) receiveText(sc *secConn, f Friend, m *manifest) {
	if m.Text == "" || !textFits(m.Text) {
		sc.send(fError, []byte("bad text"))
		return
	}
	set := h.a.Settings()
	if m.ID == "" {
		m.ID = randHex(8)
	}
	if !h.chat.has(m.ID) { // a retry after a lost reply must not show twice
		h.chat.add(Msg{ID: m.ID, F: f.ID, Dir: "in", Kind: "text", Text: m.Text, New: true, Re: m.Re, Rq: truncRunes(m.Rq, 160)})
		h.updateProfile(f.ID, m.Name, m.Av, m.Bio)
		h.bump()
		h.a.notifyFn("msg", f.Name)
	}
	rj, _ := json.Marshal(map[string]any{"ok": true, "name": set.Name, "av": set.Av, "bio": set.Bio})
	sc.send(fReply, rj)
}

// adoptFriend turns a connection from a friend into a normal receiving session.
func (a *App) adoptFriend(sc *secConn, f Friend, pre []byte, cs *Session) bool {
	a.mu.Lock()
	if a.sess != nil {
		a.mu.Unlock()
		return false
	}
	s := newSession("receive", a.notifyFn)
	s.friend = &f
	a.sess = s
	set := a.set
	a.mu.Unlock()
	if cs != nil {
		s.addCloser(closeFn(func() error { cs.kill(); return nil }))
	}
	go a.receiveOn(s, sc, set, pre)
	return true
}

// ---------- sending to a friend ----------

// StartSendFriend sends the current selection to a friend. It returns "" or an error key.
func (a *App) StartSendFriend(id string) string {
	a.mu.Lock()
	if a.sess != nil {
		a.mu.Unlock()
		return "busy"
	}
	f, ok := a.hub.friend(id)
	if !ok {
		a.mu.Unlock()
		return "nofriend"
	}
	if len(a.sel.Paths) == 0 {
		a.mu.Unlock()
		return "nofiles"
	}
	paths := append([]string{}, a.sel.Paths...)
	set := a.set
	s := newSession("send", a.notifyFn)
	s.st.To = f.Name
	a.sess = s
	a.sel = Selection{}
	a.selGen++
	a.mu.Unlock()
	go a.runSendFriend(s, f, paths, set)
	return ""
}

func (a *App) runSendFriend(s *Session, f Friend, paths []string, set Settings) {
	m, err := buildManifest(a.fs, paths, set.Name)
	if err != nil {
		s.fail("nofiles", err)
		return
	}
	av := set.Av
	m.Av = &av
	s.update(func(st *State) { st.Phase, st.To = "connecting", f.Name })
	sc, err := a.hub.connect(s, f, set)
	if err != nil {
		switch {
		case errors.Is(err, errCancelled):
		case errors.Is(err, errOffline):
			s.fail("offline", err)
		default:
			s.fail("lost", err)
		}
		return
	}
	names := topNames(m, 3)
	n, total := len(m.Files), m.Total
	s.mu.Lock()
	s.onDone = func() { a.hub.recordFiles(f.ID, "out", names, n, total) }
	s.mu.Unlock()
	s.update(func(st *State) {
		st.Phase, st.Files, st.Total, st.NItems = "share", n, total, len(names)
	})
	a.servePeer(s, sc, m)
}

func topNames(m *manifest, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range m.Files {
		top := strings.SplitN(f.P, "/", 2)[0]
		if !seen[top] {
			seen[top] = true
			if len(out) < max {
				out = append(out, top)
			}
		}
	}
	return out
}

func (h *Hub) recordFiles(conv, dir string, names []string, n int, size int64) {
	m := Msg{F: conv, Dir: dir, Kind: "file", Name: strings.Join(names, ", "), N: n, Size: size, St: "sent"}
	if dir == "in" {
		m.New = true
	}
	h.chat.add(m)
	h.bump()
}

// ---------- text messages ----------

func (h *Hub) sendText(f Friend, text, replyTo string) string {
	m := Msg{F: f.ID, Dir: "out", Kind: "text", Text: text, St: "sending"}
	if replyTo != "" {
		if q := h.chat.snippet(replyTo); q != "" {
			m.Re, m.Rq = replyTo, q
		}
	}
	msg := h.chat.add(m)
	h.bump()
	go h.deliver(f.ID, msg.ID)
	return msg.ID
}

// deliver tries to hand a queued message to the friend now.
func (h *Hub) deliver(friendID, id string) {
	h.mu.Lock()
	if h.inflight[id] {
		h.mu.Unlock()
		return
	}
	h.inflight[id] = true
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.inflight, id); h.mu.Unlock() }()
	f, ok := h.friend(friendID)
	msg, ok2 := h.chat.get(id)
	if !ok || !ok2 || msg.St == "sent" {
		return
	}
	h.chat.setStatus(id, "sending")
	h.bump()
	set := h.a.Settings()
	av := set.Av
	rep, err := h.exchange(f, manifest{Name: set.Name, Av: &av, Bio: set.Bio, Kind: "text", Text: msg.Text, ID: id, Re: msg.Re, Rq: msg.Rq})
	if err != nil || !rep.OK {
		h.chat.setStatus(id, "queued")
		h.bump()
		return
	}
	h.chat.setStatus(id, "sent")
	h.updateProfile(f.ID, rep.Name, rep.Av, rep.Bio)
	h.bump()
	h.markNet(f.ID)
}

// flush retries the messages waiting for a friend who just came online.
func (h *Hub) flush(friendID string) {
	if g, ok := h.friendAny(friendID); ok && g.Gone {
		h.deliverUnfriend(g)
		return
	}
	for _, id := range h.chat.queued(friendID) {
		h.deliver(friendID, id)
	}
	for _, m := range h.chat.pendingOps(friendID) {
		h.deliverOp(friendID, m)
	}
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// receiveOp applies an edit or a deletion that a friend made to a message they sent us.
func (h *Hub) receiveOp(sc *secConn, f Friend, m *manifest) {
	if m.Op == "unfriend" { // the friend removed us
		rj, _ := json.Marshal(map[string]any{"ok": true})
		sc.send(fReply, rj)
		time.Sleep(200 * time.Millisecond)
		h.forget(f.ID)
		return
	}
	if msg, ok := h.chat.get(m.ID); ok && msg.F == f.ID && msg.Dir == "in" && msg.Kind == "text" {
		switch m.Op {
		case "edit":
			if m.Text != "" && textFits(m.Text) {
				h.chat.setText(m.ID, m.Text, true)
			}
		case "del":
			h.chat.del(m.ID)
		}
		h.bump()
	}
	rj, _ := json.Marshal(map[string]any{"ok": true})
	sc.send(fReply, rj)
}

// deliverOp tells the friend about an edit or deletion; it is retried until it gets through.
func (h *Hub) deliverOp(friendID string, msg Msg) {
	key := "op:" + msg.ID
	h.mu.Lock()
	if h.inflight[key] {
		h.mu.Unlock()
		return
	}
	h.inflight[key] = true
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.inflight, key); h.mu.Unlock() }()
	f, ok := h.friend(friendID)
	if !ok {
		return
	}
	set := h.a.Settings()
	av := set.Av
	rep, err := h.exchange(f, manifest{Name: set.Name, Av: &av, Bio: set.Bio, Kind: "op", Op: msg.Pend, ID: msg.ID, Text: msg.Text})
	if err != nil || !rep.OK {
		return
	}
	if msg.Pend == "del" {
		h.chat.del(msg.ID) // the tombstone has done its job
	} else {
		h.chat.setPend(msg.ID, "")
	}
	h.bump()
}

// ---------- what the UI sees ----------

func (h *Hub) snapshot() map[string]any {
	set := h.a.Settings()
	now := time.Now()
	h.mu.Lock()
	friends := []Friend{}
	for _, f := range h.friends {
		if !f.Gone {
			friends = append(friends, f)
		}
	}
	limited := !h.limitedAt.IsZero() && time.Since(h.limitedAt) < time.Hour
	pres := map[string]*presence{}
	for k, v := range h.pres {
		c := *v
		pres[k] = &c
	}
	h.mu.Unlock()
	type row struct {
		m  map[string]any
		on bool
		ts int64
	}
	rows := make([]row, 0, len(friends))
	online := 0
	for _, f := range friends {
		on, via := pres[f.ID].online(now)
		unread, queued, last, has := h.chat.info(f.ID)
		m := map[string]any{"id": f.ID, "name": f.Name, "av": f.Av, "online": on, "via": via,
			"auto": f.Auto, "hide": f.Hide, "mine": f.Mine, "unread": unread, "queued": queued, "bio": f.Bio}
		if has {
			m["last"] = previewOf(last)
			m["ts"] = last.TS
		}
		if on {
			online++
		}
		rows = append(rows, row{m, on, last.TS})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].on != rows[j].on {
			return rows[i].on
		}
		if rows[i].ts != rows[j].ts {
			return rows[i].ts > rows[j].ts
		}
		return fmt.Sprint(rows[i].m["name"]) < fmt.Sprint(rows[j].m["name"])
	})
	list := make([]map[string]any, len(rows))
	for i, r := range rows {
		list[i] = r.m
	}
	return map[string]any{"on": set.Friends, "seq": h.seq.Load(), "list": list, "online": online, "limited": limited}
}

func previewOf(m Msg) string {
	t := m.Text
	if m.Kind == "file" {
		t = m.Name
	}
	t = strings.Join(strings.Fields(t), " ")
	if r := []rune(t); len(r) > 60 {
		t = string(r[:60]) + "…"
	}
	return t
}

// ---------- kept-open connections to friends ----------
//
// Opening a connection over the internet costs a few messages on the mailbox server (the public
// one only allows a few hundred a day) and a few seconds. So a connection that has just been
// used for a message stays open for a while and the next messages simply use it.

type link struct {
	mu   sync.Mutex
	sc   *secConn
	cs   *Session
	last atomic.Int64 // unix nanoseconds of the last use
}

type reply struct {
	OK   bool    `json:"ok"`
	Name string  `json:"name"`
	Av   *Avatar `json:"av"`
	Bio  string  `json:"bio"`
}

var errUnfriended = errors.New("the friend has removed us")

func (l *link) roundTrip(m manifest) (reply, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mj, _ := json.Marshal(m)
	if err := l.sc.send(fManifest, mj); err != nil {
		return reply{}, err
	}
	l.sc.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	defer l.sc.conn.SetReadDeadline(time.Time{})
	for {
		typ, data, bp, err := l.sc.recv()
		if err != nil {
			return reply{}, err
		}
		switch typ {
		case fReply:
			var r reply
			json.Unmarshal(data, &r)
			putBuf(bp)
			l.last.Store(time.Now().UnixNano())
			return r, nil
		case fError:
			msg := string(data)
			putBuf(bp)
			if msg == "unfriend" {
				return reply{}, errUnfriended
			}
			return reply{}, errors.New(msg)
		default:
			putBuf(bp)
		}
	}
}

func (h *Hub) friendLock(id string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	lk := h.linkLocks[id]
	if lk == nil {
		lk = &sync.Mutex{}
		h.linkLocks[id] = lk
	}
	return lk
}

// linkFor returns the open connection to a friend, or opens one (fresh = it is new).
func (h *Hub) linkFor(f Friend) (l *link, fresh bool, err error) {
	lk := h.friendLock(f.ID)
	lk.Lock()
	defer lk.Unlock()
	h.mu.Lock()
	l = h.links[f.ID]
	h.mu.Unlock()
	if l != nil && time.Since(time.Unix(0, l.last.Load())) < linkIdle {
		return l, false, nil
	}
	if l != nil {
		h.dropLink(f.ID, l)
	}
	set := h.a.Settings()
	cs := newSession("link", nil)
	sc, err := h.connect(cs, f, set)
	if err != nil {
		cs.kill()
		return nil, true, err
	}
	l = &link{sc: sc, cs: cs}
	l.last.Store(time.Now().UnixNano())
	h.mu.Lock()
	h.links[f.ID] = l
	h.mu.Unlock()
	return l, true, nil
}

func (h *Hub) dropLink(id string, l *link) {
	h.mu.Lock()
	if h.links[id] == l {
		delete(h.links, id)
	}
	h.mu.Unlock()
	l.sc.conn.Close()
	l.cs.kill()
}

func (h *Hub) dropLinkFor(id string) {
	h.mu.Lock()
	l := h.links[id]
	h.mu.Unlock()
	if l != nil {
		h.dropLink(id, l)
	}
}

func (h *Hub) dropAllLinks() {
	h.mu.Lock()
	ls := map[string]*link{}
	for id, l := range h.links {
		ls[id] = l
	}
	h.mu.Unlock()
	for id, l := range ls {
		h.dropLink(id, l)
	}
}

func (h *Hub) closeIdleLinks() {
	h.mu.Lock()
	ls := map[string]*link{}
	for id, l := range h.links {
		if time.Since(time.Unix(0, l.last.Load())) > linkIdle {
			ls[id] = l
		}
	}
	h.mu.Unlock()
	for id, l := range ls {
		h.dropLink(id, l)
	}
}

// exchange sends one manifest to a friend and returns the answer. A connection that has gone
// stale (the friend restarted, the network changed) is replaced by a new one once.
func (h *Hub) exchange(f Friend, m manifest) (reply, error) {
	for {
		l, fresh, err := h.linkFor(f)
		if err != nil {
			return reply{}, err
		}
		rep, err := l.roundTrip(m)
		if err == nil {
			return rep, nil
		}
		h.dropLink(f.ID, l)
		if errors.Is(err, errUnfriended) {
			h.forget(f.ID)
			return reply{}, err
		}
		if fresh {
			return reply{}, err
		}
	}
}
