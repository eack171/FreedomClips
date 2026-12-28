package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	winmm    = windows.NewLazySystemDLL("winmm.dll")
	dxgi     = windows.NewLazySystemDLL("dxgi.dll")

	pGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	pGetWindowThreadPid  = user32.NewProc("GetWindowThreadProcessId")
	pGetWindowRect       = user32.NewProc("GetWindowRect")
	pGetWindowText       = user32.NewProc("GetWindowTextW")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pEnumWindows         = user32.NewProc("EnumWindows")
	pGetWindow           = user32.NewProc("GetWindow")
	pMonitorFromWindow   = user32.NewProc("MonitorFromWindow")
	pGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	pFindWindow          = user32.NewProc("FindWindowW")
	pSetForeground       = user32.NewProc("SetForegroundWindow")
	pShowWindow          = user32.NewProc("ShowWindow")
	pMessageBox          = user32.NewProc("MessageBoxW")
	pLoadImage           = user32.NewProc("LoadImageW")
	pRegisterHotKey      = user32.NewProc("RegisterHotKey")
	pUnregisterHotKey    = user32.NewProc("UnregisterHotKey")
	pPostMessage         = user32.NewProc("PostMessageW")
	pDefWindowProc       = user32.NewProc("DefWindowProcW")
	pRegisterClass       = user32.NewProc("RegisterClassExW")
	pCreateWindowEx      = user32.NewProc("CreateWindowExW")
	pGetMessage          = user32.NewProc("GetMessageW")
	pDispatchMessage     = user32.NewProc("DispatchMessageW")
	pTranslateMessage    = user32.NewProc("TranslateMessage")
	pSetTimer            = user32.NewProc("SetTimer")
	pKillTimer           = user32.NewProc("KillTimer")
	pInvalidateRect      = user32.NewProc("InvalidateRect")
	pBeginPaint          = user32.NewProc("BeginPaint")
	pEndPaint            = user32.NewProc("EndPaint")
	pFillRect            = user32.NewProc("FillRect")
	pDrawText            = user32.NewProc("DrawTextW")
	pSetLayered          = user32.NewProc("SetLayeredWindowAttributes")
	pSetAffinity         = user32.NewProc("SetWindowDisplayAffinity")
	pSetWindowPos        = user32.NewProc("SetWindowPos")
	pSetDpiCtx           = user32.NewProc("SetProcessDpiAwarenessContext")
	pCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	pAppendMenu          = user32.NewProc("AppendMenuW")
	pTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	pDestroyMenu         = user32.NewProc("DestroyMenu")
	pGetCursorPos        = user32.NewProc("GetCursorPos")
	pRegisterWindowMsg   = user32.NewProc("RegisterWindowMessageW")
	pOpenClipboard       = user32.NewProc("OpenClipboard")
	pEmptyClipboard      = user32.NewProc("EmptyClipboard")
	pSetClipboardData    = user32.NewProc("SetClipboardData")
	pCloseClipboard      = user32.NewProc("CloseClipboard")
	pGlobalAlloc         = kernel32.NewProc("GlobalAlloc")
	pGlobalLock          = kernel32.NewProc("GlobalLock")
	pGlobalUnlock        = kernel32.NewProc("GlobalUnlock")
	pRtlMoveMemory       = kernel32.NewProc("RtlMoveMemory")
	pNotifyIcon          = shell32.NewProc("Shell_NotifyIconW")
	pFileOperation       = shell32.NewProc("SHFileOperationW")
	pBrowseForFolder     = shell32.NewProc("SHBrowseForFolderW")
	pPathFromIDList      = shell32.NewProc("SHGetPathFromIDListW")
	pCreateSolidBrush    = gdi32.NewProc("CreateSolidBrush")
	pCreateFont          = gdi32.NewProc("CreateFontW")
	pSelectObject        = gdi32.NewProc("SelectObject")
	pSetTextColor        = gdi32.NewProc("SetTextColor")
	pSetBkMode           = gdi32.NewProc("SetBkMode")
	pPlaySound           = winmm.NewProc("PlaySoundW")
	pSendTimeout         = user32.NewProc("SendMessageTimeoutW")
	pMonitorFromRect     = user32.NewProc("MonitorFromRect")
	pGetPlacement        = user32.NewProc("GetWindowPlacement")
	pSetPlacement        = user32.NewProc("SetWindowPlacement")
	pDwmSet              = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
	pCreateDXGIFactory1  = dxgi.NewProc("CreateDXGIFactory1")
)

func u16(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
	return p
}
func pu(s string) uintptr { return uintptr(unsafe.Pointer(u16(s))) }

type rect struct{ L, T, R, B int32 }

// ---------- processes ----------

var ffPath string

func ffCmd(args ...string) *exec.Cmd {
	c := exec.Command(ffPath, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return c
}

var job windows.Handle

func jobInit() {
	j, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	job = j
}

// jobAdd makes sure a helper process can't outlive the app.
func jobAdd(pr *os.Process) {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pr.Pid))
	if err == nil {
		if job != 0 {
			windows.AssignProcessToJobObject(job, h)
		}
		windows.CloseHandle(h)
	}
}

func createPipe(name string) (*os.File, error) {
	// first-instance + local-only: no other program or machine can stand in for this pipe
	h, err := windows.CreateNamedPipe(u16(name), windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 1<<18, 0, 0, nil)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), name), nil
}

func connectPipe(f *os.File, exited <-chan struct{}) error {
	done := make(chan struct{})
	defer close(done)
	name := f.Name()
	go func() { // if ffmpeg dies before opening the pipe, unblock the wait by opening it ourselves
		select {
		case <-exited:
			if h, err := windows.CreateFile(u16(name), windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0); err == nil {
				windows.CloseHandle(h)
			}
		case <-done:
		}
	}()
	err := windows.ConnectNamedPipe(windows.Handle(f.Fd()), nil)
	if err != nil && err != windows.ERROR_PIPE_CONNECTED {
		return err
	}
	select {
	case <-exited:
		return io.EOF
	default:
		return nil
	}
}

// ---------- files ----------

func freeSpace(dir string) uint64 {
	var free uint64
	for d := dir; ; d = filepath.Dir(d) {
		if windows.GetDiskFreeSpaceEx(u16(d), &free, nil, nil) == nil {
			return free
		}
		if d == filepath.Dir(d) {
			return 0
		}
	}
}

func hideFile(p string) {
	if a, err := windows.GetFileAttributes(u16(p)); err == nil && a&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		windows.SetFileAttributes(u16(p), a|windows.FILE_ATTRIBUTE_HIDDEN)
	}
}

// openShared lets a playing file still be renamed or deleted.
func openShared(p string) (*os.File, error) {
	h, err := windows.CreateFile(u16(p), windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), p), nil
}

func recycle(path string) error {
	from, _ := windows.UTF16FromString(path)
	from = append(from, 0)
	op := struct {
		hwnd     uintptr
		fn       uint32
		from, to *uint16
		flags    uint16
		aborted  int32
		maps     uintptr
		title    *uint16
	}{fn: 3, from: &from[0], flags: 0x40 | 0x10 | 0x4 | 0x400} // undoable, no prompts
	r, _, _ := pFileOperation.Call(uintptr(unsafe.Pointer(&op)))
	if _, err := os.Stat(path); r != 0 || op.aborted != 0 || err == nil {
		return errors.New("Couldn't move it to the Recycle Bin. Is it open in another program?")
	}
	return nil
}

func reveal(p string) {
	c := exec.Command("explorer.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe /select,"` + p + `"`}
	c.Start()
}
func openPath(p string) { exec.Command("explorer.exe", p).Start() }

// copyFile puts the file itself on the clipboard, so Ctrl+V in Discord uploads it.
func copyFile(p string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w, _ := windows.UTF16FromString(p)
	w = append(w, 0)
	size := 20 + len(w)*2
	h, _, _ := pGlobalAlloc.Call(0x42, uintptr(size))
	if h == 0 {
		return errors.New("Clipboard is unavailable.")
	}
	b := make([]byte, size)
	b[0], b[16] = 20, 1
	copy(b[20:], unsafe.Slice((*byte)(unsafe.Pointer(&w[0])), len(w)*2))
	m, _, _ := pGlobalLock.Call(h)
	pRtlMoveMemory.Call(m, uintptr(unsafe.Pointer(&b[0])), uintptr(size))
	pGlobalUnlock.Call(h)
	for i := 0; i < 10; i++ {
		if r, _, _ := pOpenClipboard.Call(hidden); r != 0 {
			pEmptyClipboard.Call()
			r, _, _ = pSetClipboardData.Call(15, h)
			pCloseClipboard.Call()
			if r != 0 {
				return nil
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	return errors.New("Another program is using the clipboard. Try again.")
}

func pickFolder() string {
	defer comInit()()
	var name [260]uint16
	title := u16("Choose where recordings are saved")
	bi := struct {
		owner, root uintptr
		disp, title *uint16
		flags       uint32
		fn, param   uintptr
		image       int32
	}{disp: &name[0], title: title, flags: 0x41}
	bi.owner, _, _ = pGetForegroundWindow.Call()
	pCoUninitialize.Call()
	pCoInitializeEx.Call(0, 2) // folder picker needs an STA thread
	id, _, _ := pBrowseForFolder.Call(uintptr(unsafe.Pointer(&bi)))
	if id == 0 {
		return ""
	}
	defer pCoTaskMemFree.Call(id)
	var out [520]uint16
	pPathFromIDList.Call(id, uintptr(unsafe.Pointer(&out[0])))
	return windows.UTF16ToString(out[:])
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func setAutostart(on bool) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	if on {
		exe, _ := os.Executable()
		k.SetStringValue(appID, `"`+exe+`" --tray`)
	} else {
		k.DeleteValue(appID)
	}
}

// ---------- monitors ----------

type Monitor struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	W      int    `json:"w"`
	H      int    `json:"h"`
	handle uintptr
}

func listMonitors() []Monitor {
	out := []Monitor{}
	iid := guid("{770AAE78-F26F-4DBA-A829-253C83D1B387}")
	var f, ad *com
	if pCreateDXGIFactory1.Find() == nil {
		pCreateDXGIFactory1.Call(p(&iid), p(&f))
	}
	if f != nil {
		defer f.release()
		if f.call(12, 0, p(&ad)) == nil && ad != nil {
			defer ad.release()
			for i := 0; i < 16; i++ {
				var o *com
				if ad.call(7, uintptr(i), p(&o)) != nil || o == nil {
					break
				}
				var d struct {
					name     [32]uint16
					r        rect
					attached int32
					rot      uint32
					mon      uintptr
				}
				if o.call(7, uintptr(unsafe.Pointer(&d))) == nil && d.attached != 0 {
					out = append(out, Monitor{i, fmt.Sprintf("Display %d", len(out)+1), int(d.r.L), int(d.r.T), int(d.r.R - d.r.L), int(d.r.B - d.r.T), d.mon})
				}
				o.release()
			}
		}
	}
	if len(out) == 0 {
		w, _, _ := pGetSystemMetrics.Call(0)
		h, _, _ := pGetSystemMetrics.Call(1)
		out = append(out, Monitor{Name: "Main display", W: int(w), H: int(h)})
	}
	return out
}

func pickMonitor(want int, pid uint32) Monitor {
	ms := listMonitors()
	for _, m := range ms {
		if m.Index == want {
			return m
		}
	}
	if pid != 0 {
		if w := mainWindow(pid); w != 0 {
			h, _, _ := pMonitorFromWindow.Call(w, 2)
			for _, m := range ms {
				if m.handle == h {
					return m
				}
			}
		}
	}
	for _, m := range ms {
		if m.X == 0 && m.Y == 0 {
			return m
		}
	}
	return ms[0]
}

// ---------- windows and games ----------

type winInfo struct {
	hwnd  uintptr
	pid   uint32
	title string
}

var (
	enumMu  sync.Mutex
	enumOut []winInfo
	enumCB  = windows.NewCallback(func(h, _ uintptr) uintptr {
		if v, _, _ := pIsWindowVisible.Call(h); v == 0 {
			return 1
		}
		if o, _, _ := pGetWindow.Call(h, 4); o != 0 {
			return 1
		}
		if t := windowTitle(h); t != "" {
			enumOut = append(enumOut, winInfo{h, windowPid(h), t})
		}
		return 1
	})
)

func windowTitle(h uintptr) string {
	var b [256]uint16
	pGetWindowText.Call(h, uintptr(unsafe.Pointer(&b[0])), 256)
	return windows.UTF16ToString(b[:])
}
func windowPid(h uintptr) (pid uint32) { pGetWindowThreadPid.Call(h, p(&pid)); return }
func allWindows() []winInfo {
	enumMu.Lock()
	defer enumMu.Unlock()
	enumOut = nil
	pEnumWindows.Call(enumCB, 0)
	return enumOut
}
func mainWindow(pid uint32) uintptr {
	if h, _, _ := pGetForegroundWindow.Call(); h != 0 && windowPid(h) == pid {
		return h
	}
	for _, w := range allWindows() {
		if w.pid == pid {
			return w.hwnd
		}
	}
	return 0
}

func exePath(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	b := make([]uint16, 1024)
	n := uint32(len(b))
	if windows.QueryFullProcessImageName(h, 0, &b[0], &n) != nil {
		return ""
	}
	return windows.UTF16ToString(b[:n])
}

func alive(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == 259
}

type AppInfo struct {
	Path  string `json:"path"`
	Title string `json:"title"`
}

func runningApps() []AppInfo {
	out, seen := []AppInfo{}, map[string]bool{}
	win := strings.ToLower(os.Getenv("WINDIR"))
	for _, w := range allWindows() {
		e := exePath(w.pid)
		l := strings.ToLower(e)
		if e == "" || seen[l] || w.pid == uint32(os.Getpid()) || strings.HasPrefix(l, win+`\explorer`) || strings.HasPrefix(l, win+`\systemapps`) || w.title == appName {
			continue
		}
		seen[l] = true
		out = append(out, AppInfo{e, w.title})
	}
	return out
}

func showError(s string) { pMessageBox.Call(0, pu(s), pu(appName), 0x10) }
