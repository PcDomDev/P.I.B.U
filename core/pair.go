package core

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

// PairInfo is what the UI shows while two devices become friends.
type PairInfo struct {
	Role  string   `json:"role"`  // host (shows a code) | join (types one)
	Phase string   `json:"phase"` // wait | ask | done | declined
	Code  string   `json:"code,omitempty"`
	Addrs []string `json:"addrs,omitempty"`
	Name  string   `json:"name,omitempty"` // the other side
	Av    *Avatar  `json:"av,omitempty"`
	Bio   string   `json:"bio,omitempty"`
}

type pairHello struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Av   *Avatar `json:"av,omitempty"`
	Bio  string  `json:"bio,omitempty"`
}

// setPair replaces the pair info (the UI reads copies, so never edit it in place).
func setPair(s *Session, f func(*PairInfo)) {
	s.update(func(st *State) {
		p := PairInfo{}
		if st.Pair != nil {
			p = *st.Pair
		}
		f(&p)
		st.Pair = &p
	})
}

// PairHost shows a code that a friend can type to add this device.
func (a *App) PairHost() {
	a.mu.Lock()
	var old *Session
	if a.sess != nil { // our own code is only waiting: a new code replaces it in one step
		if st := a.sess.snapshot(); st.Role == "pair" && st.Pair != nil && st.Pair.Role == "host" && st.Pair.Phase == "wait" {
			old = a.sess
		} else {
			a.mu.Unlock()
			return
		}
	}
	if a.set.AddMode == "off" {
		a.mu.Unlock()
		return
	}
	set := a.set
	s := newSession("pair", a.notifyFn)
	if old != nil { // the screen keeps showing the waiting code until the new one is ready
		st := old.snapshot()
		s.st.Phase, s.st.Pair = "pair", st.Pair
	}
	a.sess = s
	a.mu.Unlock()
	if old != nil {
		old.kill()
	}
	go a.runPairHost(s, set)
}

// TextCopied tells the sender of a text (code share) that the text has been copied.
func (a *App) TextCopied() {
	s := a.session()
	if s == nil {
		return
	}
	s.mu.Lock()
	sc, phase := s.sc, s.st.Phase
	s.mu.Unlock()
	if sc != nil && phase == "text" {
		sc.send(fCopied, nil)
	}
}

func (a *App) runPairHost(s *Session, set Settings) {
	var ln net.Listener
	var err error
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
		st.Phase = "pair"
		st.Pair = &PairInfo{Role: "host", Phase: "wait", Code: code[:4] + "-" + code[4:], Addrs: addrs}
	})
	var once sync.Once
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
		first := false
		once.Do(func() { first = true }) // one friend per code
		if !first {
			sc.send(fError, []byte("busy"))
			c.Close()
			return
		}
		a.pairExchange(s, sc, true, set)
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

// PairJoin adds the friend who is showing code.
func (a *App) PairJoin(code, addr string) {
	a.mu.Lock()
	if old := a.sess; old != nil { // our own code is only waiting: typing a friend's code replaces it
		if st := old.snapshot(); st.Role == "pair" && st.Pair != nil && st.Pair.Phase == "wait" {
			a.sess = nil
			a.mu.Unlock()
			old.kill()
			a.mu.Lock()
		}
	}
	if a.sess != nil {
		a.mu.Unlock()
		return
	}
	s := newSession("pairjoin", a.notifyFn)
	a.sess = s
	set := a.set
	a.mu.Unlock()
	go func() {
		sc := a.dialCode(s, normCode(code), strings.TrimSpace(addr), set)
		if sc != nil {
			a.pairExchange(s, sc, false, set)
		}
	}()
}

// PairDecide answers "X wants to be your friend" on the host side.
func (a *App) PairDecide(ok bool) {
	if s := a.session(); s != nil {
		select {
		case s.pairC <- ok:
		default:
		}
	}
}

// pairExchange swaps identities over the freshly authenticated channel and, if the host
// agrees, stores the friendship. The secret is derived from the PAKE session key, so it
// never crosses the wire.
func (a *App) pairExchange(s *Session, sc *secConn, host bool, set Settings) {
	s.addCloser(sc.conn)
	h := a.hub
	setPair(s, func(p *PairInfo) {
		if p.Role == "" {
			p.Role = "join"
		}
		p.Phase = "wait"
	})
	s.update(func(st *State) { st.Phase = "pair" })
	hello, _ := json.Marshal(pairHello{ID: h.meID(), Name: set.Name, Av: &set.Av, Bio: set.Bio})
	if err := sc.send(fHello, hello); err != nil {
		s.fail("lost", err)
		return
	}
	sc.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	typ, data, bp, err := sc.recv()
	sc.conn.SetReadDeadline(time.Time{})
	if err != nil || typ != fHello {
		putBuf(bp)
		s.fail("lost", err)
		return
	}
	var ph pairHello
	err = json.Unmarshal(data, &ph)
	putBuf(bp)
	if err != nil || ph.ID == "" || len(ph.ID) > 64 || ph.ID == h.meID() {
		s.fail("generic", errors.New("bad hello"))
		return
	}
	ph.Name = cleanName(ph.Name)
	if ph.Name == "" {
		ph.Name = "?"
	}
	if ph.Av != nil && len(ph.Av.D) > 60000 {
		ph.Av = &Avatar{K: ph.Av.K, C: ph.Av.C}
	}
	kb, err := hkdf.Key(sha256.New, sc.key, nil, "pibu friend secret", 32)
	if err != nil {
		s.fail("generic", err)
		return
	}
	friend := Friend{ID: ph.ID, Name: ph.Name, Av: ph.Av, Bio: cleanBio(ph.Bio), Secret: hex.EncodeToString(kb), Added: time.Now().Unix()}
	setPair(s, func(p *PairInfo) { p.Name, p.Av, p.Bio = ph.Name, ph.Av, cleanBio(ph.Bio) })

	if host {
		ok := true
		if set.AddMode == "ask" {
			setPair(s, func(p *PairInfo) { p.Phase = "ask" })
			select {
			case ok = <-s.pairC:
			case <-time.After(3 * time.Minute):
				ok = false
			case <-s.cancel:
				return
			}
		}
		if ok {
			h.addFriend(friend)
			sc.send(fFriend, []byte("Y"))
			setPair(s, func(p *PairInfo) { p.Phase = "done" })
		} else {
			sc.send(fFriend, []byte("N"))
			setPair(s, func(p *PairInfo) { p.Phase = "declined" })
		}
		time.Sleep(300 * time.Millisecond)
		return
	}
	// the joining side waits for the host to confirm
	sc.conn.SetReadDeadline(time.Now().Add(4 * time.Minute))
	typ, data, bp, err = sc.recv()
	ok := err == nil && typ == fFriend && len(data) == 1 && data[0] == 'Y'
	putBuf(bp)
	if ok {
		h.addFriend(friend)
		setPair(s, func(p *PairInfo) { p.Phase = "done" })
	} else {
		setPair(s, func(p *PairInfo) { p.Phase = "declined" })
	}
}
