package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	_ "embed"

	webview "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

//go:embed assets/saved.wav
var wavSaved []byte

//go:embed assets/mark.wav
var wavMark []byte

var (
	logMu         sync.Mutex
	hidden        uintptr
	manualStopped atomic.Uint32
	hkMu          sync.Mutex
	hkErr         = []string{}
	noteMu        sync.Mutex
	noteText      string
	noteSeq       int
	bannerMark    bool
)

func logf(f string, a ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	p := filepath.Join(dataDir, "freedomclips.log")
	if st, err := os.Stat(p); err == nil && st.Size() > 1<<20 {
		os.Rename(p, p+".old")
	}
	if h, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintf(h, time.Now().Format("2006-01-02 15:04:05 ")+f+"\r\n", a...)
		h.Close()
	}
}

func main() {
	runtime.LockOSThread()
	if pSetDpiCtx.Find() == nil {
		pSetDpiCtx.Call(^uintptr(3)) // per-monitor v2
	}
	base, _ := os.UserConfigDir()
	dataDir = filepath.Join(base, appID)
	os.MkdirAll(dataDir, 0o755)
	if len(os.Args) == 3 && os.Args[1] == "--window" {
		runWindow(os.Args[2])
		return
	}
	showEvent, _ := windows.CreateEvent(nil, 0, 0, u16(`Local\FreedomClipsShow`))
	for i := 0; ; i++ {
		m, err := windows.CreateMutex(nil, false, u16(`Local\FreedomClipsRunning`))
		if err != windows.ERROR_ALREADY_EXISTS {
			break
		}
		windows.CloseHandle(m)
		if len(os.Args) > 1 && os.Args[1] == "--updated" && i < 150 { // the old version is still closing
			time.Sleep(200 * time.Millisecond)
			continue
		}
		windows.SetEvent(showEvent) // already running: ask it to show its window
		return
	}
	retireOld()
	moveIn()
	loadConfig()
	jobInit()
	os.RemoveAll(filepath.Join(cfg().SaveDir, ".buffer")) // leftovers from a crash or power cut
	if old, _ := filepath.Glob(filepath.Join(clipsDir(), "~export-*.mp4")); len(old) > 0 {
		for _, o := range old {
			os.Remove(o)
		}
	}
	if cfg().StartWithWindows {
		setAutostart(true) // keeps the path right if the folder moved
	}
	if err := startServer(); err != nil {
		showError("Freedom Clips couldn't start: " + err.Error())
		return
	}
	updInit()
	if !engineFind() {
		go engineFetch()
	}
	go updLoop()
	logf("Freedom Clips %s started", versionName())
	go func() {
		for {
			windows.WaitForSingleObject(showEvent, windows.INFINITE)
			openWindow()
		}
	}()
	go watchGames()
	go trayTicker()
	if !(len(os.Args) > 1 && os.Args[1] == "--tray") && os.Getenv("FREEDOMCLIPS_TEST") == "" {
		go openWindow()
	}
	messageLoop()
}

// ---------- the app window (its own small process, so closing it frees everything) ----------

var (
	winMu   sync.Mutex
	winProc *exec.Cmd
)

func openWindow() {
	winMu.Lock()
	defer winMu.Unlock()
	if winProc != nil {
		for _, w := range allWindows() {
			if w.pid == uint32(winProc.Process.Pid) {
				pShowWindow.Call(w.hwnd, 9)
				pSetForeground.Call(w.hwnd)
			}
		}
		return
	}
	exe, _ := os.Executable()
	c := exec.Command(exe, "--window", baseURL)
	if c.Start() != nil {
		return
	}
	jobAdd(c.Process)
	winProc = c
	go func() {
		c.Wait()
		winMu.Lock()
		winProc = nil
		winMu.Unlock()
	}()
}

func runWindow(url string) {
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		return
	}
	w := webview.NewWithOptions(webview.WebViewOptions{AutoFocus: true, DataPath: filepath.Join(dataDir, "webview"),
		WindowOptions: webview.WindowOptions{Title: appName, Width: 1240, Height: 820, IconId: 1, Center: true}})
	if w == nil { // no WebView2 runtime: use the browser
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		return
	}
	defer w.Destroy()
	w.SetSize(900, 620, webview.HintMin)
	dressWindow(uintptr(w.Window()))
	w.Navigate(url)
	w.Run()
}

// ---------- actions ----------

func manualStart(session bool) error {
	return rec.Start(false, "", 0, session)
}

func manualStop() {
	manualStopped.Store(rec.pidNow())
	rec.Stop()
}

func doClip() { saveClip(cfg().ClipSeconds) }
func doLong() { saveClip(cfg().LongSeconds) }

func saveClip(secs int) {
	p, err := rec.SaveClip(float64(secs))
	if err != nil {
		notify(err.Error(), false)
		return
	}
	got := int(readMeta(p).Duration + 0.5)
	text := fmt.Sprintf("Clip saved, last %d seconds", min(secs, max(1, got)))
	if cfg().AutoCopy && copyFile(p) == nil {
		text += " (copied)"
	}
	notify(text, true)
}

func doMute() {
	on := !micMuted.Load()
	micMuted.Store(on)
	if on {
		notify("Mic muted in recordings", false)
	} else {
		notify("Mic is on", false)
	}
}
func doMark() {
	if err := rec.Bookmark(); err != nil {
		notify(err.Error(), false)
		return
	}
	noteMu.Lock()
	bannerMark = true
	noteMu.Unlock()
	notify("Bookmark added", true)
}
func doRec() {
	if rec.State().Session {
		rec.EndSession()
		return
	}
	if err := manualStart(true); err != nil {
		notify(err.Error(), false)
		return
	}
	notify("Recording session", false)
}

func quitApp() {
	rec.Stop()
	for i := 0; i < 200 && rec.State().Finishing; i++ { // let the session file finish
		time.Sleep(100 * time.Millisecond)
	}
	pPostMessage.Call(hidden, wmQuitApp, 0, 0)
	time.Sleep(3 * time.Second) // normally gone by now
	os.Exit(0)
}

type Notice struct {
	Seq  int    `json:"seq"`
	Text string `json:"text"`
}

func lastNotice() Notice { noteMu.Lock(); defer noteMu.Unlock(); return Notice{noteSeq, noteText} }

func notify(text string, chime bool) {
	noteMu.Lock()
	noteText = text
	noteSeq++
	mark := bannerMark
	bannerMark = false
	noteMu.Unlock()
	if chime && cfg().Sound {
		s := wavSaved
		if mark {
			s = wavMark
		}
		pPlaySound.Call(uintptr(unsafe.Pointer(&s[0])), 0, 0x4|0x1|0x2) // from memory, don't wait
	}
	if hidden != 0 && cfg().Overlay {
		pPostMessage.Call(hidden, wmBanner, 0, 0)
	}
}

// ---------- hotkeys ----------

func parseHotkey(s string) (mods, vk uint32, ok bool) {
	parts := strings.Split(s, "+")
	for i, k := range parts {
		k = strings.TrimSpace(k)
		if i < len(parts)-1 {
			m := map[string]uint32{"Alt": 1, "Ctrl": 2, "Shift": 4, "Win": 8}[k]
			if m == 0 {
				return 0, 0, false
			}
			mods |= m
			continue
		}
		var n uint32
		if len(k) == 1 && (k[0] >= 'A' && k[0] <= 'Z' || k[0] >= '0' && k[0] <= '9') {
			return mods, uint32(k[0]), true
		}
		if _, err := fmt.Sscanf(k, "Num%d", &n); err == nil && n <= 9 {
			return mods, 0x60 + n, true
		}
		if _, err := fmt.Sscanf(k, "F%d", &n); err == nil && n >= 1 && n <= 24 {
			return mods, 0x6F + n, true
		}
		vk = map[string]uint32{"Insert": 0x2D, "Delete": 0x2E, "Home": 0x24, "End": 0x23, "PageUp": 0x21, "PageDown": 0x22, "Pause": 0x13, "ScrollLock": 0x91,
			"Up": 0x26, "Down": 0x28, "Left": 0x25, "Right": 0x27, "Backquote": 0xC0, "Minus": 0xBD, "Equal": 0xBB, "NumAdd": 0x6B, "NumSubtract": 0x6D, "NumMultiply": 0x6A, "NumDivide": 0x6F, "NumDecimal": 0x6E}[k]
		return mods, vk, vk != 0
	}
	return
}

func hotkeyErrors() []string { hkMu.Lock(); defer hkMu.Unlock(); return hkErr }
func rebindHotkeys()         { pPostMessage.Call(hidden, wmRebind, 0, 0) }

func bindHotkeys() {
	c := cfg()
	errs := []string{}
	for i, k := range []string{c.HotClip, c.HotRec, c.HotMark, c.HotLong, c.HotMute} {
		pUnregisterHotKey.Call(hidden, uintptr(i+1))
		if k == "" {
			continue
		}
		mods, vk, ok := parseHotkey(k)
		if ok {
			r, _, _ := pRegisterHotKey.Call(hidden, uintptr(i+1), uintptr(mods|0x4000), uintptr(vk))
			ok = r != 0
		}
		if !ok {
			errs = append(errs, k+" is taken by another program. Pick a different key.")
		}
	}
	hkMu.Lock()
	hkErr = errs
	hkMu.Unlock()
}

// ---------- tray, overlay and message loop ----------

const (
	wmTray    = 0x8001
	wmBanner  = 0x8002
	wmRebind  = 0x8003
	wmQuitApp = 0x8004
	wmTrayUpd = 0x8005
)

type notifyIconData struct {
	size             uint32
	hwnd             uintptr
	id, flags, msg   uint32
	icon             uintptr
	tip              [128]uint16
	state, stateMask uint32
	info             [256]uint16
	version          uint32
	infoTitle        [64]uint16
	infoFlags        uint32
	guid             windows.GUID
	balloon          uintptr
}

var (
	icons       [2]uintptr
	trayOn      bool
	overlay     uintptr
	font        uintptr
	taskbarMade uintptr
)

func trayUpdate(op uintptr) {
	st := rec.State()
	d := notifyIconData{hwnd: hidden, id: 1, flags: 7, msg: wmTray, icon: icons[0]}
	d.size = uint32(unsafe.Sizeof(d))
	tip := "Freedom Clips: waiting for a game"
	if st.On {
		d.icon = icons[1]
		tip = "Freedom Clips: clips ready"
		if st.Session {
			tip = "Freedom Clips: recording session"
		}
		if st.Game != "" {
			tip += " (" + st.Game + ")"
		}
	}
	t := windows.StringToUTF16(tip)
	copy(d.tip[:127], t)
	pNotifyIcon.Call(op, uintptr(unsafe.Pointer(&d)))
}

func trayTicker() {
	last := ""
	for {
		st := rec.State()
		if k := fmt.Sprint(st.On, st.Session, st.Game); k != last && hidden != 0 {
			last = k
			pPostMessage.Call(hidden, wmTrayUpd, 0, 0)
		}
		time.Sleep(time.Second)
	}
}

func trayMenu() {
	m, _, _ := pCreatePopupMenu.Call()
	add := func(id uintptr, s string) {
		if s == "" {
			pAppendMenu.Call(m, 0x800, 0, 0)
		} else {
			pAppendMenu.Call(m, 0, id, pu(s))
		}
	}
	c, st := cfg(), rec.State()
	add(1, "Open Freedom Clips")
	add(0, "")
	if st.On {
		add(2, "Save clip\t"+c.HotClip)
	}
	if st.Session {
		add(3, "Stop session\t"+c.HotRec)
	} else {
		add(3, "Record session\t"+c.HotRec)
	}
	if st.On {
		add(4, "Stop everything")
	} else {
		add(5, "Turn on clips for the desktop")
	}
	if micMuted.Load() {
		add(6, "Turn mic on\t"+c.HotMute)
	} else {
		add(6, "Mute mic\t"+c.HotMute)
	}
	add(0, "")
	add(9, "Quit Freedom Clips")
	var pt struct{ x, y int32 }
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForeground.Call(hidden)
	r, _, _ := pTrackPopupMenu.Call(m, 0x100|0x80, uintptr(pt.x), uintptr(pt.y), 0, hidden, 0)
	pDestroyMenu.Call(m)
	switch r {
	case 1:
		go openWindow()
	case 2:
		go doClip()
	case 3:
		go doRec()
	case 4:
		go manualStop()
	case 5:
		go func() {
			if err := manualStart(false); err != nil {
				notify(err.Error(), false)
			}
			rec.mu.Lock()
			rec.keepBuffer = true
			rec.mu.Unlock()
		}()
	case 6:
		go doMute()
	case 9:
		go quitApp()
	}
}

func hiddenProc(h, msg, wp, lp uintptr) uintptr {
	switch msg {
	case 0x312: // WM_HOTKEY
		switch wp {
		case 1:
			go doClip()
		case 2:
			go doRec()
		case 3:
			go doMark()
		case 4:
			go doLong()
		case 5:
			go doMute()
		}
		return 0
	case wmTray:
		switch lp & 0xFFFF {
		case 0x202, 0x203:
			go openWindow()
		case 0x205:
			trayMenu()
		}
		return 0
	case wmTrayUpd:
		trayUpdate(1)
		return 0
	case wmRebind:
		bindHotkeys()
		return 0
	case wmBanner:
		showBanner()
		return 0
	case wmQuitApp:
		trayUpdate(2)
		os.Exit(0)
	case 0x16: // Windows is shutting down: close the session file cleanly
		if wp != 0 {
			rec.Stop()
			for i := 0; i < 40 && rec.State().Finishing; i++ {
				time.Sleep(100 * time.Millisecond)
			}
		}
		return 0
	}
	if msg == taskbarMade && msg != 0 {
		trayUpdate(0) // Explorer restarted
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, msg, wp, lp)
	return r
}

func showBanner() {
	w, _, _ := pGetSystemMetrics.Call(0)
	hgt, _, _ := pGetSystemMetrics.Call(1)
	s := max(1.0, float64(hgt)/1080)
	bw, bh := uintptr(360*s), uintptr(56*s)
	if font == 0 {
		font, _, _ = pCreateFont.Call(uintptr(int32(-19*s)), 0, 0, 0, 600, 0, 0, 0, 1, 0, 0, 5, 0, pu("Segoe UI"))
	}
	pSetWindowPos.Call(overlay, ^uintptr(0), w-bw-uintptr(24*s), uintptr(24*s), bw, bh, 0x10|0x40)
	pInvalidateRect.Call(overlay, 0, 1)
	pSetTimer.Call(overlay, 1, 2600, 0)
}

func overlayProc(h, msg, wp, lp uintptr) uintptr {
	switch msg {
	case 0x113:
		pKillTimer.Call(h, 1)
		pShowWindow.Call(h, 0)
		return 0
	case 0xF:
		var ps [72]byte
		dc, _, _ := pBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps[0])))
		var rc rect
		pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc)))
		rc = rect{0, 0, rc.R - rc.L, rc.B - rc.T}
		pFillRect.Call(dc, uintptr(unsafe.Pointer(&rc)), brushBG)
		bar := rect{0, 0, rc.B / 9, rc.B}
		pFillRect.Call(dc, uintptr(unsafe.Pointer(&bar)), brushBar)
		pSelectObject.Call(dc, font)
		pSetTextColor.Call(dc, 0xDEE6E9)
		pSetBkMode.Call(dc, 1)
		rc.L, rc.R = rc.B*2/5, rc.R-rc.B/5
		pDrawText.Call(dc, pu(lastNotice().Text), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), 0x4|0x20|0x8000)
		pEndPaint.Call(h, uintptr(unsafe.Pointer(&ps[0])))
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, msg, wp, lp)
	return r
}

var brushBG, brushBar uintptr

func messageLoop() {
	var inst windows.Handle
	windows.GetModuleHandleEx(0, nil, &inst)
	type wndClass struct {
		size, style         uint32
		proc                uintptr
		clsExtra, wndExtra  int32
		inst, icon, cur, bg uintptr
		menu, name          *uint16
		iconSm              uintptr
	}
	mk := func(name string, proc any) *uint16 {
		n := u16(name)
		wc := wndClass{proc: syscall.NewCallback(proc), inst: uintptr(inst), name: n}
		wc.size = uint32(unsafe.Sizeof(wc))
		pRegisterClass.Call(uintptr(unsafe.Pointer(&wc)))
		return n
	}
	cx, _, _ := pGetSystemMetrics.Call(49)
	for i := range icons {
		icons[i], _, _ = pLoadImage.Call(uintptr(inst), uintptr(i+1), 1, cx, cx, 0)
	}
	brushBG, _, _ = pCreateSolidBrush.Call(0x2B241F)
	brushBar, _, _ = pCreateSolidBrush.Call(0x4F5AFF)
	hc := mk("FreedomClipsHidden", hiddenProc)
	oc := mk("FreedomClipsBanner", overlayProc)
	taskbarMade, _, _ = pRegisterWindowMsg.Call(pu("TaskbarCreated"))
	hidden, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(hc)), pu("Freedom Clips background"), 0, 0, 0, 0, 0, 0, 0, uintptr(inst), 0)
	overlay, _, _ = pCreateWindowEx.Call(0x8|0x20|0x80|0x80000|0x08000000, uintptr(unsafe.Pointer(oc)), 0, 0x80000000, 0, 0, 10, 10, 0, 0, uintptr(inst), 0)
	pSetLayered.Call(overlay, 0, 238, 2)
	pSetAffinity.Call(overlay, 0x11) // keeps the banner out of recordings
	trayUpdate(0)
	bindHotkeys()
	var m [64]byte
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m[0])), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m[0])))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m[0])))
	}
}

// dressWindow colours the title bar to match the theme and remembers where the window was.
func dressWindow(h uintptr) {
	loadConfig()
	dark := uint32(1)
	var r, g, b uint32
	fmt.Sscanf(cfg().Look.background(), "#%02x%02x%02x", &r, &g, &b)
	col := b<<16 | g<<8 | r
	if r*3+g*6+b > 1400 { // a light theme gets dark title bar text
		dark = 0
	}
	if pDwmSet.Find() == nil {
		pDwmSet.Call(h, 20, p(&dark), 4)
		pDwmSet.Call(h, 35, p(&col), 4)
	}
	type placement struct {
		Len, Flags, Show uint32
		Pts              [4]int32
		Rect             rect
	}
	file := filepath.Join(dataDir, "window.json")
	var pl placement
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &pl) == nil && pl.Rect.R-pl.Rect.L > 400 && pl.Rect.B-pl.Rect.T > 300 {
		r := pl.Rect
		if m, _, _ := pMonitorFromRect.Call(uintptr(unsafe.Pointer(&r)), 0); m != 0 { // that display is still there
			pl.Len = uint32(unsafe.Sizeof(pl))
			if pl.Show == 2 {
				pl.Show = 1
			}
			pSetPlacement.Call(h, uintptr(unsafe.Pointer(&pl)))
		}
	}
	go func() {
		var last placement
		for {
			time.Sleep(time.Second)
			var n placement
			n.Len = uint32(unsafe.Sizeof(n))
			if r, _, _ := pGetPlacement.Call(h, uintptr(unsafe.Pointer(&n))); r != 0 && n != last && n.Rect.R > n.Rect.L {
				last = n
				writeJSON(file, n)
			}
		}
	}()
}

// retireOld closes ClipRig (this app's old name) properly if it's still running, and stops it starting with Windows.
func retireOld() {
	if k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE); err == nil {
		k.DeleteValue("ClipRig")
		k.Close()
	}
	h, _, _ := pFindWindow.Call(pu("ClipRigHidden"), 0)
	if h == 0 {
		return
	}
	var out uintptr
	pSendTimeout.Call(h, 0x16, 1, 0, 0, 15000, uintptr(unsafe.Pointer(&out))) // finish any recording
	pPostMessage.Call(h, wmQuitApp, 0, 0)
	for i := 0; i < 25; i++ {
		time.Sleep(200 * time.Millisecond)
		if h, _, _ = pFindWindow.Call(pu("ClipRigHidden"), 0); h == 0 {
			return
		}
	}
}
