package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type snap struct {
	S State `json:"s"`
}

func get(a *App) State {
	var m snap
	json.Unmarshal([]byte(a.StateJSON()), &m)
	return m.S
}

func waitFor(t *testing.T, what string, a *App, d time.Duration, f func(State) bool) State {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if s := get(a); f(s) {
			return s
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timeout: %s; state=%+v", what, get(a))
	return State{}
}

func peerPhase(p string) func(State) bool {
	return func(s State) bool { return len(s.Peers) > 0 && s.Peers[0].Phase == p }
}

func hashTree(root string) map[string][32]byte {
	out := map[string][32]byte{}
	filepath.Walk(root, func(p string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() {
			b, _ := os.ReadFile(p)
			r, _ := filepath.Rel(root, p)
			out[r] = sha256.Sum256(b)
		}
		return nil
	})
	return out
}

func mkApp(name string) *App { a := NewApp(""); a.set.Name = name; return a }

func setup(t *testing.T, size int) (src string, s *App, code string) {
	src = t.TempDir()
	big := make([]byte, size)
	rand.Read(big)
	os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644)
	os.WriteFile(filepath.Join(src, "empty.txt"), nil, 0o644)
	os.MkdirAll(filepath.Join(src, "dir", "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "dir", "sub", "a.txt"), []byte("hello"), 0o644)
	s = mkApp("Alice")
	s.AddToSelection([]string{filepath.Join(src, "big.bin"), filepath.Join(src, "empty.txt"), filepath.Join(src, "dir")})
	s.StartSend()
	st := waitFor(t, "share", s, 3*time.Second, func(s State) bool { return s.Phase == "share" })
	return src, s, st.Code
}

func TestMultiRecipientsPauseSync(t *testing.T) {
	chunkDelay = 8 * time.Millisecond
	defer func() { chunkDelay = 0 }()
	src, s, code := setup(t, 24<<20)
	r1, r2 := mkApp("Bob"), mkApp("Carol")
	d1, d2 := t.TempDir(), t.TempDir()
	for _, r := range []*App{r1, r2} {
		r.StartReceive(code, "127.0.0.1")
	}
	waitFor(t, "r1 offer", r1, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	waitFor(t, "r2 offer", r2, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	if get(r1).Peers[0].Name != "Alice" {
		t.Fatal("peer name")
	}
	r1.Accept(true, d1)
	r2.Accept(true, d2)
	waitFor(t, "both transferring", s, 5*time.Second, func(s State) bool {
		return len(s.Peers) == 2 && s.Peers[0].Phase == "transfer" && s.Peers[1].Phase == "transfer"
	})
	// receiver pauses -> sender shows paused instantly
	r1.XferPause(1, true)
	st := waitFor(t, "sender sees pause", s, time.Second, func(s State) bool {
		for _, p := range s.Peers {
			if p.Paused && p.PausedBy == "peer" {
				return true
			}
		}
		return false
	})
	_ = st
	time.Sleep(300 * time.Millisecond)
	a := get(r1).Peers[0].Done
	time.Sleep(400 * time.Millisecond)
	if b := get(r1).Peers[0].Done; b != a {
		t.Fatalf("progress while paused: %d -> %d", a, b)
	}
	// sender resumes -> receiver sees it
	for _, p := range get(s).Peers {
		if p.Paused {
			s.XferPause(p.ID, false)
		}
	}
	waitFor(t, "receiver sees resume", r1, time.Second, func(s State) bool { return !s.Peers[0].Paused })
	waitFor(t, "r1 done", r1, 30*time.Second, peerPhase("done"))
	waitFor(t, "r2 done", r2, 30*time.Second, peerPhase("done"))
	want := hashTree(src)
	for _, d := range []string{d1, d2} {
		got := hashTree(d)
		if got["big.bin"] != want["big.bin"] || got["dir/sub/a.txt"] != want["dir/sub/a.txt"] || got["empty.txt"] != want["empty.txt"] {
			t.Fatalf("content mismatch in %s: %v", d, got)
		}
	}
	if get(r1).Peers[0].RTT <= 0 {
		t.Log("rtt not measured yet")
	}
}

func TestReceiverCancelDelete(t *testing.T) {
	chunkDelay = 8 * time.Millisecond
	defer func() { chunkDelay = 0 }()
	_, s, code := setup(t, 24<<20)
	r := mkApp("Bob")
	d := t.TempDir()
	r.StartReceive(code, "127.0.0.1")
	waitFor(t, "offer", r, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	r.Accept(true, d)
	waitFor(t, "progress", r, 5*time.Second, func(s State) bool { return s.Peers[0].Done > 2<<20 })
	r.XferCancel(1, true)
	waitFor(t, "r cancelled", r, 5*time.Second, func(s State) bool { return s.Peers[0].ErrKey == "cancelled" })
	waitFor(t, "sender sees", s, 5*time.Second, func(s State) bool { return len(s.Peers) > 0 && s.Peers[0].ErrKey == "cancelledByPeer" })
	if h := hashTree(d); len(h) != 0 {
		t.Fatalf("files left: %v", h)
	}
}

func TestSenderCancelKeep(t *testing.T) {
	chunkDelay = 8 * time.Millisecond
	defer func() { chunkDelay = 0 }()
	_, s, code := setup(t, 24<<20)
	r := mkApp("Bob")
	d := t.TempDir()
	r.StartReceive(code, "127.0.0.1")
	waitFor(t, "offer", r, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	r.Accept(true, d)
	waitFor(t, "progress", r, 5*time.Second, func(s State) bool { return s.Peers[0].Done > 2<<20 })
	s.XferCancel(get(s).Peers[0].ID, false)
	waitFor(t, "ask", r, 5*time.Second, peerPhase("cancelAsk"))
	r.XferDecide(1, false)
	waitFor(t, "r finished", r, 5*time.Second, func(s State) bool { return s.Peers[0].ErrKey == "cancelledByPeer" })
	h := hashTree(d)
	if _, ok := h["big.bin.part"]; !ok {
		t.Fatalf("expected partial kept, got %v", h)
	}
}

func TestWrongCodeAndDecline(t *testing.T) {
	_, s, code := setup(t, 1<<20)
	r := mkApp("Bob")
	r.StartReceive("ZZZZ-ZZZZ", "127.0.0.1")
	e := waitFor(t, "badcode", r, 20*time.Second, func(s State) bool { return s.Phase == "error" })
	if e.ErrKey != "badcode" {
		t.Fatalf("got %v", e.ErrKey)
	}
	r.Cancel()
	r.StartReceive(code, "127.0.0.1")
	waitFor(t, "offer", r, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	r.Accept(false, "")
	waitFor(t, "declined", s, 5*time.Second, func(s State) bool { return len(s.Peers) > 0 && s.Peers[0].ErrKey == "declined" })
}

func TestSpeedTestSelectionAndDisk(t *testing.T) {
	_, s, code := setup(t, 1<<20)
	if len(s.sel.Paths) != 0 {
		t.Fatalf("selection should be cleared after send: %v", s.sel.Paths)
	}
	r := mkApp("Bob")
	r.StartReceive(code, "127.0.0.1")
	waitFor(t, "offer", r, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	r.SpeedTest()
	st := waitFor(t, "speed test done", r, 15*time.Second, func(s State) bool { return s.Peers[0].Test == "done" })
	if st.Peers[0].TestMBps <= 1 {
		t.Fatalf("implausible speed %v", st.Peers[0].TestMBps)
	}
	t.Logf("link speed %.0f MB/s", st.Peers[0].TestMBps)
	// still able to transfer afterwards
	d := t.TempDir()
	r.Accept(true, d)
	waitFor(t, "done", r, 20*time.Second, peerPhase("done"))
	// disk test
	r.set.Dest = d
	r.DiskTest()
	for i := 0; i < 100 && r.disk.State != "done"; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if r.disk.State != "done" || r.disk.MBps <= 0 {
		t.Fatalf("disk test: %+v", r.disk)
	}
}
