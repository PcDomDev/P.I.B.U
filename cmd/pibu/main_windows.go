//go:build windows

package main

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"image"
	"image/draw"
	"image/png"
	"log"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"path/filepath"

	"github.com/jchv/go-webview2"
	"pibu/core"
)

const appName = "P.I.B.U."

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	comdlg32 = syscall.NewLazyDLL("comdlg32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")

	pGetOpenFileName = comdlg32.NewProc("GetOpenFileNameW")
	pBrowse          = shell32.NewProc("SHBrowseForFolderW")
	pPathFromID      = shell32.NewProc("SHGetPathFromIDListW")
	pCoTaskMemFree   = ole32.NewProc("CoTaskMemFree")
	pDwmSet          = dwmapi.NewProc("DwmSetWindowAttribute")
	pMessageBox      = user32.NewProc("MessageBoxW")
	pDPIAware        = user32.NewProc("SetProcessDPIAware")
	pGetDpiSystem    = user32.NewProc("GetDpiForSystem")
	pGetMetrics      = user32.NewProc("GetSystemMetrics")
	pSetWindowLong   = user32.NewProc("SetWindowLongPtrW")
	pCallWindowProc  = user32.NewProc("CallWindowProcW")
	pShowWindow      = user32.NewProc("ShowWindow")
	pSetForeground   = user32.NewProc("SetForegroundWindow")
	pGetForeground   = user32.NewProc("GetForegroundWindow")
	pPostMessage     = user32.NewProc("PostMessageW")
	pSendMessage     = user32.NewProc("SendMessageW")
	pCreatePopup     = user32.NewProc("CreatePopupMenu")
	pAppendMenu      = user32.NewProc("AppendMenuW")
	pTrackPopup      = user32.NewProc("TrackPopupMenu")
	pDestroyMenu     = user32.NewProc("DestroyMenu")
	pGetCursorPos    = user32.NewProc("GetCursorPos")
	pFlashWindow     = user32.NewProc("FlashWindowEx")
	pCreateIconInd   = user32.NewProc("CreateIconIndirect")
	pOpenClipboard   = user32.NewProc("OpenClipboard")
	pCloseClipboard  = user32.NewProc("CloseClipboard")
	pEmptyClipboard  = user32.NewProc("EmptyClipboard")
	pGetClipData     = user32.NewProc("GetClipboardData")
	pSetClipData     = user32.NewProc("SetClipboardData")
	pCreateBitmap    = gdi32.NewProc("CreateBitmap")
	pGlobalAlloc     = kernel32.NewProc("GlobalAlloc")
	pGlobalLock      = kernel32.NewProc("GlobalLock")
	pGlobalUnlock    = kernel32.NewProc("GlobalUnlock")
	pExecState       = kernel32.NewProc("SetThreadExecutionState")
	pShellExecute    = shell32.NewProc("ShellExecuteW")
	pNotifyIcon      = shell32.NewProc("Shell_NotifyIconW")
)

const (
	wmClose   = 0x0010
	wmSetIcon = 0x0080
	wmTray    = 0x8001
	wmLUp     = 0x0202
	wmLDbl    = 0x0203
	wmRUp     = 0x0205
)

type openFileName struct {
	lStructSize       uint32
	hwndOwner         uintptr
	hInstance         uintptr
	lpstrFilter       *uint16
	lpstrCustomFilter *uint16
	nMaxCustFilter    uint32
	nFilterIndex      uint32
	lpstrFile         *uint16
	nMaxFile          uint32
	lpstrFileTitle    *uint16
	nMaxFileTitle     uint32
	lpstrInitialDir   *uint16
	lpstrTitle        *uint16
	flags             uint32
	nFileOffset       uint16
	nFileExtension    uint16
	lpstrDefExt       *uint16
	lCustData         uintptr
	lpfnHook          uintptr
	lpTemplateName    *uint16
	pvReserved        uintptr
	dwReserved        uint32
	flagsEx           uint32
}

type browseInfo struct {
	hwndOwner      uintptr
	pidlRoot       uintptr
	pszDisplayName *uint16
	lpszTitle      *uint16
	ulFlags        uint32
	lpfn           uintptr
	lParam         uintptr
	iImage         int32
}

type notifyIconData struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

type iconInfo struct {
	fIcon    uint32
	xHot     uint32
	yHot     uint32
	hbmMask  uintptr
	hbmColor uintptr
}

type flashInfo struct {
	cbSize  uint32
	hwnd    uintptr
	flags   uint32
	count   uint32
	timeout uint32
}

type point struct{ x, y int32 }

func utf16p(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }

func copyUTF16(dst []uint16, s string) {
	u := utf16.Encode([]rune(s))
	if len(u) > len(dst)-1 {
		u = u[:len(dst)-1]
	}
	copy(dst, u)
}

// ---------- dialogs ----------

func pickFiles(owner uintptr) []string {
	buf := make([]uint16, 1<<19)
	filter := []uint16{'A', 'l', 'l', ' ', 'f', 'i', 'l', 'e', 's', 0, '*', '.', '*', 0, 0}
	ofn := openFileName{
		hwndOwner:   owner,
		lpstrFilter: &filter[0],
		lpstrFile:   &buf[0],
		nMaxFile:    uint32(len(buf)),
		flags:       0x200 | 0x80000 | 0x1000 | 0x800 | 0x8,
	}
	ofn.lStructSize = uint32(unsafe.Sizeof(ofn))
	if r, _, _ := pGetOpenFileName.Call(uintptr(unsafe.Pointer(&ofn))); r == 0 {
		return nil
	}
	var parts []string
	start := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] == 0 {
			if i == start {
				break
			}
			parts = append(parts, syscall.UTF16ToString(buf[start:i]))
			start = i + 1
		}
	}
	if len(parts) <= 1 {
		return parts
	}
	out := make([]string, 0, len(parts)-1)
	for _, n := range parts[1:] {
		out = append(out, parts[0]+`\`+n)
	}
	return out
}

func pickFolder(owner uintptr, title string) string {
	name := make([]uint16, 260)
	bi := browseInfo{hwndOwner: owner, pszDisplayName: &name[0], lpszTitle: utf16p(title), ulFlags: 0x1 | 0x40}
	pidl, _, _ := pBrowse.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return ""
	}
	defer pCoTaskMemFree.Call(pidl)
	path := make([]uint16, 1024)
	if r, _, _ := pPathFromID.Call(pidl, uintptr(unsafe.Pointer(&path[0]))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(path)
}

func setTitleBarDark(hwnd uintptr, dark bool) {
	v := int32(0)
	if dark {
		v = 1
	}
	pDwmSet.Call(hwnd, 20, uintptr(unsafe.Pointer(&v)), 4)
	pDwmSet.Call(hwnd, 19, uintptr(unsafe.Pointer(&v)), 4)
}

// ---------- clipboard ----------

func clipGet() string {
	if r, _, _ := pOpenClipboard.Call(0); r == 0 {
		return ""
	}
	defer pCloseClipboard.Call()
	h, _, _ := pGetClipData.Call(13)
	if h == 0 {
		return ""
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return ""
	}
	defer pGlobalUnlock.Call(h)
	var u []uint16
	for i := 0; i < 4096; i++ {
		c := *(*uint16)(unsafe.Pointer(p + uintptr(i)*2))
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

func clipSet(s string) {
	u := utf16.Encode([]rune(s + "\x00"))
	h, _, _ := pGlobalAlloc.Call(2, uintptr(len(u)*2))
	if h == 0 {
		return
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return
	}
	for i, c := range u {
		*(*uint16)(unsafe.Pointer(p + uintptr(i)*2)) = c
	}
	pGlobalUnlock.Call(h)
	if r, _, _ := pOpenClipboard.Call(0); r == 0 {
		return
	}
	pEmptyClipboard.Call()
	pSetClipData.Call(13, h)
	pCloseClipboard.Call()
}

// ---------- app icon (drawn at runtime, no resource files) ----------

//go:embed icon64.png
var iconPNG []byte

// makeIcon builds the window/tray icon from the embedded PNG (the same artwork as the exe icon).
func makeIcon() uintptr {
	img, err := png.Decode(bytes.NewReader(iconPNG))
	if err != nil {
		return 0
	}
	b := img.Bounds()
	n := image.NewNRGBA(b)
	draw.Draw(n, b, img, b.Min, draw.Src)
	w, h := b.Dx(), b.Dy()
	pix := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		pix[i*4], pix[i*4+1], pix[i*4+2], pix[i*4+3] = n.Pix[i*4+2], n.Pix[i*4+1], n.Pix[i*4], n.Pix[i*4+3]
	}
	color, _, _ := pCreateBitmap.Call(uintptr(w), uintptr(h), 1, 32, uintptr(unsafe.Pointer(&pix[0])))
	mask := make([]byte, w*h/8)
	hm, _, _ := pCreateBitmap.Call(uintptr(w), uintptr(h), 1, 1, uintptr(unsafe.Pointer(&mask[0])))
	ii := iconInfo{fIcon: 1, hbmMask: hm, hbmColor: color}
	hIcon, _, _ := pCreateIconInd.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}

// ---------- tray and window procedure ----------

type shell struct {
	app      *core.App
	hwnd     uintptr
	icon     uintptr
	oldProc  uintptr
	hidden   bool
	inTray   bool
	quitting bool
}

func (s *shell) tray(op uint32, tip, title, text string) {
	nid := notifyIconData{hWnd: s.hwnd, uID: 1, uFlags: 1 | 2 | 4, uCallbackMessage: wmTray, hIcon: s.icon}
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	copyUTF16(nid.szTip[:], tip)
	if text != "" {
		nid.uFlags |= 0x10
		copyUTF16(nid.szInfo[:], text)
		copyUTF16(nid.szInfoTitle[:], title)
		nid.dwInfoFlags = 1
	}
	pNotifyIcon.Call(uintptr(op), uintptr(unsafe.Pointer(&nid)))
}

func (s *shell) hideToTray() {
	if !s.inTray {
		s.tray(0, appName, "", "")
		s.inTray = true
	}
	pShowWindow.Call(s.hwnd, 0)
	s.hidden = true
}

func (s *shell) show() {
	pShowWindow.Call(s.hwnd, 9)
	pSetForeground.Call(s.hwnd)
	s.hidden = false
	if s.inTray {
		s.tray(2, appName, "", "")
		s.inTray = false
	}
}

func (s *shell) quit() {
	s.quitting = true
	if s.inTray {
		s.tray(2, appName, "", "")
		s.inTray = false
	}
	pPostMessage.Call(s.hwnd, wmClose, 0, 0)
}

func (s *shell) menu() {
	open, quit := "Open", "Quit"
	if s.app.Lang() == "ru" {
		open, quit = "Открыть", "Выход"
	}
	m, _, _ := pCreatePopup.Call()
	pAppendMenu.Call(m, 0, 1, uintptr(unsafe.Pointer(utf16p(open))))
	pAppendMenu.Call(m, 0, 2, uintptr(unsafe.Pointer(utf16p(quit))))
	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForeground.Call(s.hwnd)
	cmd, _, _ := pTrackPopup.Call(m, 0x100|0x2, uintptr(pt.x), uintptr(pt.y), 0, s.hwnd, 0)
	pDestroyMenu.Call(m)
	switch cmd {
	case 1:
		s.show()
	case 2:
		s.quit()
	}
}

func (s *shell) proc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case wmClose:
		if !s.quitting && s.app.Settings().Tray {
			s.hideToTray()
			return 0
		}
	case wmTray:
		switch lp & 0xFFFF {
		case wmLUp, wmLDbl:
			s.show()
		case wmRUp:
			s.menu()
		}
		return 0
	}
	r, _, _ := pCallWindowProc.Call(s.oldProc, hwnd, msg, wp, lp)
	return r
}

func (s *shell) notify(kind, who string) {
	if !s.app.Settings().Notify {
		return
	}
	fg, _, _ := pGetForeground.Call()
	if fg == s.hwnd && !s.hidden {
		return
	}
	fi := flashInfo{hwnd: s.hwnd, flags: 3 | 0xC, count: 3}
	fi.cbSize = uint32(unsafe.Sizeof(fi))
	pFlashWindow.Call(uintptr(unsafe.Pointer(&fi)))
	if s.hidden {
		text := "Transfer complete"
		if s.app.Lang() == "ru" {
			text = "Передача завершена"
		}
		if kind == "msg" {
			text = "New message"
			if s.app.Lang() == "ru" {
				text = "Новое сообщение"
			}
		}
		if who != "" {
			text = who + ": " + strings.ToLower(text[:1]) + text[1:]
		}
		s.tray(1, appName, appName, text)
	}
}

type msgWriter struct{}

func (msgWriter) Write(p []byte) (int, error) {
	pMessageBox.Call(0, uintptr(unsafe.Pointer(utf16p(string(p)+"\n\nP.I.B.U. needs the Microsoft Edge WebView2 Runtime (built into Windows 11)."))),
		uintptr(unsafe.Pointer(utf16p(appName))), 0x10)
	return len(p), nil
}

func main() {
	log.SetOutput(msgWriter{})
	pDPIAware.Call()
	scale := uint(100)
	if dpi, _, _ := pGetDpiSystem.Call(); dpi != 0 {
		scale = uint(dpi) * 100 / 96
	}
	dir := core.DataDir()
	htmlB, err1 := os.ReadFile(filepath.Join(dir, "ui", "index.html"))
	fontB, err2 := os.ReadFile(filepath.Join(dir, "ui", "nunito.woff2"))
	if err1 != nil || err2 != nil {
		pMessageBox.Call(0, uintptr(unsafe.Pointer(utf16p("UI files not found in:\n"+filepath.Join(dir, "ui")+"\n\nKeep the pibu-data folder next to pibu.exe."))), uintptr(unsafe.Pointer(utf16p(appName))), 0x10)
		return
	}
	app := core.NewApp(dir)
	app.StartHub()
	tmp, _ := os.MkdirTemp("", "pibu-")
	// start a bit larger, but never taller than the screen
	width, height := 580*scale/100, 840*scale/100
	if sh, _, _ := pGetMetrics.Call(1); sh > 0 && uint(sh) < height+120 {
		height = uint(sh) - 120
	}
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:  tmp,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title:  appName,
			Width:  width,
			Height: height,
			Center: true,
		},
	})
	if w == nil {
		return
	}
	hwnd := uintptr(w.Window())
	w.SetSize(int(420*scale/100), int(600*scale/100), webview2.HintMin)

	sh := &shell{app: app, hwnd: hwnd}
	sh.icon = makeIcon()
	pSendMessage.Call(hwnd, wmSetIcon, 1, sh.icon)
	pSendMessage.Call(hwnd, wmSetIcon, 0, sh.icon)
	app.OnNotify = sh.notify
	if d, ok := w.(interface{ SetDropCallback(func([]string)) }); ok {
		d.SetDropCallback(app.DropFiles)
	}
	cb := syscall.NewCallback(sh.proc)
	sh.oldProc, _, _ = pSetWindowLong.Call(hwnd, ^uintptr(3), cb) // GWLP_WNDPROC = -4

	w.Bind("tState", app.StateJSON)
	w.Bind("tSettings", app.SettingsJSON)
	w.Bind("tSave", app.SaveSettings)
	w.Bind("tLang", app.SetLang)
	w.Bind("tPickFiles", func() {
		if p := pickFiles(hwnd); len(p) > 0 {
			app.AddToSelection(p)
		}
	})
	w.Bind("tPickFolder", func(title string) {
		if p := pickFolder(hwnd, title); p != "" {
			app.AddToSelection([]string{p})
		}
	})
	w.Bind("tPickDest", func(title string) string { return pickFolder(hwnd, title) })
	w.Bind("tClear", app.ClearSelection)
	w.Bind("tRemove", app.RemoveFromSelection)
	w.Bind("tSend", app.StartSend)
	w.Bind("tReceive", app.StartReceive)
	w.Bind("tAccept", app.Accept)
	w.Bind("tCancel", app.Cancel)
	w.Bind("tApi", app.API)
	w.Bind("tPause", app.XferPause)
	w.Bind("tXCancel", app.XferCancel)
	w.Bind("tDecide", app.XferDecide)
	w.Bind("tCopy", clipSet)
	w.Bind("tPaste", clipGet)
	w.Bind("tOpen", func(p string) {
		if p != "" {
			pShellExecute.Call(0, uintptr(unsafe.Pointer(utf16p("open"))), uintptr(unsafe.Pointer(utf16p(p))), 0, 0, 1)
		}
	})
	w.Bind("tSpeedTest", app.SpeedTest)
	w.Bind("tDiskTest", app.DiskTest)
	w.Bind("tTheme", func(dark bool) { setTitleBarDark(hwnd, dark) })
	w.Bind("tIcon", func(string) {})

	// keep the PC awake while something is transferring
	go func() {
		runtime.LockOSThread()
		var on bool
		for range time.Tick(4 * time.Second) {
			busy := app.ActiveTransfers() > 0
			if busy != on {
				on = busy
				if busy {
					pExecState.Call(0x80000001)
				} else {
					pExecState.Call(0x80000000)
				}
			}
		}
	}()

	setTitleBarDark(hwnd, app.Settings().Theme != "light")
	w.SetHtml(strings.Replace(string(htmlB), "{{FONTURL}}", `"data:font/woff2;base64,`+base64.StdEncoding.EncodeToString(fontB)+`"`, 1))
	w.Run()
	app.Cancel()
	app.StopHub() // friends see us leave right now
	w.Destroy()
	os.RemoveAll(tmp)
}
