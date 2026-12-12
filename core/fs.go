package core

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// FileRef is one file inside a shared item.
type FileRef struct {
	Rel  string // "/"-separated path inside the share; first segment is the item's name
	Size int64
	ID   string // OS path or platform URI used to open the file
}

// Sink is one output file being received.
type Sink interface {
	io.Writer
	Commit() error          // the file is complete
	Abort(keepPartial bool) // cancelled or failed
	Delete()                // remove a committed file
}

// FS abstracts storage so that desktop (paths) and Android (content URIs) share one engine.
type FS interface {
	Name(item string) string
	Expand(item string) ([]FileRef, error)
	Open(id string) (io.ReadCloser, error)
	Prepare(dest string) error
	UniqueTop(dest, name string, isDir bool) string
	Create(dest string, parts []string) (Sink, error)
}

type osFS struct{}

func (osFS) Name(item string) string { return filepath.Base(item) }

func (osFS) Expand(item string) ([]FileRef, error) {
	fi, err := os.Stat(item)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(item)
	if !fi.IsDir() {
		return []FileRef{{Rel: base, Size: fi.Size(), ID: item}}, nil
	}
	var out []FileRef
	filepath.WalkDir(item, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(item, p)
		out = append(out, FileRef{Rel: base + "/" + filepath.ToSlash(rel), Size: info.Size(), ID: p})
		return nil
	})
	return out, nil
}

func (osFS) Open(id string) (io.ReadCloser, error) { return os.Open(id) }
func (osFS) Prepare(dest string) error             { return os.MkdirAll(dest, 0o755) }
func (osFS) UniqueTop(dest, name string, isDir bool) string {
	return uniqueName(dest, name, isDir)
}

type osSink struct {
	f          *os.File
	part, full string
}

func (osFS) Create(dest string, parts []string) (Sink, error) {
	full := filepath.Join(append([]string{dest}, parts...)...)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(full + ".part")
	if err != nil {
		return nil, err
	}
	return &osSink{f: f, part: full + ".part", full: full}, nil
}

func (s *osSink) Write(p []byte) (int, error) { return s.f.Write(p) }
func (s *osSink) Commit() error {
	if err := s.f.Close(); err != nil {
		return err
	}
	return os.Rename(s.part, s.full)
}
func (s *osSink) Abort(keep bool) {
	s.f.Close()
	if !keep {
		os.Remove(s.part)
	}
}
func (s *osSink) Delete() { os.Remove(s.full) }
