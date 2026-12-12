// Package bridge is the gomobile entry point used by the Android app.
package bridge

import (
	"encoding/json"
	"io"
	"os"
	"strings"

	"pibu/core"
	"pibu/internal/httpui"
)

// Storage is implemented in Kotlin (Storage Access Framework and MediaStore).
type Storage interface {
	Name(item string) string
	Expand(item string) (string, error) // JSON: [{"p":"rel/path","s":size,"id":"uri"}]
	OpenRead(id string) (int, error)    // returns a detached file descriptor
	Prepare(dest string) error
	UniqueTop(dest, name string, isDir bool) string
	Create(dest, rel string) (string, error) // returns a handle
	OpenWrite(handle string) (int, error)    // returns a detached file descriptor
	Commit(handle string) error
	Abort(handle string, keepPartial bool)
	Delete(handle string)
}

// Notifier is implemented in Kotlin to show notifications.
type Notifier interface {
	Notify(kind, who string)
}

type androidFS struct{ st Storage }

func (a androidFS) Name(item string) string { return a.st.Name(item) }

func (a androidFS) Expand(item string) ([]core.FileRef, error) {
	js, err := a.st.Expand(item)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		P  string `json:"p"`
		S  int64  `json:"s"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(js), &raw); err != nil {
		return nil, err
	}
	out := make([]core.FileRef, 0, len(raw))
	for _, r := range raw {
		out = append(out, core.FileRef{Rel: r.P, Size: r.S, ID: r.ID})
	}
	return out, nil
}

func (a androidFS) Open(id string) (io.ReadCloser, error) {
	fd, err := a.st.OpenRead(id)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "content"), nil
}

func (a androidFS) Prepare(dest string) error { return a.st.Prepare(dest) }
func (a androidFS) UniqueTop(dest, name string, isDir bool) string {
	return a.st.UniqueTop(dest, name, isDir)
}

type sink struct {
	f  *os.File
	h  string
	st Storage
}

func (a androidFS) Create(dest string, parts []string) (core.Sink, error) {
	h, err := a.st.Create(dest, strings.Join(parts, "/"))
	if err != nil {
		return nil, err
	}
	fd, err := a.st.OpenWrite(h)
	if err != nil {
		a.st.Abort(h, false)
		return nil, err
	}
	return &sink{f: os.NewFile(uintptr(fd), "out"), h: h, st: a.st}, nil
}

func (s *sink) Write(p []byte) (int, error) { return s.f.Write(p) }
func (s *sink) Commit() error {
	if err := s.f.Close(); err != nil {
		return err
	}
	return s.st.Commit(s.h)
}
func (s *sink) Abort(keep bool) { s.f.Close(); s.st.Abort(s.h, keep) }
func (s *sink) Delete()         { s.st.Delete(s.h) }

type noPlatform struct{}

func (noPlatform) PickFiles() ([]string, error)      { return nil, nil }
func (noPlatform) PickFolder(string) (string, error) { return "", nil }
func (noPlatform) Open(string)                       {}

var (
	app *core.App
	srv *httpui.Server
)

// Start launches the engine and the local HTTP interface; it returns the URL for the WebView.
func Start(dataDir, uiDir string, st Storage, nt Notifier) (string, error) {
	os.Setenv("TMPDIR", dataDir)
	core.SetLowMemory()
	app = core.NewApp(dataDir)
	if d := app.Settings().Dest; !strings.HasPrefix(d, "content://") && !strings.HasPrefix(d, "Download/") {
		app.ForceDest("Download/PIBU")
	}
	app.SetFS(androidFS{st})
	app.OnNotify = nt.Notify
	app.StartHub()
	srv = httpui.New(app, uiDir, noPlatform{})
	ln, url, err := srv.Listen()
	if err != nil {
		return "", err
	}
	go srv.Serve(ln)
	return url, nil
}

// AddItems adds picked items (a JSON array of URIs) to the send list.
func AddItems(jsonItems string) {
	var items []string
	if json.Unmarshal([]byte(jsonItems), &items) == nil && app != nil {
		app.AddToSelection(items)
	}
}

func ActiveTransfers() int {
	if app == nil {
		return 0
	}
	return app.ActiveTransfers()
}

// SetNetInfo receives the device's IPv4 addresses and broadcast addresses (JSON {"addrs":[],"bcast":[]}).
func SetNetInfo(js string) {
	var v struct {
		Addrs []string `json:"addrs"`
		Bcast []string `json:"bcast"`
	}
	if json.Unmarshal([]byte(js), &v) == nil {
		core.SetNetInfo(v.Addrs, v.Bcast)
	}
}

func ForceDest(d string) {
	if app != nil {
		app.ForceDest(d)
	}
}

// SessionActive tells the Android service whether to stay in the foreground: while
// something is being shared, or while friends should see this phone online.
func SessionActive() bool { return app != nil && app.KeepAlive() }

func Stop() {
	if app != nil {
		app.Cancel()
	}
}

// SetActive tells the app whether it is on screen: a phone in the background without
// "stay online" is not reachable, so friends are told it is gone.
func SetActive(active bool) {
	if app != nil {
		app.SetActive(active)
	}
}

// Shutdown says goodbye to friends and stops everything (the app is being closed).
func Shutdown() {
	if app != nil {
		app.Cancel()
		app.StopHub()
	}
}

// QR returns an SVG QR code for text.
func QR(text string) string { return core.QRSVG(text) }
