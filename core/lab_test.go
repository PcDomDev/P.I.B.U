package core

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLab is run by the NAT test lab (scripts/natlab.sh), never by a normal `go test`:
// one process sends from behind one NAT, another receives from behind another.
func TestLab(t *testing.T) {
	role := os.Getenv("PIBU_LAB")
	if role == "" {
		t.Skip("NAT lab only")
	}
	if v := os.Getenv("PIBU_STUN"); v != "" {
		stunServers = strings.Split(v, ",")
	}
	if v := os.Getenv("PIBU_NTFY"); v != "" {
		rendezvousBase = v
	}
	lanDiscovery = false
	dir := os.Getenv("PIBU_LAB_DIR")
	mb, _ := strconv.Atoi(os.Getenv("PIBU_LAB_MB"))
	if mb == 0 {
		mb = 24
	}
	codeFile := filepath.Join(dir, "code")
	switch role {
	case "send":
		if os.Getenv("PIBU_LAB_TEXT") != "" { // text instead of files
			a := mkApp("Sender")
			a.StartSendText("copy me, please")
			st := waitFor(t, "share", a, 20*time.Second, func(s State) bool { return s.Phase == "share" && s.Code != "" })
			os.WriteFile(codeFile+".tmp", []byte(st.Code), 0o644)
			os.Rename(codeFile+".tmp", codeFile)
			end := waitFor(t, "peer", a, 60*time.Second, func(s State) bool { return len(s.Peers) > 0 })
			time.Sleep(3 * time.Second) // the receiver reads, copies and leaves
			last := get(a)
			fmt.Printf("LAB RESULT role=send text peers_when_seen=%d phase=%s later_peers=%d later_phase=%s name=%q\n", len(end.Peers), end.Peers[0].Phase, len(last.Peers), func() string {
				if len(last.Peers) > 0 {
					return last.Peers[0].Phase
				}
				return "-"
			}(), end.Peers[0].Name)
			return
		}
		src := t.TempDir()
		data := make([]byte, mb<<20)
		rand.Read(data)
		os.WriteFile(filepath.Join(src, "big.bin"), data, 0o644)
		a := mkApp("Sender")
		a.AddToSelection([]string{filepath.Join(src, "big.bin")})
		a.StartSend()
		st := waitFor(t, "share", a, 20*time.Second, func(s State) bool { return s.Phase == "share" && s.Code != "" })
		os.WriteFile(codeFile+".tmp", []byte(st.Code), 0o644)
		os.Rename(codeFile+".tmp", codeFile)
		end := waitFor(t, "peer done", a, 120*time.Second, func(s State) bool {
			return len(s.Peers) > 0 && (s.Peers[0].Phase == "done" || s.Peers[0].Phase == "error")
		})
		fmt.Printf("LAB RESULT role=send phase=%s via=%s\n", end.Peers[0].Phase, end.Peers[0].Via)
	case "recv":
		var code string
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if b, err := os.ReadFile(codeFile); err == nil && len(b) > 0 {
				code = string(b)
				break
			}
		}
		if code == "" {
			t.Fatal("no code")
		}
		b := mkApp("Receiver")
		t0 := time.Now()
		b.StartReceive(code, "")
		if os.Getenv("PIBU_LAB_TEXT") != "" {
			st := waitFor(t, "text", b, 60*time.Second, func(s State) bool { return s.Phase == "text" || s.Phase == "error" })
			fmt.Printf("LAB RESULT role=recv text=%q phase=%s after=%.1fs\n", st.Text, st.Phase, time.Since(t0).Seconds())
			time.Sleep(500 * time.Millisecond)
			return // the receiver closes at once
		}
		st := waitFor(t, "connect", b, 60*time.Second, func(s State) bool {
			return s.Phase == "error" || (s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer")
		})
		if st.Phase == "error" {
			fmt.Printf("LAB RESULT role=recv ok=0 err=%s detail=%s after=%.1fs\n", st.ErrKey, st.ErrMsg, time.Since(t0).Seconds())
			t.Fatal("not connected")
		}
		conn := time.Since(t0)
		t1 := time.Now()
		b.Accept(true, t.TempDir())
		end := waitFor(t, "done", b, 120*time.Second, peerPhase("done"))
		sec := time.Since(t1).Seconds()
		fmt.Printf("LAB RESULT role=recv ok=1 via=%s connect=%.1fs speed=%.1fMB/s\n", end.Peers[0].Via, conn.Seconds(), float64(mb)/sec)
	}
}

func TestLabCands(t *testing.T) {
	if os.Getenv("PIBU_LAB") == "" {
		t.Skip("NAT lab only")
	}
	if v := os.Getenv("PIBU_STUN"); v != "" {
		stunServers = strings.Split(v, ",")
	}
	fmt.Println("LOCAL", localCandidates(1234))
}

// TestLabFriends: two people behind different NATs become friends over the internet, see each
// other online and exchange a message (run by scripts/natlab.sh with LABMODE=friends).
func TestLabFriends(t *testing.T) {
	role := os.Getenv("PIBU_LAB")
	if role == "" {
		t.Skip("NAT lab only")
	}
	if v := os.Getenv("PIBU_STUN"); v != "" {
		stunServers = strings.Split(v, ",")
	}
	if v := os.Getenv("PIBU_NTFY"); v != "" {
		rendezvousBase = v
	}
	lanDiscovery = false
	codeFile := filepath.Join(os.Getenv("PIBU_LAB_DIR"), "code")
	a := NewApp(t.TempDir())
	tune_(a, func(s *Settings) { s.Name, s.AddMode = role, "auto" })
	t.Cleanup(func() { a.StopHub() })
	switch role {
	case "fhost":
		a.PairHost()
		st := waitFor(t, "code", a, 20*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Code != "" })
		os.WriteFile(codeFile+".tmp", []byte(st.Pair.Code), 0o644)
		os.Rename(codeFile+".tmp", codeFile)
		waitFor(t, "paired", a, 60*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "done" })
		t0 := time.Now()
		until(t, "text", 90*time.Second, func() bool {
			f := friendOf(a, 0)
			c := a.hub.chat.conv(f.ID)
			return len(c) > 0 && c[0].Text == "hello over the internet"
		})
		fmt.Printf("LAB RESULT role=fhost ok=1 text_after_pair=%.1fs\n", time.Since(t0).Seconds())
		time.Sleep(2 * time.Second)
	case "fguest":
		var code string
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if b, err := os.ReadFile(codeFile); err == nil && len(b) > 0 {
				code = string(b)
				break
			}
		}
		t0 := time.Now()
		a.PairJoin(code, "")
		waitFor(t, "paired", a, 60*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "done" })
		paired := time.Since(t0)
		a.Cancel()
		t1 := time.Now()
		until(t, "friend online", 60*time.Second, func() bool {
			a.hub.watchPulse()
			l := a.hub.snapshot()["list"].([]map[string]any)
			return len(l) == 1 && l[0]["online"] == true
		})
		online := time.Since(t1)
		f := friendOf(a, 0)
		t2 := time.Now()
		a.API("sendText", fmt.Sprintf(`[%q,"hello over the internet"]`, f.ID))
		until(t, "sent", 90*time.Second, func() bool {
			c := a.hub.chat.conv(f.ID)
			return len(c) == 1 && c[0].St == "sent"
		})
		first := time.Since(t2)
		t3 := time.Now() // the second message rides on the connection that is already open
		a.API("sendText", fmt.Sprintf(`[%q,"and a second one"]`, f.ID))
		until(t, "second sent", 30*time.Second, func() bool {
			c := a.hub.chat.conv(f.ID)
			return len(c) == 2 && c[1].St == "sent"
		})
		fmt.Printf("LAB RESULT role=fguest ok=1 paired=%.1fs online_after=%.1fs text_delivered=%.1fs second_text=%.2fs\n", paired.Seconds(), online.Seconds(), first.Seconds(), time.Since(t3).Seconds())
	}
}

func TestLabNetCheck(t *testing.T) {
	if os.Getenv("PIBU_LAB") == "" {
		t.Skip("NAT lab only")
	}
	if v := os.Getenv("PIBU_STUN"); v != "" {
		stunServers = strings.Split(v, ",")
	}
	if v := os.Getenv("PIBU_NTFY"); v != "" {
		rendezvousBase = v
	}
	r := runNetCheck()
	fmt.Printf("LAB RESULT role=%s netcheck=%+v\n", os.Getenv("PIBU_LAB"), r)
}
