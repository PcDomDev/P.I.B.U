package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	maxText      = 400 << 10 // longest text message in bytes (100 000 characters of any script)
	maxMsgs      = 1000      // history is trimmed to this many entries
	maxTextTotal = 8 << 20   // and to this many bytes of text
	quickConv    = "_"       // conversation for texts received with a code (no friend)
)

// Msg is one entry of a conversation: a text or a record of transferred files.
type Msg struct {
	ID   string `json:"id"`
	F    string `json:"f"`              // conversation: friend id or quickConv
	Dir  string `json:"dir"`            // in | out
	Kind string `json:"kind"`           // text | file
	Text string `json:"text,omitempty"` // text messages
	Name string `json:"name,omitempty"` // files: first item names
	N    int    `json:"n,omitempty"`    // files: how many files
	Size int64  `json:"size,omitempty"` // files: total bytes
	TS   int64  `json:"ts"`
	St   string `json:"st,omitempty"`   // outgoing: sending | queued | sent
	New  bool   `json:"new,omitempty"`  // incoming and not read yet
	Who  string `json:"who,omitempty"`  // quick texts: the sender's name
	Re   string `json:"re,omitempty"`   // replies: id of the message answered
	Rq   string `json:"rq,omitempty"`   // ... and a short quote of it
	Ed   bool   `json:"ed,omitempty"`   // text was edited
	Pend string `json:"pend,omitempty"` // change not yet delivered to the friend: edit | del
}

type chatStore struct {
	mu   sync.Mutex
	path string
	keep func() bool // persist to disk?
	msgs []Msg
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (c *chatStore) load(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path = path
	if path == "" {
		return
	}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &c.msgs)
	}
	out := c.msgs[:0] // texts that arrived with a code are no longer kept
	for _, m := range c.msgs {
		if m.F != quickConv {
			out = append(out, m)
		}
	}
	c.msgs = out
}

// saveLocked writes the history (or removes the file when history is off).
func (c *chatStore) saveLocked() {
	if c.path == "" {
		return
	}
	if c.keep != nil && !c.keep() {
		os.Remove(c.path)
		return
	}
	b, err := json.Marshal(c.msgs)
	if err != nil {
		return
	}
	tmp := c.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, c.path)
	}
}

func (c *chatStore) trimLocked() {
	total := 0
	for _, m := range c.msgs {
		total += len(m.Text)
	}
	for len(c.msgs) > 0 && (len(c.msgs) > maxMsgs || total > maxTextTotal) {
		total -= len(c.msgs[0].Text)
		c.msgs = c.msgs[1:]
	}
}

func (c *chatStore) add(m Msg) Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.ID == "" {
		m.ID = randHex(8)
	}
	if m.TS == 0 {
		m.TS = time.Now().Unix()
	}
	c.msgs = append(c.msgs, m)
	c.trimLocked()
	c.saveLocked()
	return m
}

func (c *chatStore) has(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if m.ID == id {
			return true
		}
	}
	return false
}

func (c *chatStore) get(id string) (Msg, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if m.ID == id {
			return m, true
		}
	}
	return Msg{}, false
}

func (c *chatStore) setStatus(id, st string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.msgs {
		if c.msgs[i].ID == id {
			c.msgs[i].St = st
			c.saveLocked()
			return
		}
	}
}

func (c *chatStore) del(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.msgs {
		if c.msgs[i].ID == id {
			c.msgs = append(c.msgs[:i], c.msgs[i+1:]...)
			c.saveLocked()
			return
		}
	}
}

func (c *chatStore) clearConv(conv string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.msgs[:0]
	for _, m := range c.msgs {
		if m.F != conv {
			out = append(out, m)
		}
	}
	c.msgs = out
	c.saveLocked()
}

func (c *chatStore) clearAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = nil
	c.saveLocked()
}

func (c *chatStore) conv(conv string) []Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Msg{}
	for _, m := range c.msgs {
		if m.F == conv && m.Kind != "tomb" {
			out = append(out, m)
		}
	}
	return out
}

// markRead clears the unread flag of a conversation; it reports whether anything changed.
func (c *chatStore) markRead(conv string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for i := range c.msgs {
		if c.msgs[i].F == conv && c.msgs[i].New {
			c.msgs[i].New = false
			changed = true
		}
	}
	if changed {
		c.saveLocked()
	}
	return changed
}

// info returns the unread count, the number of messages waiting for a friend and the newest message.
func (c *chatStore) info(conv string) (unread, queued int, last Msg, has bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if m.F != conv || m.Kind == "tomb" {
			continue
		}
		has, last = true, m
		if m.New {
			unread++
		}
		if m.Dir == "out" && m.St == "queued" {
			queued++
		}
	}
	return
}

func (c *chatStore) queued(conv string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, m := range c.msgs {
		if m.F == conv && m.Dir == "out" && m.Kind == "text" && (m.St == "queued" || m.St == "sending") {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// prune deletes everything older than days (0 keeps all).
func (c *chatStore) prune(days int) {
	if days <= 0 {
		return
	}
	cut := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.msgs[:0]
	for _, m := range c.msgs {
		if m.TS >= cut {
			out = append(out, m)
		}
	}
	if len(out) != len(c.msgs) {
		c.msgs = out
		c.saveLocked()
	}
}

func (c *chatStore) wipeDisk() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path != "" {
		os.Remove(c.path)
	}
}

func chatPath(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "pibu.chats.json")
}

// setText replaces the text of a message (an edit).
func (c *chatStore) setText(id, text string, edited bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.msgs {
		if c.msgs[i].ID == id && c.msgs[i].Kind == "text" {
			c.msgs[i].Text, c.msgs[i].Ed = text, edited
			c.saveLocked()
			return true
		}
	}
	return false
}

func (c *chatStore) setPend(id, pend string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.msgs {
		if c.msgs[i].ID == id {
			c.msgs[i].Pend = pend
			c.saveLocked()
			return
		}
	}
}

// tomb replaces a message by an invisible marker that still tells the friend to delete it.
func (c *chatStore) tomb(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.msgs {
		if c.msgs[i].ID == id {
			c.msgs[i] = Msg{ID: id, F: c.msgs[i].F, Dir: "out", Kind: "tomb", TS: c.msgs[i].TS, Pend: "del"}
			c.saveLocked()
			return
		}
	}
}

// pendingOps lists changes (edits, deletions) a friend has not heard about yet.
func (c *chatStore) pendingOps(conv string) []Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Msg
	for _, m := range c.msgs {
		if m.F == conv && m.Pend != "" {
			out = append(out, m)
		}
	}
	return out
}

// snippet is the short quote shown above a reply.
func (c *chatStore) snippet(id string) string {
	m, ok := c.get(id)
	if !ok {
		return ""
	}
	t := m.Text
	if m.Kind == "file" {
		t = m.Name
	}
	t = strings.Join(strings.Fields(t), " ")
	if r := []rune(t); len(r) > 120 {
		t = string(r[:120]) + "…"
	}
	return t
}
