// Package httpui serves the P.I.B.U. interface over a local HTTP API. It is used
// where there is no native webview binding (Linux, macOS, Android).
package httpui

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"pibu/core"
)

// Platform provides native dialogs and OS integration.
type Platform interface {
	PickFiles() ([]string, error)
	PickFolder(title string) (string, error)
	Open(path string)
}

type Server struct {
	App   *core.App
	UIDir string
	Plat  Platform
	Token string
	last  atomic.Int64
	port  int
}

func New(app *core.App, uiDir string, plat Platform) *Server {
	b := make([]byte, 16)
	rand.Read(b)
	s := &Server{App: app, UIDir: uiDir, Plat: plat, Token: hex.EncodeToString(b)}
	s.last.Store(time.Now().UnixNano())
	return s
}

// Listen opens a random local port and returns the URL to open in a browser.
func (s *Server) Listen() (net.Listener, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	s.port = ln.Addr().(*net.TCPAddr).Port
	return ln, "http://127.0.0.1:" + itoa(s.port) + "/?t=" + s.Token, nil
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func (s *Server) Serve(ln net.Listener) { http.Serve(ln, s.Handler()) }

// Idle reports how long no request has been received.
func (s *Server) Idle() time.Duration { return time.Since(time.Unix(0, s.last.Load())) }

func (s *Server) authed(r *http.Request) bool {
	if h := r.Host; h != "127.0.0.1:"+itoa(s.port) && h != "localhost:"+itoa(s.port) {
		return false
	}
	if c, err := r.Cookie("pibu"); err == nil && c.Value == s.Token {
		return true
	}
	return r.URL.Query().Get("t") == s.Token
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.last.Store(time.Now().UnixNano())
		switch r.URL.Path {
		case "/":
			b, err := os.ReadFile(filepath.Join(s.UIDir, "index.html"))
			if err != nil {
				http.Error(w, "UI files not found in "+s.UIDir, 500)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "pibu", Value: s.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Write([]byte(strings.Replace(string(b), "{{FONTURL}}", `"/nunito.woff2"`, 1)))
		case "/icon.png":
			w.Header().Set("Content-Type", "image/png")
			http.ServeFile(w, r, filepath.Join(s.UIDir, "icon.png"))
		case "/nunito.woff2":
			w.Header().Set("Content-Type", "font/woff2")
			http.ServeFile(w, r, filepath.Join(s.UIDir, "nunito.woff2"))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !s.authed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.last.Store(time.Now().UnixNano())
		var args []json.RawMessage
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&args)
		res := s.call(strings.TrimPrefix(r.URL.Path, "/api/"), args)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(res)
	})
	return mux
}

func argStr(a []json.RawMessage, i int) (v string) {
	if i < len(a) {
		json.Unmarshal(a[i], &v)
	}
	return
}
func argInt(a []json.RawMessage, i int) (v int) {
	if i < len(a) {
		json.Unmarshal(a[i], &v)
	}
	return
}
func argBool(a []json.RawMessage, i int) (v bool) {
	if i < len(a) {
		json.Unmarshal(a[i], &v)
	}
	return
}

func (s *Server) call(name string, a []json.RawMessage) any {
	app := s.App
	switch name {
	case "tState":
		return app.StateJSON()
	case "tSettings":
		return app.SettingsJSON()
	case "tSave":
		return app.SaveSettings(argStr(a, 0))
	case "tLang":
		app.SetLang(argStr(a, 0))
	case "tPickFiles":
		p, err := s.Plat.PickFiles()
		if err != nil {
			return "ERR:" + err.Error()
		}
		if len(p) > 0 {
			app.AddToSelection(p)
		}
	case "tPickFolder":
		p, err := s.Plat.PickFolder(argStr(a, 0))
		if err != nil {
			return "ERR:" + err.Error()
		}
		if p != "" {
			app.AddToSelection([]string{p})
		}
	case "tPickDest":
		p, err := s.Plat.PickFolder(argStr(a, 0))
		if err != nil {
			return "ERR:" + err.Error()
		}
		return p
	case "tDropPaths":
		var p []string
		if len(a) > 0 {
			json.Unmarshal(a[0], &p)
		}
		app.DropFiles(p)
	case "tClear":
		app.ClearSelection()
	case "tRemove":
		app.RemoveFromSelection(argInt(a, 0))
	case "tSend":
		app.StartSend()
	case "tReceive":
		app.StartReceive(argStr(a, 0), argStr(a, 1))
	case "tAccept":
		app.Accept(argBool(a, 0), argStr(a, 1))
	case "tCancel":
		app.Cancel()
	case "tApi": // friends, messages, pairing (see core/api.go)
		return app.API(argStr(a, 0), argStr(a, 1))
	case "tPause":
		app.XferPause(argInt(a, 0), argBool(a, 1))
	case "tXCancel":
		app.XferCancel(argInt(a, 0), argBool(a, 1))
	case "tDecide":
		app.XferDecide(argInt(a, 0), argBool(a, 1))
	case "tOpen":
		if p := argStr(a, 0); p != "" {
			s.Plat.Open(p)
		}
	case "tQR":
		return core.QRSVG(argStr(a, 0))
	case "tSpeedTest":
		app.SpeedTest()
	case "tDiskTest":
		app.DiskTest()
	}
	return ""
}
