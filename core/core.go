package core

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/schollz/pake/v3"
)

const (
	basePort  = 47800
	portSpan  = 10
	discPort  = 47790
	chunkSize = 1 << 20
	maxFails  = 5
	maxPeers  = 10
	alphabet  = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
	appName   = "P.I.B.U."
)

const (
	fManifest byte = 1
	fReply    byte = 2
	fData     byte = 3
	fDone     byte = 4
	fAck      byte = 5
	fCtl      byte = 6
	fPing     byte = 7
	fPong     byte = 8
	fError    byte = 9
	fTest     byte = 10
	fTestEnd  byte = 11
	fProg     byte = 12
	fHello    byte = 13 // friend pairing: id, name, avatar
	fFriend   byte = 14 // friend pairing: 'Y' accepted / 'N' declined
	fCopied   byte = 15 // a text that came with a code was copied by the receiver
)

var errBadCode = errors.New("badcode")
var errCancelled = errors.New("cancelled")

var chunkDelay time.Duration // tests only

// Queue depths in 1 MB chunks. A deep receive queue keeps the network busy while the
// disk catches up after a hiccup (antivirus scan, cache flush).
var (
	recvQueue = 48
	sendQueue = 16
)

// SetLowMemory shrinks the queues (phones).
func SetLowMemory() { recvQueue, sendQueue = 12, 6 }

// ---------- settings (stored next to the exe, never in AppData) ----------

type Avatar struct {
	K string `json:"k"` // i = initials, g = geometric, u = uploaded image
	C string `json:"c"`
	D string `json:"d,omitempty"`
}

type Settings struct {
	Lang     string `json:"lang"`
	Accent   string `json:"accent"`
	Theme    string `json:"theme"`
	Name     string `json:"name"`
	Dest     string `json:"dest"`
	DestName string `json:"destName"`
	Av       Avatar `json:"av"`
	Sounds   bool   `json:"sounds"`
	Tray     bool   `json:"tray"`
	Notify   bool   `json:"notify"`
	Internet bool   `json:"internet"`

	// friends and messages
	Friends     bool   `json:"friends"`     // friend features on
	AddMode     string `json:"addMode"`     // who may add me with my code: ask | auto | off
	ShowOnline  bool   `json:"showOnline"`  // let friends see that I am online
	Background  bool   `json:"background"`  // Android: stay online while the app is in the background
	KeepHistory bool   `json:"keepHistory"` // keep message history on this device
	HistoryDays int    `json:"historyDays"` // delete messages older than this (0 = never)
	Mailbox     string `json:"mailbox"`
	Bio         string `json:"bio"`    // "about me", shown to friends
	Volume      int    `json:"volume"` // loudness of the interface sounds, 0-100     // own ntfy server for internet presence (empty = public ntfy.sh)
}

func defaultSettings() Settings {
	name := os.Getenv("USERNAME")
	if name == "" {
		name = os.Getenv("USER")
	}
	if name == "" {
		name = "Friend"
	}
	home, _ := os.UserHomeDir()
	return Settings{Accent: "#7C9CFF", Theme: "dark", Name: name, Dest: filepath.Join(home, "Downloads"),
		Av: Avatar{K: "i", C: "#7C9CFF"}, Sounds: true, Tray: false, Notify: true, Internet: true,
		Friends: true, AddMode: "ask", ShowOnline: true, KeepHistory: true, HistoryDays: 30, Volume: 70}
}

// ---------- state shown in the UI ----------

type PeerState struct {
	ID       int     `json:"id"`
	Name     string  `json:"name"`
	Av       *Avatar `json:"av,omitempty"`
	Phase    string  `json:"phase"` // offer transfer cancelAsk done error
	Done     int64   `json:"done"`
	Total    int64   `json:"total"`
	Speed    float64 `json:"speed"`
	RTT      float64 `json:"rtt"`
	Paused   bool    `json:"paused"`
	PausedBy string  `json:"pausedBy"`
	ErrKey   string  `json:"errKey"`
	ErrMsg   string  `json:"errMsg"`
	Elapsed  float64 `json:"elapsed"`
	Cur      string  `json:"cur"`
	Via      string  `json:"via"`              // tcp or p2p
	Copied   bool    `json:"copied,omitempty"` // text shares: the receiver has copied the text
	Test     string  `json:"test"`             // "", running, done
	TestMBps float64 `json:"testMBps"`
}

type State struct {
	Phase  string      `json:"phase"` // home searching connecting share recv error
	Role   string      `json:"role"`
	Code   string      `json:"code"`
	Addrs  []string    `json:"addrs"`
	Locked bool        `json:"locked"`
	Net    string      `json:"net"`
	Items  []string    `json:"items"`
	NItems int         `json:"nItems"`
	Files  int         `json:"files"`
	Total  int64       `json:"total"`
	ErrKey string      `json:"errKey"`
	ErrMsg string      `json:"errMsg"`
	Dest   string      `json:"dest"`
	Peers  []PeerState `json:"peers"`
	To     string      `json:"to,omitempty"`    // sending to this friend (no code)
	Text   string      `json:"text,omitempty"`  // received text (phase "text")
	From   string      `json:"from,omitempty"`  // who sent that text
	TextN  int         `json:"textN,omitempty"` // length of the text being shared
	Pair   *PairInfo   `json:"pair,omitempty"`  // adding a friend (phase "pair")
}

// ---------- secure channel ----------

var bufPool = sync.Pool{New: func() any { b := make([]byte, chunkSize+64); return &b }}

func getBuf() *[]byte { return bufPool.Get().(*[]byte) }
func putBuf(b *[]byte) {
	if b != nil {
		bufPool.Put(b)
	}
}

type secConn struct {
	conn       net.Conn
	enc, dec   cipher.AEAD
	encN, decN uint64
	nw, nr     [12]byte
	wmu        sync.Mutex
	cbuf       []byte
	key        []byte // PAKE session key (used to derive a friendship secret)
}

func (s *secConn) sendPlain(plain []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	binary.BigEndian.PutUint64(s.nw[4:], s.encN)
	s.encN++
	s.cbuf = append(s.cbuf[:0], 0, 0, 0, 0)
	s.cbuf = s.enc.Seal(s.cbuf, s.nw[:], plain, nil)
	binary.BigEndian.PutUint32(s.cbuf, uint32(len(s.cbuf)-4))
	_, err := s.conn.Write(s.cbuf)
	return err
}

func (s *secConn) send(typ byte, data []byte) error {
	return s.sendPlain(append([]byte{typ}, data...))
}

// recv returns a pooled buffer; the caller must putBuf it when done with data.
func (s *secConn) recv() (byte, []byte, *[]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(s.conn, h[:]); err != nil {
		return 0, nil, nil, err
	}
	n := int(binary.BigEndian.Uint32(h[:]))
	if n < 17 || n > chunkSize+64 {
		return 0, nil, nil, errors.New("bad frame")
	}
	bp := getBuf()
	buf := (*bp)[:n]
	if _, err := io.ReadFull(s.conn, buf); err != nil {
		putBuf(bp)
		return 0, nil, nil, err
	}
	binary.BigEndian.PutUint64(s.nr[4:], s.decN)
	s.decN++
	plain, err := s.dec.Open(buf[:0], s.nr[:], buf, nil)
	if err != nil {
		putBuf(bp)
		return 0, nil, nil, errors.New("decryption failed")
	}
	return plain[0], plain[1:], bp, nil
}

func writeRaw(c net.Conn, b []byte) error {
	buf := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(buf, uint16(len(b)))
	copy(buf[2:], b)
	_, err := c.Write(buf)
	return err
}

func readRaw(c net.Conn) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(h[:]))
	_, err := io.ReadFull(c, b)
	return b, err
}

func mac(key []byte, label string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(label))
	return m.Sum(nil)
}

func normCode(c string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(alphabet, r) {
			return r
		}
		return -1
	}, strings.ToUpper(c))
}

func tune(c net.Conn) {
	if t, ok := c.(*net.TCPConn); ok {
		t.SetNoDelay(true)
	}
}

// role 0 = sender (listener), role 1 = receiver (dialer).
func handshake(c net.Conn, code string, role int) (*secConn, error) {
	tune(c)
	c.SetDeadline(time.Now().Add(20 * time.Second))
	defer c.SetDeadline(time.Time{})
	p, err := pake.InitCurve([]byte(code), role, "siec")
	if err != nil {
		return nil, err
	}
	if role == 0 {
		if err = writeRaw(c, p.Bytes()); err != nil {
			return nil, err
		}
		b, err := readRaw(c)
		if err != nil {
			return nil, err
		}
		if err = p.Update(b); err != nil {
			return nil, errBadCode
		}
	} else {
		b, err := readRaw(c)
		if err != nil {
			return nil, err
		}
		if err = p.Update(b); err != nil {
			return nil, errBadCode
		}
		if err = writeRaw(c, p.Bytes()); err != nil {
			return nil, err
		}
	}
	sk, err := p.SessionKey()
	if err != nil {
		return nil, errBadCode
	}
	kc, _ := hkdf.Key(sha256.New, sk, nil, "pibu confirm", 32)
	if role == 1 {
		if err = writeRaw(c, mac(kc, "receiver")); err != nil {
			return nil, err
		}
		m, err := readRaw(c)
		if err != nil || !hmac.Equal(m, mac(kc, "sender")) {
			return nil, errBadCode
		}
	} else {
		m, err := readRaw(c)
		if err != nil {
			return nil, err
		}
		if !hmac.Equal(m, mac(kc, "receiver")) {
			return nil, errBadCode
		}
		if err = writeRaw(c, mac(kc, "sender")); err != nil {
			return nil, err
		}
	}
	ks, _ := hkdf.Key(sha256.New, sk, nil, "pibu sender->receiver", 32)
	kr, _ := hkdf.Key(sha256.New, sk, nil, "pibu receiver->sender", 32)
	mk := func(k []byte) cipher.AEAD {
		b, _ := aes.NewCipher(k)
		g, _ := cipher.NewGCM(b)
		return g
	}
	sc := &secConn{conn: c, key: sk}
	if role == 0 {
		sc.enc, sc.dec = mk(ks), mk(kr)
	} else {
		sc.enc, sc.dec = mk(kr), mk(ks)
	}
	return sc, nil
}

func genCode() string {
	out := make([]byte, 8)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		n, _ := rand.Int(rand.Reader, max)
		out[i] = alphabet[n.Int64()]
	}
	return string(out)
}

// ---------- one transfer (one connection) ----------

type msg struct {
	typ  byte
	data []byte
	bp   *[]byte
}

type Xfer struct {
	copiedC  chan struct{} // the receiver pressed Copy (text shares)
	sess     *Session
	sc       *secConn
	role     string
	mu       sync.Mutex
	cond     *sync.Cond
	ps       PeerState
	paused   bool
	canceled bool // aborted (by anyone)
	peerCanc bool
	delOnCan bool
	done     atomic.Int64
	start    time.Time
	abortC   chan struct{}
	abortO   sync.Once
	replyC   chan []byte
	ackC     chan struct{}
	decideC  chan bool
	sinks    []Sink
	cur      Sink
	testAt   time.Time
	acked    atomic.Int64
	testN    int64
}

func (s *Session) newXfer(sc *secConn, total int64) *Xfer {
	x := &Xfer{sess: s, sc: sc, role: s.st.Role, abortC: make(chan struct{}),
		replyC: make(chan []byte, 1), ackC: make(chan struct{}, 1), decideC: make(chan bool, 1), copiedC: make(chan struct{}, 1)}
	x.cond = sync.NewCond(&x.mu)
	s.mu.Lock()
	s.nextID++
	via := "p2p"
	if _, ok := sc.conn.(*net.TCPConn); ok {
		via = "tcp"
	}
	x.ps = PeerState{ID: s.nextID, Phase: "offer", Total: total, Via: via}
	s.xs = append(s.xs, x)
	s.mu.Unlock()
	s.addCloser(sc.conn)
	return x
}

func (x *Xfer) update(f func(*PeerState)) { x.mu.Lock(); f(&x.ps); x.mu.Unlock() }

func (x *Xfer) snap() PeerState {
	x.mu.Lock()
	p := x.ps
	x.mu.Unlock()
	if p.Phase == "transfer" || p.Phase == "cancelAsk" {
		p.Done = x.progress()
		p.Elapsed = time.Since(x.start).Seconds()
	}
	return p
}

func (x *Xfer) over() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.ps.Phase == "done" || x.ps.Phase == "error"
}

func (x *Xfer) abort() {
	x.abortO.Do(func() {
		x.mu.Lock()
		x.canceled = true
		x.mu.Unlock()
		close(x.abortC)
		x.cond.Broadcast()
		time.AfterFunc(150*time.Millisecond, func() { x.sc.conn.Close() })
	})
}

func (x *Xfer) fail(key string, err error) {
	x.mu.Lock()
	if x.ps.Phase == "done" || x.ps.Phase == "error" {
		x.mu.Unlock()
		return
	}
	x.ps.Phase, x.ps.ErrKey = "error", key
	if err != nil {
		x.ps.ErrMsg = err.Error()
	}
	x.ps.Elapsed = time.Since(x.start).Seconds()
	x.mu.Unlock()
	x.abort()
}

// finishKeep marks the transfer done without closing the connection.
func (x *Xfer) finishKeep() {
	x.mu.Lock()
	if x.ps.Phase == "error" {
		x.mu.Unlock()
		return
	}
	x.ps.Phase, x.ps.Done = "done", x.ps.Total
	x.ps.Elapsed = time.Since(x.start).Seconds()
	x.ps.Paused = false
	name := x.ps.Name
	x.mu.Unlock()
	x.sess.notifyDone(name)
	x.sess.fireDone()
}

func (x *Xfer) finish() {
	x.mu.Lock()
	if x.ps.Phase == "error" {
		x.mu.Unlock()
		return
	}
	x.ps.Phase, x.ps.Done = "done", x.ps.Total
	x.ps.Elapsed = time.Since(x.start).Seconds()
	x.ps.Paused = false
	name := x.ps.Name
	x.mu.Unlock()
	x.abort()
	x.sess.notifyDone(name)
	x.sess.fireDone()
}

func (x *Xfer) setPaused(p bool, by string) {
	x.mu.Lock()
	x.paused = p
	x.ps.Paused = p
	if p {
		x.ps.PausedBy = by
	} else {
		x.ps.PausedBy = ""
	}
	x.mu.Unlock()
	x.cond.Broadcast()
}

func (x *Xfer) waitResume() bool {
	x.mu.Lock()
	for x.paused && !x.canceled {
		x.cond.Wait()
	}
	c := x.canceled
	x.mu.Unlock()
	return !c
}

func (x *Xfer) userPause(p bool) {
	x.setPaused(p, "me")
	x.sc.send(fCtl, []byte{map[bool]byte{true: 'P', false: 'R'}[p]})
}

// progress is what the other side has confirmed: the receiver's own byte count
// on receive, the receiver's acknowledgements on send (so buffers don't inflate it).
func (x *Xfer) progress() int64 {
	if x.role == "send" {
		return x.acked.Load()
	}
	return x.done.Load()
}

func (x *Xfer) beginTransfer() {
	if x.role == "receive" {
		go func() {
			t := time.NewTicker(400 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-x.abortC:
					return
				case <-t.C:
					var b [8]byte
					binary.BigEndian.PutUint64(b[:], uint64(x.done.Load()))
					x.sc.send(fProg, b[:])
				}
			}
		}()
	}
	x.start = time.Now()
	x.update(func(p *PeerState) { p.Phase = "transfer" })
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		last, ema := x.progress(), 0.0
		for {
			select {
			case <-x.abortC:
				return
			case <-t.C:
				cur := x.progress()
				inst := float64(cur-last) / 0.5
				last = cur
				if ema == 0 {
					ema = inst
				} else {
					ema = 0.7*ema + 0.3*inst
				}
				x.mu.Lock()
				if x.paused {
					ema = 0
				}
				x.ps.Speed = ema
				x.mu.Unlock()
			}
		}
	}()
}

func (x *Xfer) pinger() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(time.Now().UnixNano()))
		if x.sc.send(fPing, b[:]) != nil {
			return
		}
		select {
		case <-x.abortC:
			return
		case <-t.C:
		}
	}
}

// readLoop is the only reader of the connection. Control, ping and reply
// frames are handled here; data frames go to `in` (receiver only).
func (x *Xfer) readLoop(in chan<- msg) {
	if in != nil {
		defer close(in)
	}
	for {
		t, data, bp, err := x.sc.recv()
		if err != nil {
			x.mu.Lock()
			skip := x.canceled || x.peerCanc
			x.mu.Unlock()
			if !skip {
				x.fail("lost", err)
			}
			return
		}
		switch t {
		case fPing:
			x.sc.send(fPong, data)
			putBuf(bp)
		case fPong:
			if len(data) == 8 {
				rtt := float64(time.Now().UnixNano()-int64(binary.BigEndian.Uint64(data))) / 1e6
				x.update(func(p *PeerState) { p.RTT = rtt })
			}
			putBuf(bp)
		case fCtl:
			c := byte(0)
			if len(data) > 0 {
				c = data[0]
			}
			putBuf(bp)
			switch c {
			case 'P':
				x.setPaused(true, "peer")
			case 'R':
				x.setPaused(false, "peer")
			case 'T':
				if in == nil {
					x.mu.Lock()
					ok := x.ps.Phase == "offer"
					x.mu.Unlock()
					if ok {
						go x.runTest()
					}
				}
			case 'C':
				x.mu.Lock()
				x.peerCanc = true
				x.mu.Unlock()
				if in != nil {
					in <- msg{typ: fCtl, data: []byte{'C'}}
				} else {
					x.fail("cancelledByPeer", nil)
				}
				return
			}
		case fCopied:
			putBuf(bp)
			x.update(func(p *PeerState) { p.Copied = true })
			select {
			case x.copiedC <- struct{}{}:
			default:
			}
		case fProg:
			if len(data) == 8 {
				x.acked.Store(int64(binary.BigEndian.Uint64(data)))
			}
			putBuf(bp)
		case fTest:
			if x.testAt.IsZero() {
				x.testAt, x.testN = time.Now(), 0
			} else {
				x.testN += int64(len(data))
			}
			putBuf(bp)
		case fTestEnd:
			if !x.testAt.IsZero() {
				d := time.Since(x.testAt).Seconds()
				mb := 0.0
				if d > 0 {
					mb = float64(x.testN) / d / 1e6
				}
				x.update(func(p *PeerState) { p.Test, p.TestMBps = "done", mb })
				x.testAt = time.Time{}
			}
			putBuf(bp)
		case fReply:
			select {
			case x.replyC <- append([]byte{}, data...):
			default:
			}
			putBuf(bp)
		case fAck:
			select {
			case x.ackC <- struct{}{}:
			default:
			}
			putBuf(bp)
		case fError:
			if in != nil {
				in <- msg{typ: t, data: append([]byte{}, data...)}
				putBuf(bp)
			} else {
				x.fail("generic", errors.New(string(data)))
				putBuf(bp)
				return
			}
		default:
			if in == nil {
				putBuf(bp)
				continue
			}
			select {
			case in <- msg{t, data, bp}:
			case <-x.abortC:
				putBuf(bp)
				return
			}
		}
	}
}

// ---------- session (one sharing or one receiving) ----------

type Session struct {
	mu       sync.Mutex
	st       State
	xs       []*Xfer
	nextID   int
	cancel   chan struct{}
	once     sync.Once
	closers  []io.Closer
	accept   chan acceptMsg
	dead     atomic.Bool
	fails    atomic.Int32
	notify   func(kind, who string)
	friend   *Friend   // set when the other side is a friend
	pairC    chan bool // host decision while adding a friend
	onDone   func()    // called once when a transfer finishes (chat history)
	p2pReady func()    // called when the internet rendezvous has been announced
	sc       *secConn  // the channel of a receiving session (to tell the sender that the text was copied)
}

type acceptMsg struct {
	ok   bool
	dest string
}

func newSession(role string, notify func(string, string)) *Session {
	s := &Session{cancel: make(chan struct{}), accept: make(chan acceptMsg, 1), pairC: make(chan bool, 1), notify: notify}
	s.st = State{Phase: "connecting", Role: role}
	return s
}

func (s *Session) isCancelled() bool {
	select {
	case <-s.cancel:
		return true
	default:
		return false
	}
}

func (s *Session) fireDone() {
	s.mu.Lock()
	f := s.onDone
	s.onDone = nil
	s.mu.Unlock()
	if f != nil {
		go f()
	}
}

func (s *Session) notifyDone(who string) {
	if s.notify != nil && !s.dead.Load() {
		s.notify("done", who)
	}
}

func (s *Session) update(f func(*State)) { s.mu.Lock(); f(&s.st); s.mu.Unlock() }

func (s *Session) addCloser(c io.Closer) {
	s.mu.Lock()
	s.closers = append(s.closers, c)
	s.mu.Unlock()
	select {
	case <-s.cancel:
		c.Close()
	default:
	}
}

func (s *Session) stop() {
	s.once.Do(func() {
		close(s.cancel)
		s.mu.Lock()
		cs, xs := s.closers, s.xs
		s.mu.Unlock()
		for _, c := range cs {
			c.Close()
		}
		for _, x := range xs {
			x.abort()
		}
	})
}

func (s *Session) kill() { s.dead.Store(true); s.stop() }

func (s *Session) fail(key string, err error) {
	if s.dead.Load() {
		return
	}
	s.mu.Lock()
	if s.st.Phase == "error" {
		s.mu.Unlock()
		return
	}
	s.st.Phase, s.st.ErrKey = "error", key
	if err != nil {
		s.st.ErrMsg = err.Error()
	}
	s.mu.Unlock()
	s.stop()
}

func (s *Session) snapshot() State {
	s.mu.Lock()
	st := s.st
	xs := append([]*Xfer{}, s.xs...)
	s.mu.Unlock()
	st.Peers = make([]PeerState, 0, len(xs))
	for _, x := range xs {
		st.Peers = append(st.Peers, x.snap())
	}
	return st
}

func (s *Session) active() int {
	s.mu.Lock()
	xs := append([]*Xfer{}, s.xs...)
	s.mu.Unlock()
	n := 0
	for _, x := range xs {
		x.mu.Lock()
		if x.ps.Phase == "transfer" || x.ps.Phase == "offer" {
			n++
		}
		x.mu.Unlock()
	}
	return n
}

func (s *Session) find(id int) *Xfer {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.xs {
		if x.ps.ID == id {
			return x
		}
	}
	return nil
}

// ---------- app ----------

type Selection struct {
	Paths    []string `json:"paths"`
	Files    int      `json:"files"`
	Bytes    int64    `json:"bytes"`
	Scanning bool     `json:"scanning"`
	Names    []string `json:"names"`
}

type App struct {
	mu        sync.Mutex
	sess      *Session
	sel       Selection
	set       Settings
	setPath   string
	dataDir   string
	selGen    int
	dropSeq   int
	dropErr   int
	dropCalls int
	dropLast  int
	lang      string
	fs        FS
	disk      diskState
	hub       *Hub
	OnNotify  func(kind, who string) // set by the window layer
}

// NewApp creates the app. dataDir is where settings are stored ("" = memory only).
func NewApp(dataDir string) *App {
	a := &App{set: defaultSettings(), lang: "en", fs: osFS{}}
	if dataDir != "" {
		os.MkdirAll(dataDir, 0o755)
		a.dataDir = dataDir
		a.setPath = filepath.Join(dataDir, "pibu.settings.json")
		if b, err := os.ReadFile(a.setPath); err == nil {
			json.Unmarshal(b, &a.set)
		}
	}
	a.hub = newHub(a, dataDir)
	return a
}

// ForceDest fixes the download location (Android uses Download/PIBU).
func (a *App) ForceDest(d string) { a.mu.Lock(); a.set.Dest = d; a.mu.Unlock() }

// HasSession reports whether sharing or receiving is in progress.
func (a *App) HasSession() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.sess != nil }

// SetFS replaces the storage backend (used on Android).
func (a *App) SetFS(f FS) { a.mu.Lock(); a.fs = f; a.mu.Unlock() }

func (a *App) Lang() string { a.mu.Lock(); defer a.mu.Unlock(); return a.lang }

func (a *App) SaveSettings(js string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	json.Unmarshal([]byte(js), &a.set)
	if a.set.AddMode != "auto" && a.set.AddMode != "off" {
		a.set.AddMode = "ask"
	}
	if a.set.HistoryDays < 0 {
		a.set.HistoryDays = 0
	}
	a.set.Mailbox = cleanMailbox(a.set.Mailbox)
	a.set.Bio = cleanBio(a.set.Bio)
	if a.set.Volume < 0 {
		a.set.Volume = 0
	} else if a.set.Volume > 100 {
		a.set.Volume = 100
	}
	go a.hub.apply()
	if a.setPath == "" {
		return "memory"
	}
	b, _ := json.MarshalIndent(a.set, "", "  ")
	tmp := a.setPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return "memory"
	}
	if err := os.Rename(tmp, a.setPath); err != nil {
		os.Remove(tmp)
		return "memory"
	}
	return "ok"
}

func (a *App) SettingsJSON() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, _ := json.Marshal(a.set)
	return string(b)
}

func (a *App) SetLang(l string) { a.mu.Lock(); a.lang = l; a.mu.Unlock() }

func (a *App) Settings() Settings { a.mu.Lock(); defer a.mu.Unlock(); return a.set }

func (a *App) StateJSON() string {
	a.mu.Lock()
	s, sel, seq, disk, derr := a.sess, a.sel, a.dropSeq, a.disk, a.dropErr
	calls, lastN := a.dropCalls, a.dropLast
	a.mu.Unlock()
	st := State{Phase: "home"}
	if s != nil {
		st = s.snapshot()
	}
	b, _ := json.Marshal(map[string]any{"s": st, "sel": sel, "drop": seq, "dropErr": derr, "dropCalls": calls, "dropLast": lastN, "disk": disk, "fr": a.hub.snapshot()})
	return string(b)
}

func (a *App) ActiveTransfers() int {
	a.mu.Lock()
	s := a.sess
	a.mu.Unlock()
	if s == nil {
		return 0
	}
	return s.active()
}

func (a *App) notifyFn(kind, who string) {
	if a.OnNotify != nil {
		a.OnNotify(kind, who)
	}
}

func (a *App) AddToSelection(paths []string) {
	a.mu.Lock()
	have := map[string]bool{}
	for _, p := range a.sel.Paths {
		have[p] = true
	}
	for _, p := range paths {
		if !have[p] {
			a.sel.Paths = append(a.sel.Paths, p)
		}
	}
	a.sel.Scanning = true
	a.selGen++
	gen := a.selGen
	all := append([]string{}, a.sel.Paths...)
	a.sel.Names = nil
	for _, p := range all {
		a.sel.Names = append(a.sel.Names, a.fs.Name(p))
	}
	a.mu.Unlock()
	go func() {
		f, b := scanPaths(a.fs, all)
		a.mu.Lock()
		if gen == a.selGen {
			a.sel.Files, a.sel.Bytes, a.sel.Scanning = f, b, false
		}
		a.mu.Unlock()
	}()
}

func (a *App) DropFiles(paths []string) {
	a.mu.Lock()
	a.dropCalls++
	a.dropLast = len(paths)
	busy := a.sess != nil
	if !busy && len(paths) == 0 {
		a.dropErr++
	}
	a.mu.Unlock()
	if busy || len(paths) == 0 {
		return
	}
	a.AddToSelection(paths)
	a.mu.Lock()
	a.dropSeq++
	a.mu.Unlock()
}

func (a *App) ClearSelection() {
	a.mu.Lock()
	a.sel = Selection{}
	a.selGen++
	a.mu.Unlock()
}

func (a *App) RemoveFromSelection(i int) {
	a.mu.Lock()
	if i >= 0 && i < len(a.sel.Paths) {
		rest := append(append([]string{}, a.sel.Paths[:i]...), a.sel.Paths[i+1:]...)
		a.sel = Selection{}
		a.mu.Unlock()
		if len(rest) > 0 {
			a.AddToSelection(rest)
		} else {
			a.ClearSelection()
		}
		return
	}
	a.mu.Unlock()
}

func (a *App) Cancel() {
	a.mu.Lock()
	s := a.sess
	a.sess = nil
	a.mu.Unlock()
	if s != nil {
		s.kill()
	}
}

func (a *App) session() *Session { a.mu.Lock(); defer a.mu.Unlock(); return a.sess }

// per-transfer controls (id identifies a recipient; the receiver has id 1)
func (a *App) XferPause(id int, p bool) {
	if s := a.session(); s != nil {
		if x := s.find(id); x != nil && !x.over() {
			x.userPause(p)
		}
	}
}

func (a *App) XferCancel(id int, del bool) {
	s := a.session()
	if s == nil {
		return
	}
	x := s.find(id)
	if x == nil || x.over() {
		return
	}
	x.mu.Lock()
	x.delOnCan = del
	x.mu.Unlock()
	x.sc.send(fCtl, []byte{'C'})
	if x.role == "send" {
		x.fail("cancelled", nil)
	} else {
		x.abort()
	}
}

func (a *App) XferDecide(id int, del bool) {
	if s := a.session(); s != nil {
		if x := s.find(id); x != nil {
			select {
			case x.decideC <- del:
			default:
			}
		}
	}
}

func (a *App) Accept(ok bool, dest string) {
	a.mu.Lock()
	s := a.sess
	if ok && dest != "" {
		a.set.Dest = dest
	}
	a.mu.Unlock()
	if s != nil {
		select {
		case s.accept <- acceptMsg{ok, dest}:
		default:
		}
	}
}

// ----- send (one code, many recipients) -----

func (a *App) StartSend() { a.StartSendCode("") }

// StartSendCode shares the selected files and/or a text with one code. The receiver gets the
// text in a block it can copy, next to the files.
func (a *App) StartSendCode(text string) {
	text = strings.TrimSpace(text)
	if text != "" && !textFits(text) {
		return
	}
	a.mu.Lock()
	if a.sess != nil || (len(a.sel.Paths) == 0 && text == "") {
		a.mu.Unlock()
		return
	}
	paths := append([]string{}, a.sel.Paths...)
	set := a.set
	s := newSession("send", a.notifyFn)
	a.sess = s
	a.sel = Selection{}
	a.selGen++
	a.mu.Unlock()
	go a.runSend(s, paths, set, text)
}

// StartSendText shares a text message with a code, like files.
func (a *App) StartSendText(text string) {
	text = strings.TrimSpace(text)
	if text == "" || !textFits(text) {
		return
	}
	a.mu.Lock()
	if a.sess != nil {
		a.mu.Unlock()
		return
	}
	set := a.set
	s := newSession("send", a.notifyFn)
	a.sess = s
	a.mu.Unlock()
	go a.runSend(s, nil, set, text)
}

func (a *App) runSend(s *Session, paths []string, set Settings, text string) {
	var m *manifest
	var err error
	if len(paths) == 0 && text != "" { // text only
		m = &manifest{Name: set.Name, Bio: set.Bio, Kind: "text", Text: text}
	} else if m, err = buildManifest(a.fs, paths, set.Name); err != nil {
		s.fail("nofiles", err)
		return
	} else {
		m.Text = text // files, and a text that comes along (may be empty)
	}
	av := set.Av
	m.Av = &av
	var ln net.Listener
	port := 0
	for p := basePort; p < basePort+portSpan; p++ {
		if ln, err = net.Listen("tcp4", fmt.Sprintf(":%d", p)); err == nil {
			port = p
			break
		}
	}
	if ln == nil {
		s.fail("port", err)
		return
	}
	s.addCloser(ln)
	go answerDiscovery(port, s.cancel)
	code := genCode()
	addrs := localAddrs()
	for i := range addrs {
		addrs[i] = fmt.Sprintf("%s:%d", addrs[i], port)
	}
	s.update(func(st *State) {
		st.Phase, st.Code, st.Addrs = "share", code[:4]+"-"+code[4:], addrs
		st.Files, st.Total = len(m.Files), m.Total
		st.NItems = len(paths)
		st.TextN = len([]rune(text))
	})
	onConn := func(c net.Conn) {
		if s.fails.Load() >= maxFails {
			c.Close()
			return
		}
		sc, err := handshake(c, code, 0)
		if err != nil {
			c.Close()
			if errors.Is(err, errBadCode) && s.fails.Add(1) >= maxFails {
				s.update(func(st *State) { st.Locked = true })
				ln.Close()
			}
			return
		}
		if s.active() >= maxPeers {
			sc.send(fError, []byte("busy"))
			c.Close()
			return
		}
		a.servePeer(s, sc, m)
	}
	if set.Internet {
		go a.p2pHost(s, code, func(c net.Conn) { s.addCloser(c); onConn(c) })
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.addCloser(c)
		go onConn(c)
	}
}

func (a *App) servePeer(s *Session, sc *secConn, m *manifest) {
	x := s.newXfer(sc, m.Total)
	go x.readLoop(nil)
	mj, _ := json.Marshal(m)
	if err := sc.send(fManifest, mj); err != nil {
		x.fail("lost", err)
		return
	}
	var rb []byte
	select {
	case rb = <-x.replyC:
	case <-x.abortC:
		return
	case <-time.After(10 * time.Minute):
		x.fail("lost", nil)
		return
	}
	var rep struct {
		Ok   bool    `json:"ok"`
		Name string  `json:"name"`
		Av   *Avatar `json:"av"`
	}
	json.Unmarshal(rb, &rep)
	if !rep.Ok {
		x.update(func(p *PeerState) { p.Name = rep.Name; p.Av = rep.Av })
		x.fail("declined", nil)
		return
	}
	if rep.Av != nil && len(rep.Av.D) > 60000 {
		rep.Av.D = ""
	}
	x.update(func(p *PeerState) { p.Name = rep.Name; p.Av = rep.Av })
	if m.Kind == "text" { // nothing to stream: the receiver already has the text
		x.start = time.Now()
		x.finishKeep()
		select { // stay connected: the receiver tells us when the text has been copied
		case <-x.copiedC:
		case <-x.abortC:
		case <-time.After(30 * time.Minute):
		}
		x.abort()
		return
	}
	x.beginTransfer()
	go x.pinger()
	if err := x.sendFiles(a.fs, m); err != nil {
		if !x.canceledNow() {
			x.fail("generic", err)
		}
		return
	}
	if err := sc.send(fDone, nil); err != nil {
		x.fail("lost", err)
		return
	}
	select {
	case <-x.ackC:
		x.finish()
	case <-x.abortC:
	case <-time.After(60 * time.Second):
		x.fail("lost", nil)
	}
}

func (x *Xfer) canceledNow() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.canceled }

type chunk struct {
	bp  *[]byte
	n   int
	cur string
	err error
}

func (x *Xfer) sendFiles(fsys FS, m *manifest) error {
	ch := make(chan chunk, sendQueue)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(ch)
		put := func(c chunk) bool {
			select {
			case ch <- c:
				return true
			case <-stop:
				putBuf(c.bp)
				return false
			}
		}
		for _, f := range m.Files {
			fh, err := fsys.Open(f.id)
			if err != nil {
				put(chunk{err: err})
				return
			}
			rem := f.S
			first := true
			for rem > 0 {
				bp := getBuf()
				n := int64(chunkSize)
				if rem < n {
					n = rem
				}
				buf := *bp
				buf[0] = fData
				if _, err := io.ReadFull(fh, buf[1:1+n]); err != nil {
					putBuf(bp)
					fh.Close()
					put(chunk{err: errors.New("file changed: " + f.P)})
					return
				}
				c := chunk{bp: bp, n: int(n)}
				if first {
					c.cur, first = f.P, false
				}
				if !put(c) {
					fh.Close()
					return
				}
				rem -= n
			}
			if first { // empty file: still announce the name
				if !put(chunk{cur: f.P}) {
					fh.Close()
					return
				}
			}
			fh.Close()
		}
	}()
	for c := range ch {
		if c.err != nil {
			x.sc.send(fError, []byte(c.err.Error()))
			return c.err
		}
		if c.cur != "" {
			cur := c.cur
			x.update(func(p *PeerState) { p.Cur = cur })
		}
		if c.bp == nil {
			continue
		}
		if !x.waitResume() {
			putBuf(c.bp)
			return errors.New("cancelled")
		}
		err := x.sc.sendPlain((*c.bp)[:1+c.n])
		putBuf(c.bp)
		if err != nil {
			return err
		}
		x.done.Add(int64(c.n))
		if chunkDelay > 0 {
			time.Sleep(chunkDelay)
		}
	}
	if x.canceledNow() {
		return errors.New("cancelled")
	}
	return nil
}

// ----- receive -----

func (a *App) StartReceive(code, addr string) {
	a.mu.Lock()
	if a.sess != nil {
		a.mu.Unlock()
		return
	}
	s := newSession("receive", a.notifyFn)
	a.sess = s
	set := a.set
	a.mu.Unlock()
	go a.runReceive(s, normCode(code), strings.TrimSpace(addr), set)
}

type target struct {
	parts []string
	size  int64
}

// dialCode finds the sender of a code (same network first, then the internet) and
// returns the secure channel. On failure it reports the error on s and returns nil.
func (a *App) dialCode(s *Session, code, addr string, set Settings) *secConn {
	var sc *secConn
	bad := false
	lanFound := 0
	var p2pErr error
	tryTCP := func(cands []cand) {
		for _, c := range cands {
			select {
			case <-s.cancel:
				return
			default:
			}
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort(c.ip, strconv.Itoa(c.port)), 3*time.Second)
			if err != nil {
				continue
			}
			s.addCloser(conn)
			got, err := handshake(conn, code, 1)
			if err != nil {
				conn.Close()
				if errors.Is(err, errBadCode) {
					bad = true
				}
				continue
			}
			sc = got
			return
		}
	}
	if addr != "" {
		var cands []cand
		host, ps, err := net.SplitHostPort(addr)
		if err != nil {
			host, ps = addr, ""
		}
		if ps != "" {
			p, _ := strconv.Atoi(ps)
			cands = []cand{{host, p}}
		} else {
			for p := basePort; p < basePort+portSpan; p++ {
				cands = append(cands, cand{host, p})
			}
		}
		s.update(func(st *State) { st.Phase = "connecting" })
		tryTCP(cands)
	} else {
		if lanDiscovery {
			s.update(func(st *State) { st.Phase = "searching" })
			if cands := discover(3*time.Second, s.cancel); len(cands) > 0 {
				lanFound = len(cands)
				s.update(func(st *State) { st.Phase = "connecting" })
				tryTCP(cands)
			}
		}
		if sc == nil && !bad && set.Internet {
			s.update(func(st *State) { st.Phase, st.Net = "connecting", "internet" })
			conn, err := a.p2pDial(s, code)
			p2pErr = err
			if err == nil {
				s.addCloser(conn)
				got, err := handshake(conn, code, 1)
				if err != nil {
					conn.Close()
					if errors.Is(err, errBadCode) {
						bad = true
					}
				} else {
					sc = got
				}
			}
		}
	}
	if sc == nil {
		if bad {
			s.fail("badcode", nil)
		} else if errors.Is(p2pErr, errP2PBlocked) {
			s.fail("p2p", p2pErr)
		} else if errors.Is(p2pErr, errMailbox) {
			s.fail("mailbox", p2pErr)
		} else {
			detail := fmt.Sprintf("network: %d found", lanFound)
			if set.Internet {
				detail += "; internet: "
				if p2pErr != nil {
					detail += p2pErr.Error()
				} else {
					detail += "not tried"
				}
			}
			s.fail("notfound", errors.New(detail))
		}
		return nil
	}
	return sc
}

func (a *App) runReceive(s *Session, code, addr string, set Settings) {
	sc := a.dialCode(s, code, addr, set)
	if sc == nil {
		return
	}
	a.receiveOn(s, sc, set, nil)
}

// receiveOn runs the receiving side over an established secure channel. pre is a
// manifest that was already read from it (friend connections), or nil.
func (a *App) receiveOn(s *Session, sc *secConn, set Settings, pre []byte) {
	s.mu.Lock()
	s.sc = sc
	s.mu.Unlock()
	x := s.newXfer(sc, 0)
	in := make(chan msg, recvQueue)
	if pre != nil {
		in <- msg{typ: fManifest, data: pre}
	}
	go x.readLoop(in)
	var m manifest
	select {
	case first, ok := <-in:
		if !ok {
			return
		}
		if first.typ != fManifest || json.Unmarshal(first.data, &m) != nil || (len(m.Files) == 0 && m.Kind != "text") {
			x.fail("generic", errors.New("bad manifest"))
			return
		}
		putBuf(first.bp)
	case <-s.cancel:
		return
	}
	if m.Kind == "text" {
		a.receiveCodeText(s, x, sc, &m, set)
		return
	}
	var tg []target
	tops := []string{}
	topDir := map[string]bool{}
	seen := map[string]bool{}
	for _, f := range m.Files {
		if f.S < 0 {
			x.fail("generic", errors.New("bad size"))
			return
		}
		raw := strings.Split(f.P, "/")
		parts := make([]string, len(raw))
		for i, p := range raw {
			cp, ok := cleanPart(p)
			if !ok {
				x.fail("generic", errors.New("unsafe path"))
				return
			}
			parts[i] = cp
		}
		if !seen[parts[0]] {
			seen[parts[0]] = true
			tops = append(tops, parts[0])
		}
		if len(parts) > 1 {
			topDir[parts[0]] = true
		}
		tg = append(tg, target{parts, f.S})
	}
	if m.Av != nil && len(m.Av.D) > 60000 {
		m.Av.D = ""
	}
	s.update(func(st *State) {
		st.Phase, st.Files, st.Total, st.NItems = "recv", len(m.Files), m.Total, len(tops)
		for i, t := range tops {
			if i < 5 {
				st.Items = append(st.Items, t)
			}
		}
	})
	x.update(func(p *PeerState) { p.Name, p.Av, p.Total = m.Name, m.Av, m.Total })
	if m.Text != "" { // files come with a text: it is shown (and can be copied) right away
		if !textFits(m.Text) {
			x.fail("generic", errors.New("bad text"))
			return
		}
		s.update(func(st *State) { st.Text = m.Text })
	}
	if f := s.friend; f != nil {
		x.update(func(p *PeerState) { p.Name = f.Name }) // show the name we know, not the one sent
		names, n, total, fid := append([]string{}, tops...), len(m.Files), m.Total, f.ID
		s.mu.Lock()
		s.onDone = func() { a.hub.recordFiles(fid, "in", names, n, total) }
		s.mu.Unlock()
		if f.Auto { // this friend is trusted: no question asked
			select {
			case s.accept <- acceptMsg{true, set.Dest}:
			default:
			}
		}
	}
	go x.pinger()
	var am acceptMsg
	select {
	case am = <-s.accept:
	case <-s.cancel:
		return
	case <-x.abortC:
		return
	}
	rj, _ := json.Marshal(map[string]any{"ok": am.ok, "name": set.Name, "av": set.Av})
	sc.send(fReply, rj)
	if !am.ok {
		time.Sleep(150 * time.Millisecond)
		s.kill()
		a.mu.Lock()
		if a.sess == s {
			a.sess = nil
		}
		a.mu.Unlock()
		return
	}
	if err := a.fs.Prepare(am.dest); err != nil {
		sc.send(fError, []byte(err.Error()))
		x.fail("disk", err)
		return
	}
	resolved := map[string]string{}
	for _, t := range tops {
		resolved[t] = a.fs.UniqueTop(am.dest, t, topDir[t])
	}
	s.update(func(st *State) { st.Dest = am.dest })
	x.beginTransfer()
	x.receiveFiles(a.fs, in, tg, resolved, am.dest)
}

func (x *Xfer) next(in <-chan msg) (msg, bool) {
	select {
	case m, ok := <-in:
		return m, ok
	case <-x.abortC:
		return msg{}, false
	}
}

func (x *Xfer) cleanup(del bool) {
	x.mu.Lock()
	cur, sinks := x.cur, x.sinks
	x.cur = nil
	x.mu.Unlock()
	if cur != nil {
		cur.Abort(!del)
	}
	if del {
		for _, k := range sinks {
			k.Delete()
		}
	}
}

func (x *Xfer) receiveFiles(fsys FS, in <-chan msg, tg []target, resolved map[string]string, dest string) {
	abnormal := func(key string, err error) {
		x.mu.Lock()
		canceled, peer, del := x.canceled, x.peerCanc, x.delOnCan
		x.mu.Unlock()
		switch {
		case peer:
			x.update(func(p *PeerState) { p.Phase = "cancelAsk" })
			select {
			case del = <-x.decideC:
			case <-x.sess.cancel:
			}
			x.cleanup(del)
			x.fail("cancelledByPeer", nil)
		case canceled && key == "":
			x.cleanup(del)
			x.fail("cancelled", nil)
		default:
			x.mu.Lock()
			cur := x.cur
			x.cur = nil
			x.mu.Unlock()
			if cur != nil {
				cur.Abort(false)
			}
			if key == "" {
				key = "lost"
			}
			x.fail(key, err)
		}
	}
	for _, f := range tg {
		parts := append([]string{resolved[f.parts[0]]}, f.parts[1:]...)
		name := strings.Join(f.parts, "/")
		x.update(func(p *PeerState) { p.Cur = name })
		sink, err := fsys.Create(dest, parts)
		if err != nil {
			x.sc.send(fError, []byte(err.Error()))
			abnormal("disk", err)
			return
		}
		x.mu.Lock()
		x.cur = sink
		x.mu.Unlock()
		rem := f.size
		for rem > 0 {
			m, ok := x.next(in)
			if !ok {
				abnormal("", nil)
				return
			}
			switch m.typ {
			case fData:
				if int64(len(m.data)) > rem {
					putBuf(m.bp)
					abnormal("generic", errors.New("bad data"))
					return
				}
				_, werr := sink.Write(m.data)
				n := int64(len(m.data))
				putBuf(m.bp)
				if werr != nil {
					x.sc.send(fError, []byte(werr.Error()))
					abnormal("disk", werr)
					return
				}
				rem -= n
				x.done.Add(n)
			case fCtl:
				abnormal("", nil)
				return
			case fError:
				abnormal("generic", errors.New(string(m.data)))
				return
			default:
				putBuf(m.bp)
				abnormal("generic", errors.New("unexpected frame"))
				return
			}
		}
		if err := sink.Commit(); err != nil {
			x.mu.Lock()
			x.cur = nil
			x.mu.Unlock()
			x.sc.send(fError, []byte(err.Error()))
			x.fail("disk", err)
			return
		}
		x.mu.Lock()
		x.sinks = append(x.sinks, sink)
		x.cur = nil
		x.mu.Unlock()
	}
	m, ok := x.next(in)
	if !ok || m.typ != fDone {
		if ok {
			putBuf(m.bp)
		}
		abnormal("", nil)
		return
	}
	putBuf(m.bp)
	x.sc.send(fAck, nil)
	x.finish()
}

// runTest (sender side) streams data to the receiver for a few seconds so the
// receiver can measure the real link speed.
func (x *Xfer) runTest() {
	start := time.Now()
	for i := 0; i < 200 && time.Since(start) < 5*time.Second; i++ {
		bp := getBuf()
		buf := (*bp)[:1+chunkSize]
		buf[0] = fTest
		err := x.sc.sendPlain(buf)
		putBuf(bp)
		if err != nil || x.canceledNow() {
			return
		}
	}
	x.sc.send(fTestEnd, nil)
}

func (a *App) SpeedTest() {
	s := a.session()
	if s == nil || s.st.Role != "receive" {
		return
	}
	x := s.find(1)
	if x == nil {
		return
	}
	x.mu.Lock()
	ok := x.ps.Phase == "offer" && x.ps.Test != "running"
	if ok {
		x.ps.Test = "running"
	}
	x.mu.Unlock()
	if ok {
		x.testAt = time.Time{}
		x.sc.send(fCtl, []byte{'T'})
	}
}

// ---------- disk speed test (local) ----------

type diskState struct {
	State string  `json:"state"` // "", running, done, error
	MBps  float64 `json:"mbps"`
}

func (a *App) DiskTest() {
	a.mu.Lock()
	if a.disk.State == "running" {
		a.mu.Unlock()
		return
	}
	a.disk = diskState{State: "running"}
	dir := a.set.Dest
	if _, ok := a.fs.(osFS); !ok {
		dir = a.dataDir
		if dir == "" {
			dir = os.TempDir()
		}
	}
	a.mu.Unlock()
	go func() {
		res := diskState{State: "error"}
		defer func() { a.mu.Lock(); a.disk = res; a.mu.Unlock() }()
		if os.MkdirAll(dir, 0o755) != nil {
			return
		}
		p := filepath.Join(dir, ".pibu-disktest.tmp")
		f, err := os.Create(p)
		if err != nil {
			return
		}
		defer os.Remove(p)
		blk := make([]byte, chunkSize)
		for i := range blk {
			blk[i] = byte(i*31 + i>>8)
		}
		start := time.Now()
		var n int64
		for i := 0; i < 384 && time.Since(start) < 5*time.Second; i++ {
			if _, err := f.Write(blk); err != nil {
				f.Close()
				return
			}
			n += int64(len(blk))
		}
		f.Sync()
		d := time.Since(start).Seconds()
		f.Close()
		if d > 0 {
			res = diskState{State: "done", MBps: float64(n) / d / 1e6}
		}
	}()
}
