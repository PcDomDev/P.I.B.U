package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

func until(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

// mkFriendApp makes an app with its own data dir and its own hub ports.
func mkFriendApp(t *testing.T, name string, tcp, udp int) *App {
	a := NewApp(t.TempDir())
	tune_(a, func(s *Settings) { s.Name, s.Internet, s.AddMode = name, false, "auto" })
	a.hub.basePort, a.hub.presPort = tcp, udp
	t.Cleanup(func() { a.StopHub(); a.Cancel(); time.Sleep(300 * time.Millisecond) })
	return a
}

// tune edits the settings the way the UI would (under the app lock).
func tune_(a *App, f func(*Settings)) { a.mu.Lock(); f(&a.set); a.mu.Unlock() }

var timersOnce sync.Once

func fastTimers(t *testing.T) {
	// set once for the whole test binary: hub goroutines of earlier tests may still be
	// winding down, so writing the values again would race with them
	timersOnce.Do(func() {
		beaconEvery, netIdle, netWatch, lanFresh, netFresh = 200*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond, time.Second, 5*time.Second
		watchRetry = 200 * time.Millisecond
	})
}

func pair(t *testing.T, host, guest *App) {
	t.Helper()
	host.PairHost()
	st := waitFor(t, "pair code", host, 3*time.Second, func(s State) bool { return s.Phase == "pair" && s.Pair != nil && s.Pair.Code != "" })
	guest.PairJoin(st.Pair.Code, "127.0.0.1")
	waitFor(t, "host done", host, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "done" })
	waitFor(t, "guest done", guest, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "done" })
	host.Cancel()
	guest.Cancel()
}

func friendOf(a *App, i int) Friend {
	a.hub.mu.Lock()
	defer a.hub.mu.Unlock()
	return a.hub.friends[i]
}

func TestPairAskDeclineAndOff(t *testing.T) {
	a, b := mkFriendApp(t, "Alice", 48100, 48120), mkFriendApp(t, "Bob", 48200, 48220)
	tune_(a, func(s *Settings) { s.AddMode = "ask" })
	a.PairHost()
	st := waitFor(t, "code", a, 3*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Code != "" })
	b.PairJoin(st.Pair.Code, "127.0.0.1")
	got := waitFor(t, "ask", a, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "ask" })
	if got.Pair.Name != "Bob" {
		t.Fatalf("asked about %q", got.Pair.Name)
	}
	a.PairDecide(false)
	waitFor(t, "declined", b, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "declined" })
	if a.hub.count() != 0 || b.hub.count() != 0 {
		t.Fatal("friend added although declined")
	}
	a.Cancel()
	b.Cancel()

	tune_(a, func(s *Settings) { s.AddMode = "off" })
	a.PairHost()
	time.Sleep(200 * time.Millisecond)
	if get(a).Phase != "home" {
		t.Fatal("pairing must be refused when adding is off")
	}
}

func TestFriendsOverLAN(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 48300, 48320), mkFriendApp(t, "Bob", 48400, 48420)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:48420"}, []string{"127.0.0.1:48320"}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0) // a's view of Bob, b's view of Alice
	if fa.Name != "Bob" || fb.Name != "Alice" || fa.Secret != fb.Secret || len(fa.Secret) != 64 {
		t.Fatalf("friends wrong: %+v %+v", fa, fb)
	}

	// presence appears on both sides without any code
	until(t, "online", 6*time.Second, func() bool {
		x := a.hub.snapshot()["list"].([]map[string]any)
		y := b.hub.snapshot()["list"].([]map[string]any)
		return len(x) == 1 && x[0]["online"] == true && x[0]["via"] == "lan" && len(y) == 1 && y[0]["online"] == true
	})

	// a text message arrives and can be copied (it is stored as plain text)
	text := "line one\nline two — ünïcode ✓"
	if r := a.API("sendText", fmt.Sprintf(`[%q,%q]`, fa.ID, text)); !strings.Contains(r, `"ok":true`) {
		t.Fatal(r)
	}
	until(t, "text delivered", 8*time.Second, func() bool {
		c := b.hub.chat.conv(fb.ID)
		return len(c) == 1 && c[0].Text == text && c[0].New
	})
	until(t, "marked sent", 5*time.Second, func() bool {
		c := a.hub.chat.conv(fa.ID)
		return len(c) == 1 && c[0].St == "sent"
	})
	if u := b.hub.snapshot()["list"].([]map[string]any)[0]["unread"]; u != 1 {
		t.Fatalf("unread = %v", u)
	}
	b.API("chat", fmt.Sprintf(`[%q]`, fb.ID))
	if u := b.hub.snapshot()["list"].([]map[string]any)[0]["unread"]; u != 0 {
		t.Fatalf("unread after reading = %v", u)
	}

	// files: the friend is asked, then the transfer runs like any other
	src, dst := t.TempDir(), t.TempDir()
	data := make([]byte, 3<<20+7)
	rand.Read(data)
	os.WriteFile(filepath.Join(src, "pic.bin"), data, 0o644)
	a.AddToSelection([]string{filepath.Join(src, "pic.bin")})
	if r := a.API("sendFiles", fmt.Sprintf(`[%q]`, fa.ID)); !strings.Contains(r, `"ok":true`) {
		t.Fatal(r)
	}
	offer := waitFor(t, "offer", b, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	if offer.Peers[0].Name != "Alice" {
		t.Fatalf("offer from %q", offer.Peers[0].Name)
	}
	b.Accept(true, dst)
	waitFor(t, "b done", b, 20*time.Second, peerPhase("done"))
	waitFor(t, "a done", a, 20*time.Second, peerPhase("done"))
	got, _ := os.ReadFile(filepath.Join(dst, "pic.bin"))
	if sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatal("content differs")
	}
	until(t, "history", 3*time.Second, func() bool {
		ca, cb := a.hub.chat.conv(fa.ID), b.hub.chat.conv(fb.ID)
		return len(ca) == 2 && ca[1].Kind == "file" && ca[1].Dir == "out" && len(cb) == 2 && cb[1].Kind == "file" && cb[1].Dir == "in"
	})
	a.Cancel()
	b.Cancel()

	// auto-accept: no question for a trusted friend
	b.API("friendSet", fmt.Sprintf(`[%q,{"auto":true}]`, fb.ID))
	dst2 := t.TempDir()
	tune_(b, func(s *Settings) { s.Dest = dst2 })
	a.AddToSelection([]string{filepath.Join(src, "pic.bin")})
	a.API("sendFiles", fmt.Sprintf(`[%q]`, fa.ID))
	waitFor(t, "auto b done", b, 20*time.Second, peerPhase("done"))
	if got, _ := os.ReadFile(filepath.Join(dst2, "pic.bin")); sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatal("auto-accepted content differs")
	}
}

func TestQueuedTextAndHide(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 48500, 48520), mkFriendApp(t, "Bob", 48600, 48620)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:48620"}, []string{"127.0.0.1:48520"}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)
	until(t, "online", 6*time.Second, func() bool { return b.hub.snapshot()["online"] == 1 })

	// Bob goes invisible: Alice stops seeing him, but a message is kept and delivered later
	tune_(b, func(s *Settings) { s.ShowOnline = false })
	until(t, "bob offline for alice", 8*time.Second, func() bool { return a.hub.snapshot()["online"] == 0 })
	a.API("sendText", fmt.Sprintf(`[%q,"hi later"]`, fa.ID))
	until(t, "queued", 5*time.Second, func() bool {
		c := a.hub.chat.conv(fa.ID)
		return len(c) == 1 && c[0].St == "queued"
	})
	if len(b.hub.chat.conv(fb.ID)) != 0 {
		t.Fatal("delivered to an invisible friend")
	}
	tune_(b, func(s *Settings) { s.ShowOnline = true })
	until(t, "delivered after he is back", 10*time.Second, func() bool {
		c := b.hub.chat.conv(fb.ID)
		return len(c) == 1 && c[0].Text == "hi later"
	})

	// removing a friend makes the connection impossible
	a.API("unfriend", fmt.Sprintf(`[%q]`, fa.ID))
	if a.hub.liveCount() != 0 {
		t.Fatal("not removed")
	}
	if len(a.hub.chat.conv(fa.ID)) != 0 {
		t.Fatal("history of a removed friend must go too")
	}
	// ... and the friend is told: he loses Alice from his list as well
	until(t, "removal reaches the friend", 5*time.Second, func() bool { return b.hub.count() == 0 && a.hub.count() == 0 })
}

func TestStrangerCannotConnect(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 48700, 48720), mkFriendApp(t, "Bob", 48800, 48820)
	pair(t, a, b)
	stranger := mkFriendApp(t, "Eve", 48900, 48920)
	// Eve invents a friendship secret and tries Alice's door
	fake := Friend{ID: "x", Name: "Alice", Secret: strings.Repeat("ab", 32)}
	s := newSession("link", nil)
	defer s.kill()
	a.hub.mu.Lock()
	port := a.hub.tcpPort
	a.hub.mu.Unlock()
	if port == 0 {
		t.Fatal("hub is not listening")
	}
	if _, err := stranger.hub.dialLAN(s, "127.0.0.1", port, fake.key(), friendPass(fake.key())); err == nil {
		t.Fatal("a stranger got in")
	}
	if len(a.hub.chat.conv("x")) != 0 {
		t.Fatal("stranger left something behind")
	}
}

func TestQuickTextWithCode(t *testing.T) {
	a, b := mkApp("Alice"), mkApp("Bob")
	t.Cleanup(func() { a.Cancel(); b.Cancel(); time.Sleep(100 * time.Millisecond) }) // sessions must not outlive the test
	a.StartSendText("copy me\nplease")
	code := waitFor(t, "share", a, 3*time.Second, func(s State) bool { return s.Phase == "share" }).Code
	if get(a).TextN != len([]rune("copy me\nplease")) {
		t.Fatal("text length not reported")
	}
	b.StartReceive(code, "127.0.0.1")
	st := waitFor(t, "text arrives", b, 10*time.Second, func(s State) bool { return s.Phase == "text" })
	if st.Text != "copy me\nplease" {
		t.Fatalf("got %q", st.Text)
	}
	waitFor(t, "sender done", a, 5*time.Second, peerPhase("done"))
	// a text that came with a code is shown once: no history, nothing in the friends list
	if len(b.hub.chat.conv(quickConv)) != 0 || b.hub.snapshot()["quick"] != nil {
		t.Fatal("a text that came with a code must not be kept or listed")
	}
	if st.From != "" {
		t.Fatal("the text screen must not name the sender")
	}
}

func TestFilesAndTextWithOneCode(t *testing.T) {
	a, b := mkApp("Alice"), mkApp("Bob")
	t.Cleanup(func() { a.Cancel(); b.Cancel(); time.Sleep(100 * time.Millisecond) }) // sessions must not outlive the test
	src, dst := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("file body"), 0o644)
	a.AddToSelection([]string{filepath.Join(src, "a.txt")})
	a.StartSendCode("  and a note  ")
	st := waitFor(t, "share", a, 3*time.Second, func(s State) bool { return s.Phase == "share" && s.Code != "" })
	if st.TextN != len("and a note") || st.Files != 1 {
		t.Fatalf("share state %+v", st)
	}
	b.StartReceive(st.Code, "127.0.0.1")
	offer := waitFor(t, "offer", b, 10*time.Second, func(s State) bool { return s.Phase == "recv" && len(s.Peers) > 0 && s.Peers[0].Phase == "offer" })
	if offer.Text != "and a note" {
		t.Fatalf("the text must be there while the files are offered, got %q", offer.Text)
	}
	b.Accept(true, dst)
	done := waitFor(t, "done", b, 10*time.Second, peerPhase("done"))
	if done.Text != "and a note" {
		t.Fatal("the text must stay after the transfer")
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "a.txt")); string(got) != "file body" {
		t.Fatal("file not received")
	}
	waitFor(t, "sender done", a, 5*time.Second, peerPhase("done"))
}

func TestGoodbyeOnQuitHideAndBackground(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 49600, 49620), mkFriendApp(t, "Bob", 49700, 49720)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:49720"}, []string{"127.0.0.1:49620"}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)
	seenBy := func(x *App) func() bool { return func() bool { return x.hub.snapshot()["online"] == 1 } }
	goneFor := func(x *App) func() bool { return func() bool { return x.hub.snapshot()["online"] == 0 } }
	until(t, "online", 6*time.Second, seenBy(b))

	// hiding from one friend: gone for him at once (well before the presence would run out)
	a.API("friendSet", fmt.Sprintf(`[%q,{"hide":true}]`, fa.ID))
	until(t, "hidden", 700*time.Millisecond, goneFor(b))
	a.API("friendSet", fmt.Sprintf(`[%q,{"hide":false}]`, fa.ID))
	until(t, "visible again", 4*time.Second, seenBy(b))

	// a phone that goes to the background is gone, and is back when it returns
	a.SetActive(false)
	until(t, "background = offline", 700*time.Millisecond, goneFor(b))
	a.SetActive(true)
	until(t, "foreground = online", 4*time.Second, seenBy(b))

	// closing the app: friends see it leave immediately
	a.StopHub()
	until(t, "closed = offline", 700*time.Millisecond, goneFor(b))
	_ = fb
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	a := NewApp(dir)
	a.hub.addFriend(Friend{ID: "f1", Name: "Zed", Secret: strings.Repeat("cd", 32)})
	a.hub.chat.add(Msg{F: "f1", Dir: "in", Kind: "text", Text: "remember", New: true})
	me := a.hub.meID()
	b := NewApp(dir)
	if b.hub.meID() != me || b.hub.count() != 1 || len(b.hub.chat.conv("f1")) != 1 {
		t.Fatal("state not restored")
	}
	if fi, err := os.Stat(filepath.Join(dir, "pibu.friends.json")); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("friends file must be private: %v %v", fi, err)
	}
	b.SaveSettings(`{"keepHistory":false}`)
	b.hub.chat.add(Msg{F: "f1", Dir: "in", Kind: "text", Text: "not kept"})
	if _, err := os.Stat(filepath.Join(dir, "pibu.chats.json")); err == nil {
		t.Fatal("history written although it is switched off")
	}
	a.StopHub()
	b.StopHub()
}

// fakeNtfyMulti behaves like ntfy: publish with POST; GET with poll=1 returns what is stored; GET
// without it keeps the connection open and pushes new messages (streaming), several topics allowed.
func fakeNtfyMulti() *httptest.Server {
	var mu sync.Mutex
	msgs := map[string][]string{}
	subs := map[chan [2]string][]string{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			msgs[path] = append(msgs[path], string(b))
			for c, ts := range subs {
				for _, t := range ts {
					if t == path {
						select {
						case c <- [2]string{path, string(b)}:
						default:
						}
					}
				}
			}
			mu.Unlock()
			w.Write([]byte("{}"))
			return
		}
		topics := strings.Split(strings.TrimSuffix(path, "/json"), ",")
		out := func(topic, m string, id int) {
			line, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("%s-%d", topic, id), "event": "message", "topic": topic, "message": m})
			w.Write(append(line, '\n'))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		mu.Lock()
		for _, topic := range topics {
			for i, m := range msgs[topic] {
				out(topic, m, i)
			}
		}
		if r.URL.Query().Get("poll") == "1" {
			mu.Unlock()
			return
		}
		c := make(chan [2]string, 64)
		subs[c] = topics
		n := map[string]int{}
		for _, t := range topics {
			n[t] = len(msgs[t])
		}
		mu.Unlock()
		for {
			select {
			case m := <-c:
				n[m[0]]++
				out(m[0], m[1], n[m[0]]-1)
			case <-r.Context().Done():
				mu.Lock()
				delete(subs, c)
				mu.Unlock()
				return
			}
		}
	}))
}

func TestFriendsOverInternet(t *testing.T) {
	fastTimers(t)
	srv := fakeNtfyMulti()
	t.Cleanup(srv.Close) // registered first, so it runs after the hubs have stopped (their streams end)
	oldBase, oldStun, oldLo, oldLan := rendezvousBase, stunServers, testLoopback, lanDiscovery
	rendezvousBase, stunServers, testLoopback, lanDiscovery = srv.URL, nil, true, false
	// registered before the apps, so it runs after their hubs have stopped
	t.Cleanup(func() { rendezvousBase, stunServers, testLoopback, lanDiscovery = oldBase, oldStun, oldLo, oldLan })

	a, b := mkFriendApp(t, "Alice", 49000, 49020), mkFriendApp(t, "Bob", 49100, 49120) // beacons never reach each other
	tune_(a, func(s *Settings) { s.Internet = true })
	tune_(b, func(s *Settings) { s.Internet = true })
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)

	// looking at the friend list makes Bob check on Alice over the internet
	until(t, "online through the mailbox", 15*time.Second, func() bool {
		b.hub.watchPulse()
		l := b.hub.snapshot()["list"].([]map[string]any)
		return len(l) == 1 && l[0]["online"] == true && l[0]["via"] == "net"
	})

	// a message crosses the internet by hole punching
	a.API("sendText", fmt.Sprintf(`[%q,"over the wire"]`, fa.ID))
	until(t, "text over the internet", 40*time.Second, func() bool {
		c := b.hub.chat.conv(fb.ID)
		return len(c) == 1 && c[0].Text == "over the wire"
	})
	until(t, "sent", 5*time.Second, func() bool {
		c := a.hub.chat.conv(fa.ID)
		return len(c) == 1 && c[0].St == "sent"
	})
	// Alice closes her app: Bob sees it through the mailbox long before the presence runs out
	a.StopHub()
	until(t, "gone over the internet", 2*time.Second, func() bool { return b.hub.snapshot()["online"] == 0 })
}

func TestReplyEditDeleteBioAndBigText(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 49200, 49220), mkFriendApp(t, "Bob", 49300, 49320)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:49320"}, []string{"127.0.0.1:49220"}
	a.SaveSettings(`{"name":"Alice","bio":"  Photographer\nfrom Kassel  ","volume":250,"addMode":"auto","internet":false}`)
	if a.Settings().Bio != "Photographer\nfrom Kassel" || a.Settings().Volume != 100 {
		t.Fatalf("settings not sanitised: %+v", a.Settings())
	}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)
	if fb.Bio != "Photographer\nfrom Kassel" {
		t.Fatalf("Bob should know Alice's bio, has %q", fb.Bio)
	}
	until(t, "online", 6*time.Second, func() bool { return a.hub.snapshot()["online"] == 1 && b.hub.snapshot()["online"] == 1 })

	// a first message, and a reply to it
	id1 := jsonID(t, a.API("sendText", fmt.Sprintf(`[%q,"where shall we meet?"]`, fa.ID)))
	until(t, "m1 delivered", 6*time.Second, func() bool { return len(b.hub.chat.conv(fb.ID)) == 1 })
	id2 := jsonID(t, b.API("sendText", fmt.Sprintf(`[%q,"at the station",%q]`, fb.ID, id1)))
	until(t, "reply delivered", 6*time.Second, func() bool { return len(a.hub.chat.conv(fa.ID)) == 2 })
	got := a.hub.chat.conv(fa.ID)[1]
	if got.Re != id1 || got.Rq != "where shall we meet?" || got.ID != id2 {
		t.Fatalf("reply link lost: %+v", got)
	}

	// edit: the friend sees the new text and an "edited" mark
	if r := a.API("editMsg", fmt.Sprintf(`[%q,"where do we meet?"]`, id1)); !strings.Contains(r, `"ok":true`) {
		t.Fatal(r)
	}
	until(t, "edit arrives", 6*time.Second, func() bool {
		m, _ := b.hub.chat.get(id1)
		return m.Text == "where do we meet?" && m.Ed
	})
	if m, _ := a.hub.chat.get(id1); m.Pend != "" {
		t.Fatal("delivered edit must not stay pending")
	}
	// somebody else's message cannot be edited
	if r := a.API("editMsg", fmt.Sprintf(`[%q,"hacked"]`, id2)); strings.Contains(r, `"ok":true`) {
		t.Fatal("edited a message of the friend")
	}

	// delete for everyone
	a.API("delMsg", fmt.Sprintf(`[%q,true]`, id1))
	until(t, "gone for the friend", 6*time.Second, func() bool { _, ok := b.hub.chat.get(id1); return !ok })
	until(t, "tombstone cleared", 6*time.Second, func() bool { return len(a.hub.chat.pendingOps(fa.ID)) == 0 })
	for _, m := range a.hub.chat.conv(fa.ID) {
		if m.ID == id1 {
			t.Fatal("deleted message still visible")
		}
	}
	// delete for me only keeps the friend's copy
	b.API("delMsg", fmt.Sprintf(`[%q,false]`, id2))
	if _, ok := a.hub.chat.get(id2); !ok {
		t.Fatal("deleting for myself must not touch the friend's copy")
	}

	// 100 000 characters of Cyrillic (200 KB), and 100 000 characters that JSON has to escape
	big := strings.Repeat("Привет, мир! ", 7692)[:0] + strings.Repeat("я", 100000)
	if r := a.API("sendText", fmt.Sprintf(`[%q,%q]`, fa.ID, big)); !strings.Contains(r, `"ok":true`) {
		t.Fatal(r[:60])
	}
	until(t, "big text", 10*time.Second, func() bool {
		c := b.hub.chat.conv(fb.ID)
		return len(c) > 0 && c[len(c)-1].Text == big
	})
	esc := strings.Repeat("<", 100000)
	if r := a.API("sendText", fmt.Sprintf(`[%q,%q]`, fa.ID, esc)); !strings.Contains(r, `"ok":true`) {
		t.Fatal("escaped text must fit")
	}
	until(t, "escaped text", 10*time.Second, func() bool {
		c := b.hub.chat.conv(fb.ID)
		return len(c) > 0 && c[len(c)-1].Text == esc
	})
	if r := a.API("sendText", fmt.Sprintf(`[%q,%q]`, fa.ID, strings.Repeat("x", maxText+1))); !strings.Contains(r, "toolong") {
		t.Fatal("over the limit must be refused")
	}
}

func jsonID(t *testing.T, r string) string {
	t.Helper()
	var v struct {
		ID  string `json:"id"`
		Err string `json:"err"`
	}
	if json.Unmarshal([]byte(r), &v) != nil || v.ID == "" {
		t.Fatalf("no id in %s", r)
	}
	return v.ID
}

func TestPairJoinReplacesWaitingHostCode(t *testing.T) {
	a, b := mkFriendApp(t, "Alice", 49400, 49420), mkFriendApp(t, "Bob", 49500, 49520)
	// Bob sits on the "Add friend" screen: his own code is up, waiting
	b.PairHost()
	waitFor(t, "bob code", b, 3*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Code != "" })
	a.PairHost()
	st := waitFor(t, "alice code", a, 3*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Code != "" })
	// ... then he types Alice's code: that must replace his waiting code, not be ignored
	b.PairJoin(st.Pair.Code, "127.0.0.1")
	waitFor(t, "bob joined", b, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Role == "join" && s.Pair.Phase == "done" })
	waitFor(t, "alice done", a, 10*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Phase == "done" })
	if a.hub.count() != 1 || b.hub.count() != 1 {
		t.Fatal("not friends")
	}
}

// Closing the app and opening it again (a new process on the same data) must make the friend see us online again.
func TestComingBackAfterQuitIsSeen(t *testing.T) {
	fastTimers(t)
	srv := fakeNtfyMulti()
	t.Cleanup(srv.Close) // registered first, so it runs after the hubs have stopped (their streams end)
	oldBase, oldStun, oldLo, oldLan := rendezvousBase, stunServers, testLoopback, lanDiscovery
	rendezvousBase, stunServers, testLoopback, lanDiscovery = srv.URL, nil, true, false
	t.Cleanup(func() { rendezvousBase, stunServers, testLoopback, lanDiscovery = oldBase, oldStun, oldLo, oldLan })

	dirA := t.TempDir()
	a := NewApp(dirA)
	t.Cleanup(func() { a.StopHub(); time.Sleep(300 * time.Millisecond) })
	tune_(a, func(s *Settings) { s.Name, s.Internet, s.AddMode = "Alice", true, "auto" })
	a.hub.basePort, a.hub.presPort = 49800, 49820
	b := mkFriendApp(t, "Bob", 49900, 49920)
	tune_(b, func(s *Settings) { s.Internet = true })
	pair(t, a, b)
	seen := func() bool { b.hub.watchPulse(); return b.hub.snapshot()["online"] == 1 }
	until(t, "online", 10*time.Second, seen)

	a.StopHub() // Alice quits the app
	until(t, "offline after quit", 3*time.Second, func() bool { return b.hub.snapshot()["online"] == 0 })

	// ... and opens it again: a new App on the same data
	a2 := NewApp(dirA)
	tune_(a2, func(s *Settings) { s.Name, s.Internet = "Alice", true })
	a2.hub.basePort, a2.hub.presPort = 49800, 49820
	t.Cleanup(func() { a2.StopHub(); time.Sleep(300 * time.Millisecond) })
	a2.StartHub()
	until(t, "online again after reopening", 6*time.Second, seen)
}

func TestUnfriendReachesAFriendWhoIsAwayAndLateNotesDoNotUndoNewOnes(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 50000, 50020), mkFriendApp(t, "Bob", 50100, 50120)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:50120"}, []string{"127.0.0.1:50020"}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)
	until(t, "online", 6*time.Second, func() bool { return a.hub.snapshot()["online"] == 1 })

	// Bob is away (app closed) when Alice removes him: he is told when he comes back
	b.StopHub()
	until(t, "away", 3*time.Second, func() bool { return a.hub.snapshot()["online"] == 0 })
	a.API("unfriend", fmt.Sprintf(`[%q]`, fa.ID))
	if a.hub.liveCount() != 0 || a.hub.count() != 1 {
		t.Fatalf("the removal must wait for Bob: live=%d all=%d", a.hub.liveCount(), a.hub.count())
	}
	if l := a.hub.snapshot()["list"].([]map[string]any); len(l) != 0 {
		t.Fatal("a removed friend must not be listed")
	}
	if _, ok := a.hub.friend(fa.ID); ok {
		t.Fatal("a removed friend must not be addressable")
	}
	_ = fb
	// Bob opens the app again (a new App on the same data)
	dirB := b.hub.path[:len(b.hub.path)-len("pibu.friends.json")]
	b2 := NewApp(dirB)
	tune_(b2, func(s *Settings) { s.Name, s.Internet = "Bob", false })
	b2.hub.basePort, b2.hub.presPort = 50100, 50120
	b2.hub.extra = []string{"127.0.0.1:50020"}
	t.Cleanup(func() { b2.StopHub(); time.Sleep(300 * time.Millisecond) })
	b2.StartHub()
	until(t, "Bob learns it", 8*time.Second, func() bool { return b2.hub.count() == 0 })
	until(t, "Alice's note is done", 5*time.Second, func() bool { return a.hub.count() == 0 })
}

func TestOldPresenceNoteCannotUndoNewOne(t *testing.T) {
	a := mkFriendApp(t, "Alice", 50200, 50220)
	a.hub.addFriend(Friend{ID: "f9", Name: "Zed", Secret: strings.Repeat("ef", 32)})
	f, _ := a.hub.friend("f9")
	set := a.Settings()
	now := time.Now().Unix()
	a.hub.handleMailbox(f, rvMsg{R: "a", T: now, C: []string{"zed"}}, set)
	if a.hub.snapshot()["online"] != 1 {
		t.Fatal("alive note not applied")
	}
	// a goodbye that was written before (but arrives after) must not make Zed look gone
	a.hub.handleMailbox(f, rvMsg{R: "x", T: now - 30, C: []string{"zed"}}, set)
	if a.hub.snapshot()["online"] != 1 {
		t.Fatal("an older goodbye undid a newer alive note")
	}
	a.hub.handleMailbox(f, rvMsg{R: "x", T: now + 1, C: []string{"zed"}}, set)
	if a.hub.snapshot()["online"] != 0 {
		t.Fatal("a newer goodbye must count")
	}
}

func TestMessagesShareOneConnectionAndSurviveItsLoss(t *testing.T) {
	fastTimers(t)
	a, b := mkFriendApp(t, "Alice", 50300, 50320), mkFriendApp(t, "Bob", 50400, 50420)
	a.hub.extra, b.hub.extra = []string{"127.0.0.1:50420"}, []string{"127.0.0.1:50320"}
	pair(t, a, b)
	fa, fb := friendOf(a, 0), friendOf(b, 0)
	until(t, "online", 6*time.Second, func() bool { return a.hub.snapshot()["online"] == 1 })
	for i := 0; i < 5; i++ {
		a.API("sendText", fmt.Sprintf(`[%q,"m%d"]`, fa.ID, i))
		time.Sleep(50 * time.Millisecond)
	}
	until(t, "five messages", 6*time.Second, func() bool { return len(b.hub.chat.conv(fb.ID)) == 5 })
	a.hub.mu.Lock()
	n := len(a.hub.links)
	a.hub.mu.Unlock()
	if n != 1 {
		t.Fatalf("messages must share one connection, links=%d", n)
	}
	// Bob restarts: the kept connection is dead, the next message must still arrive
	b.StopHub()
	dirB := b.hub.path[:len(b.hub.path)-len("pibu.friends.json")]
	b2 := NewApp(dirB)
	tune_(b2, func(s *Settings) { s.Name, s.Internet = "Bob", false })
	b2.hub.basePort, b2.hub.presPort = 50400, 50420
	b2.hub.extra = []string{"127.0.0.1:50320"}
	t.Cleanup(func() { b2.StopHub(); time.Sleep(300 * time.Millisecond) })
	b2.StartHub()
	until(t, "Bob back", 8*time.Second, func() bool { return a.hub.snapshot()["online"] == 1 })
	a.API("sendText", fmt.Sprintf(`[%q,"after the restart"]`, fa.ID))
	until(t, "delivered over a new connection", 8*time.Second, func() bool {
		c := b2.hub.chat.conv(fb.ID)
		return len(c) > 0 && c[len(c)-1].Text == "after the restart"
	})
}

func TestSenderSeesWhenTheTextWasCopied(t *testing.T) {
	a, b := mkApp("Alice"), mkApp("Bob")
	t.Cleanup(func() { a.Cancel(); b.Cancel(); time.Sleep(100 * time.Millisecond) }) // sessions must not outlive the test
	a.StartSendText("copy me")
	code := waitFor(t, "share", a, 3*time.Second, func(s State) bool { return s.Phase == "share" && s.Code != "" }).Code
	b.StartReceive(code, "127.0.0.1")
	waitFor(t, "text", b, 10*time.Second, func(s State) bool { return s.Phase == "text" })
	st := waitFor(t, "delivered", a, 5*time.Second, peerPhase("done"))
	if st.Peers[0].Copied || st.Peers[0].Name != "Bob" {
		t.Fatalf("delivered but not copied yet: %+v", st.Peers[0])
	}
	time.Sleep(300 * time.Millisecond)
	if get(a).Peers[0].Phase != "done" {
		t.Fatal("the delivered text must stay on the sender's screen")
	}
	b.TextCopied()
	waitFor(t, "copied", a, 5*time.Second, func(s State) bool { return len(s.Peers) > 0 && s.Peers[0].Copied })
}

func TestNewCodeReplacesTheWaitingOneInPlace(t *testing.T) {
	a := mkFriendApp(t, "Alice", 50500, 50520)
	a.PairHost()
	first := waitFor(t, "code", a, 3*time.Second, func(s State) bool { return s.Pair != nil && s.Pair.Code != "" }).Pair.Code
	a.PairHost()
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		st := get(a)
		if st.Phase != "pair" { // the screen would flash if the session ever went away in between
			t.Fatalf("phase went to %q while replacing the code", st.Phase)
		}
		if st.Pair != nil && st.Pair.Code != "" && st.Pair.Code != first {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the code was not replaced")
}

func TestServerLimitIsReported(t *testing.T) {
	fastTimers(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK) // like ntfy: headers and an "open" event at once, then silence
		w.Write([]byte("{\"event\":\"open\"}\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	oldBase := rendezvousBase
	rendezvousBase = srv.URL
	t.Cleanup(func() { rendezvousBase = oldBase })
	a := mkFriendApp(t, "Alice", 50600, 50620)
	tune_(a, func(s *Settings) { s.Internet = true })
	a.hub.addFriend(Friend{ID: "f9", Name: "Zed", Secret: strings.Repeat("ef", 32)})
	until(t, "limit noticed", 5*time.Second, func() bool { return a.hub.snapshot()["limited"] == true })
}
