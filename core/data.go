package core

import (
	"os"
	"path/filepath"
	"strings"
)

// DataDir returns the folder for settings and UI files: "pibu-data" next to the
// program, or a per-user folder if the program's folder is not writable.
func DataDir() string {
	if exe, err := os.Executable(); err == nil && !strings.Contains(exe, ".app/Contents/") {
		d := filepath.Join(filepath.Dir(exe), "pibu-data")
		if os.MkdirAll(d, 0o755) == nil {
			p := filepath.Join(d, ".w")
			if f, err := os.Create(p); err == nil {
				f.Close()
				os.Remove(p)
				return d
			}
		}
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	d := filepath.Join(base, "PIBU")
	os.MkdirAll(d, 0o755)
	return d
}

// FindUI returns the folder that contains index.html: next to the program,
// in the data folder, or inside a macOS app bundle.
func FindUI() string {
	var c []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		c = append(c, filepath.Join(dir, "pibu-data", "ui"), filepath.Join(dir, "..", "Resources", "ui"), filepath.Join(dir, "ui"))
	}
	c = append(c, filepath.Join(DataDir(), "ui"))
	for _, d := range c {
		if _, err := os.Stat(filepath.Join(d, "index.html")); err == nil {
			return d
		}
	}
	return ""
}
