package core

import (
	"encoding/json"
	"errors"
	"strings"
)

// receiveCodeText shows a text that arrived with a code. The person typed the code on
// purpose, so there is nothing to accept: the text is simply there, ready to copy.
func (a *App) receiveCodeText(s *Session, x *Xfer, sc *secConn, m *manifest, set Settings) {
	if m.Text == "" || !textFits(m.Text) {
		sc.send(fError, []byte("bad text"))
		x.fail("generic", errors.New("bad text"))
		return
	}
	name := cleanName(m.Name)
	if m.Av != nil && len(m.Av.D) > 60000 {
		m.Av.D = ""
	}
	rj, _ := json.Marshal(map[string]any{"ok": true, "name": set.Name, "av": set.Av, "bio": set.Bio})
	if err := sc.send(fReply, rj); err != nil {
		x.fail("lost", err)
		return
	}
	x.update(func(p *PeerState) { p.Name, p.Av, p.Phase = name, m.Av, "done" })
	// a text that came with a code stays on this screen only: no history, no entry in the friends list
	s.update(func(st *State) { st.Phase, st.Text = "text", m.Text })
	a.notifyFn("msg", "")
}

// API is the single entry point the UI uses for friends and messages. args is a JSON
// array; the result is JSON (or a short string).
func (a *App) API(name, args string) string {
	var v []json.RawMessage
	json.Unmarshal([]byte(args), &v)
	str := func(i int) string {
		var s string
		if i < len(v) {
			json.Unmarshal(v[i], &s)
		}
		return s
	}
	boolean := func(i int) bool {
		var b bool
		if i < len(v) {
			json.Unmarshal(v[i], &b)
		}
		return b
	}
	h := a.hub
	js := func(x any) string { b, _ := json.Marshal(x); return string(b) }
	errKey := func(k string) string { return js(map[string]any{"err": k}) }
	ok := js(map[string]any{"ok": true})

	switch name {
	case "watch":
		h.watchPulse()
		return ok

	case "pairHost":
		a.PairHost()
		return ok
	case "pairJoin":
		a.PairJoin(str(0), str(1))
		return ok
	case "pairDecide":
		a.PairDecide(boolean(0))
		return ok

	case "friendSet": // [id, {"auto":bool,"hide":bool,"mine":bool}]
		var p map[string]bool
		if len(v) > 1 {
			json.Unmarshal(v[1], &p)
		}
		hid := false
		h.updateFriend(str(0), func(f *Friend) {
			if x, ok := p["auto"]; ok {
				f.Auto = x
			}
			if x, ok := p["hide"]; ok {
				hid = x && !f.Hide
				f.Hide = x
			}
			if x, ok := p["mine"]; ok {
				f.Mine = x
			}
		})
		if hid { // "hide me from this friend": they must see us leave at once
			go h.sendBye(map[string]bool{str(0): true})
		}
		return ok
	case "unfriend":
		h.removeFriend(str(0))
		return ok

	case "chat":
		id := str(0)
		if h.chat.markRead(id) {
			h.bump()
		}
		out := map[string]any{"msgs": h.chat.conv(id)}
		if f, found := h.friend(id); found {
			out["name"] = f.Name
			out["bio"] = f.Bio
		}
		return js(out)
	case "sendText":
		f, found := h.friend(str(0))
		text := strings.TrimSpace(str(1))
		if !found {
			return errKey("nofriend")
		}
		if text == "" {
			return errKey("empty")
		}
		if !textFits(text) {
			return errKey("toolong")
		}
		return js(map[string]any{"ok": true, "id": h.sendText(f, text, str(2))})
	case "editMsg": // [id, newText]: change one of my own text messages (the friend is told too)
		m, found := h.chat.get(str(0))
		text := strings.TrimSpace(str(1))
		switch {
		case !found || m.Dir != "out" || m.Kind != "text":
			return errKey("unknown")
		case text == "":
			return errKey("empty")
		case !textFits(text):
			return errKey("toolong")
		case text == m.Text:
			return ok
		}
		h.chat.setText(m.ID, text, true)
		if m.St == "sent" { // the friend has the old text: send the change, retrying until it arrives
			h.chat.setPend(m.ID, "edit")
			m.Text, m.Pend = text, "edit"
			go h.deliverOp(m.F, m)
		}
		h.bump()
		return ok
	case "retry":
		if m, found := h.chat.get(str(0)); found && m.Dir == "out" && m.Kind == "text" {
			go h.deliver(m.F, m.ID)
		}
		return ok
	case "delMsg": // [id, forEveryone]
		m, found := h.chat.get(str(0))
		if found && boolean(1) && m.Dir == "out" && m.Kind == "text" && m.St == "sent" {
			h.chat.tomb(m.ID) // gone for me now; the friend is told as soon as possible
			m.Kind, m.Pend = "text", "del"
			go h.deliverOp(m.F, m)
		} else {
			h.chat.del(str(0))
		}
		h.bump()
		return ok
	case "clearChat":
		h.chat.clearConv(str(0))
		h.bump()
		return ok
	case "clearAll":
		h.chat.clearAll()
		h.bump()
		return ok

	case "sendFiles":
		if e := a.StartSendFriend(str(0)); e != "" {
			return errKey(e)
		}
		return ok
	case "textCopied": // the person pressed Copy on a text that came with a code
		a.TextCopied()
		return ok
	case "netcheck":
		h.NetCheckStart()
		return ok
	case "netcheckGet":
		return js(h.NetCheckGet())
	case "sendTextCode":
		a.StartSendText(str(0))
		return ok
	case "sendCode": // [text]: the selected files and/or a text, shared with one code
		a.StartSendCode(str(0))
		return ok
	}
	return errKey("unknown")
}
