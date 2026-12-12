package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNtfy mimics the two ntfy calls we use: publish (POST) and poll (GET .../json).
func fakeNtfy() *httptest.Server {
	var mu sync.Mutex
	msgs := map[string][]string{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.Trim(r.URL.Path, "/")
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			msgs[path] = append(msgs[path], string(b))
			w.Write([]byte("{}"))
			return
		}
		topic := strings.TrimSuffix(path, "/json")
		for i, m := range msgs[topic] {
			line, _ := json.Marshal(map[string]any{"id": i, "event": "message", "message": m})
			w.Write(append(line, '\n'))
		}
	}))
}

func TestInternetModeEndToEnd(t *testing.T) {
	srv := fakeNtfy()
	defer srv.Close()
	oldBase, oldStun, oldLo, oldLan := rendezvousBase, stunServers, testLoopback, lanDiscovery
	rendezvousBase, stunServers, testLoopback, lanDiscovery = srv.URL, nil, true, false
	defer func() { rendezvousBase, stunServers, testLoopback, lanDiscovery = oldBase, oldStun, oldLo, oldLan }()

	src, dst := t.TempDir(), t.TempDir()
	big := make([]byte, 12<<20+5)
	rand.Read(big)
	os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644)
	s, r := mkApp("Alice"), mkApp("Bob")
	s.AddToSelection([]string{filepath.Join(src, "big.bin")})
	s.StartSend()
	code := waitFor(t, "share", s, 3*time.Second, func(x State) bool { return x.Phase == "share" }).Code
	time.Sleep(1500 * time.Millisecond) // let the host publish its addresses
	r.StartReceive(code, "")
	st := waitFor(t, "offer", r, 40*time.Second, func(x State) bool { return x.Phase == "recv" && len(x.Peers) > 0 && x.Peers[0].Phase == "offer" })
	if st.Peers[0].Via != "p2p" {
		t.Fatalf("expected p2p connection, got %q", st.Peers[0].Via)
	}
	r.Accept(true, dst)
	waitFor(t, "done", r, 40*time.Second, peerPhase("done"))
	a, _ := os.ReadFile(filepath.Join(src, "big.bin"))
	b, _ := os.ReadFile(filepath.Join(dst, "big.bin"))
	if sha256.Sum256(a) != sha256.Sum256(b) {
		t.Fatal("content differs")
	}
	final := waitFor(t, "sender done", s, 5*time.Second, peerPhase("done"))
	if final.Peers[0].Done != final.Peers[0].Total {
		t.Fatalf("sender progress %d/%d", final.Peers[0].Done, final.Peers[0].Total)
	}
}

func TestStunParse(t *testing.T) {
	// binding success response with XOR-MAPPED-ADDRESS 203.0.113.9:54321
	b := make([]byte, 32)
	b[0], b[1] = 0x01, 0x01
	b[3] = 12
	copy(b[4:8], []byte{0x21, 0x12, 0xA4, 0x42})
	b[20], b[21], b[23] = 0x00, 0x20, 8
	b[25] = 1
	port := uint16(54321) ^ 0x2112
	b[26], b[27] = byte(port>>8), byte(port)
	ip := []byte{203, 0, 113, 9}
	for i := range ip {
		b[28+i] = ip[i] ^ b[4+i]
	}
	got, ok := parseStun(b)
	if !ok || got != "203.0.113.9:54321" {
		t.Fatalf("got %q %v", got, ok)
	}
}
