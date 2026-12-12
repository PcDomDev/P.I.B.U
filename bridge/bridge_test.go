package bridge

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"pibu/core"
)

// fakeStorage mimics the Kotlin implementation using plain directories.
type fakeStorage struct {
	mu      sync.Mutex
	n       int
	handles map[string]string // handle -> final path
}

func (f *fakeStorage) Name(item string) string { return filepath.Base(item) }
func (f *fakeStorage) Expand(item string) (string, error) {
	type ref struct {
		P  string `json:"p"`
		S  int64  `json:"s"`
		ID string `json:"id"`
	}
	var out []ref
	base := filepath.Base(item)
	fi, err := os.Stat(item)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		out = append(out, ref{base, fi.Size(), item})
	} else {
		filepath.Walk(item, func(p string, i os.FileInfo, e error) error {
			if e == nil && i.Mode().IsRegular() {
				r, _ := filepath.Rel(item, p)
				out = append(out, ref{base + "/" + filepath.ToSlash(r), i.Size(), p})
			}
			return nil
		})
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}
func dupFd(f *os.File) int { fd, _ := syscall.Dup(int(f.Fd())); f.Close(); return fd }
func (f *fakeStorage) OpenRead(id string) (int, error) {
	fh, err := os.Open(id)
	if err != nil {
		return 0, err
	}
	return dupFd(fh), nil
}
func (f *fakeStorage) Prepare(dest string) error { return os.MkdirAll(dest, 0o755) }
func (f *fakeStorage) UniqueTop(dest, name string, isDir bool) string {
	if _, err := os.Stat(filepath.Join(dest, name)); err != nil {
		return name
	}
	return "copy-" + name
}
func (f *fakeStorage) Create(dest, rel string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	h := "h" + string(rune('a'+f.n))
	full := filepath.Join(dest, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(full), 0o755)
	f.handles[h] = full
	return h, nil
}
func (f *fakeStorage) OpenWrite(h string) (int, error) {
	fh, err := os.Create(f.handles[h] + ".pending")
	if err != nil {
		return 0, err
	}
	return dupFd(fh), nil
}
func (f *fakeStorage) Commit(h string) error { return os.Rename(f.handles[h]+".pending", f.handles[h]) }
func (f *fakeStorage) Abort(h string, keep bool) {
	if !keep {
		os.Remove(f.handles[h] + ".pending")
	}
}
func (f *fakeStorage) Delete(h string) { os.Remove(f.handles[h]) }

type st struct {
	S core.State `json:"s"`
}

func get(a *core.App) core.State {
	var m st
	json.Unmarshal([]byte(a.StateJSON()), &m)
	return m.S
}
func wait(t *testing.T, a *core.App, what string, f func(core.State) bool) core.State {
	for i := 0; i < 400; i++ {
		if s := get(a); f(s) {
			return s
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timeout %s: %+v", what, get(a))
	return core.State{}
}

func TestAndroidStorageEndToEnd(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	big := make([]byte, 5<<20+17)
	rand.Read(big)
	os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644)
	os.MkdirAll(filepath.Join(src, "dir", "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "dir", "sub", "a.txt"), []byte("hello"), 0o644)

	s, r := core.NewApp(""), core.NewApp("")
	s.SetFS(androidFS{&fakeStorage{handles: map[string]string{}}})
	r.SetFS(androidFS{&fakeStorage{handles: map[string]string{}}})
	s.AddToSelection([]string{filepath.Join(src, "big.bin"), filepath.Join(src, "dir")})
	s.StartSend()
	code := wait(t, s, "share", func(x core.State) bool { return x.Phase == "share" }).Code
	if strings.Contains(get(s).Phase, "error") {
		t.Fatal("sender error")
	}
	r.StartReceive(code, "127.0.0.1")
	wait(t, r, "offer", func(x core.State) bool { return x.Phase == "recv" && len(x.Peers) > 0 && x.Peers[0].Phase == "offer" })
	r.Accept(true, dst)
	wait(t, r, "done", func(x core.State) bool { return len(x.Peers) > 0 && x.Peers[0].Phase == "done" })
	for _, f := range []string{"big.bin", "dir/sub/a.txt"} {
		a, _ := os.ReadFile(filepath.Join(src, f))
		b, _ := os.ReadFile(filepath.Join(dst, f))
		if sha256.Sum256(a) != sha256.Sum256(b) {
			t.Fatalf("%s differs", f)
		}
	}
	if svg := core.QRSVG("WIFI:T:WPA;S:test;P:pass1234;;"); !strings.HasPrefix(svg, "<svg") {
		t.Fatal("qr")
	}
}
