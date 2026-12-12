//go:build !windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"pibu/core"
	"pibu/internal/httpui"
)

type platform struct{}

func lines(out []byte) []string {
	var r []string
	for _, l := range strings.Split(string(bytes.TrimSpace(out)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			r = append(r, l)
		}
	}
	return r
}

func run(name string, args ...string) ([]byte, error) { return exec.Command(name, args...).Output() }

func (platform) PickFiles() ([]string, error) {
	if runtime.GOOS == "darwin" {
		out, err := run("osascript", "-e", `set f to choose file with multiple selections allowed`, "-e", `set o to ""`,
			"-e", `repeat with i in f`, "-e", `set o to o & POSIX path of i & linefeed`, "-e", `end repeat`, "-e", `return o`)
		if err != nil {
			return nil, nil // cancelled
		}
		return lines(out), nil
	}
	if _, err := exec.LookPath("zenity"); err == nil {
		out, err := run("zenity", "--file-selection", "--multiple", "--separator=\n", "--title=P.I.B.U.")
		if err != nil {
			return nil, nil
		}
		return lines(out), nil
	}
	if _, err := exec.LookPath("kdialog"); err == nil {
		out, err := run("kdialog", "--getopenfilename", os.Getenv("HOME"), "--multiple", "--separate-output")
		if err != nil {
			return nil, nil
		}
		return lines(out), nil
	}
	return nil, errors.New("nodialog")
}

func (platform) PickFolder(title string) (string, error) {
	if runtime.GOOS == "darwin" {
		out, err := run("osascript", "-e", `POSIX path of (choose folder with prompt "`+strings.ReplaceAll(title, `"`, "")+`")`)
		if err != nil {
			return "", nil
		}
		return strings.TrimRight(strings.TrimSpace(string(out)), "/"), nil
	}
	if _, err := exec.LookPath("zenity"); err == nil {
		out, err := run("zenity", "--file-selection", "--directory", "--title="+title)
		if err != nil {
			return "", nil
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := exec.LookPath("kdialog"); err == nil {
		out, err := run("kdialog", "--getexistingdirectory", os.Getenv("HOME"))
		if err != nil {
			return "", nil
		}
		return strings.TrimSpace(string(out)), nil
	}
	return "", errors.New("nodialog")
}

func (platform) Open(p string) {
	cmd := "xdg-open"
	if runtime.GOOS == "darwin" {
		cmd = "open"
	}
	exec.Command(cmd, p).Start()
}

// launch opens the UI in a chromium-style "app" window if available, otherwise in the default browser.
func launch(url, dataDir string) {
	var cands []string
	switch runtime.GOOS {
	case "darwin":
		cands = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", "/Applications/Chromium.app/Contents/MacOS/Chromium", "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"}
	default:
		cands = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "microsoft-edge-stable", "brave-browser"}
	}
	for _, c := range cands {
		path := c
		if !filepath.IsAbs(c) {
			p, err := exec.LookPath(c)
			if err != nil {
				continue
			}
			path = p
		} else if _, err := os.Stat(c); err != nil {
			continue
		}
		cmd := exec.Command(path, "--app="+url, "--user-data-dir="+filepath.Join(dataDir, "browser"), "--window-size=580,840", "--no-first-run", "--no-default-browser-check")
		if cmd.Start() == nil {
			return
		}
	}
	open := "xdg-open"
	if runtime.GOOS == "darwin" {
		open = "open"
	}
	exec.Command(open, url).Start()
}

func main() {
	dir := core.DataDir()
	ui := core.FindUI()
	if ui == "" {
		fmt.Fprintln(os.Stderr, "P.I.B.U.: UI files not found - keep the pibu-data folder next to the program.")
		os.Exit(1)
	}
	app := core.NewApp(dir)
	app.StartHub()
	srv := httpui.New(app, ui, platform{})
	ln, url, err := srv.Listen()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	go srv.Serve(ln)
	if os.Getenv("PIBU_NO_LAUNCH") == "" {
		launch(url, dir)
	}
	fmt.Println("P.I.B.U. is running:", url)
	// quit when the window has been closed and nothing is transferring
	for range time.Tick(2 * time.Second) {
		if srv.Idle() > 25*time.Second && app.ActiveTransfers() == 0 {
			app.Cancel()
			app.StopHub() // friends see us leave right now
			return
		}
	}
}
