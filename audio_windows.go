package main

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32               = windows.NewLazySystemDLL("ole32.dll")
	pCoInitializeEx     = ole32.NewProc("CoInitializeEx")
	pCoUninitialize     = ole32.NewProc("CoUninitialize")
	pCoCreateInstance   = ole32.NewProc("CoCreateInstance")
	pCoTaskMemFree      = ole32.NewProc("CoTaskMemFree")
	pPropVariantClear   = ole32.NewProc("PropVariantClear")
	mmdevapi            = windows.NewLazySystemDLL("mmdevapi.dll")
	pActivateAudioAsync = mmdevapi.NewProc("ActivateAudioInterfaceAsync")

	clsidMMDeviceEnumerator = guid("{BCDE0395-E52F-467C-8E3D-C4579291692E}")
	iidIMMDeviceEnumerator  = guid("{A95664D2-9614-4F35-A746-DE8DB63617E6}")
	iidIAudioClient         = guid("{1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}")
	iidIAudioCaptureClient  = guid("{C8ADBD64-E71E-48A0-A4DE-185C395CD317}")
	iidIUnknown             = guid("{00000000-0000-0000-C000-000000000046}")
	iidIAgileObject         = guid("{94EA2B94-E9CC-49E0-C0FF-EE64CA8F5B90}")
	iidActivateHandler      = guid("{41D949AB-9862-444A-80F6-C261334DA5EB}")
)

func guid(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

// com is a raw COM interface pointer.
type com struct{ vtbl *[64]uintptr }

func (c *com) call(i int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(c.vtbl[i], append([]uintptr{uintptr(unsafe.Pointer(c))}, args...)...)
	if int32(r) < 0 {
		return hresult(uint32(r))
	}
	return nil
}
func (c *com) release() {
	if c != nil {
		syscall.SyscallN(c.vtbl[2], uintptr(unsafe.Pointer(c)))
	}
}

type hresult uint32

func (h hresult) Error() string { return fmt.Sprintf("0x%08X", uint32(h)) }

func p[T any](v *T) uintptr { return uintptr(unsafe.Pointer(v)) }

type waveFormat struct {
	Tag, Channels    uint16
	Rate, BytesPerS  uint32
	BlockAlign, Bits uint16
	Extra            uint16
}

var floatStereo = waveFormat{3, 2, rate, rate * 8, 8, 32, 0}

func comInit() func() {
	runtime.LockOSThread()
	pCoInitializeEx.Call(0, 0)
	return func() { pCoUninitialize.Call(); runtime.UnlockOSThread() }
}

func newEnumerator() (*com, error) {
	var e *com
	r, _, _ := pCoCreateInstance.Call(p(&clsidMMDeviceEnumerator), 0, 23, p(&iidIMMDeviceEnumerator), p(&e))
	if int32(r) < 0 || e == nil {
		return nil, hresult(uint32(r))
	}
	return e, nil
}

func deviceID(d *com) string {
	var s *uint16
	if d.call(5, p(&s)) != nil || s == nil {
		return ""
	}
	defer pCoTaskMemFree.Call(uintptr(unsafe.Pointer(s)))
	return windows.UTF16PtrToString(s)
}

type AudioDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func listMics() []AudioDevice {
	out := []AudioDevice{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer comInit()()
		e, err := newEnumerator()
		if err != nil {
			return
		}
		defer e.release()
		var col *com
		if e.call(3, 1, 1, p(&col)) != nil {
			return
		}
		defer col.release()
		var n uint32
		col.call(3, p(&n))
		for i := uint32(0); i < n; i++ {
			var d *com
			if col.call(4, uintptr(i), p(&d)) != nil {
				continue
			}
			name := "Microphone"
			var ps *com
			if d.call(4, 0, p(&ps)) == nil {
				key := struct {
					g   windows.GUID
					pid uint32
				}{guid("{A45C254E-DF1C-4EFD-8020-67D146A850E0}"), 14}
				var pv struct {
					vt  uint16
					_   [6]byte
					ptr *uint16
					_   uint64
				}
				if ps.call(5, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&pv))) == nil && pv.vt == 31 && pv.ptr != nil {
					name = windows.UTF16PtrToString(pv.ptr)
				}
				pPropVariantClear.Call(uintptr(unsafe.Pointer(&pv)))
				ps.release()
			}
			out = append(out, AudioDevice{deviceID(d), name})
			d.release()
		}
	}()
	<-done
	return out
}

// ---- per-app capture (Windows 10 2004 and later) ----

type activateHandler struct {
	vtbl *[4]uintptr
	done windows.Handle
}

var handlerVtbl = [4]uintptr{
	windows.NewCallback(func(this *activateHandler, iid *windows.GUID, out *uintptr) uintptr {
		if *iid == iidIUnknown || *iid == iidIAgileObject || *iid == iidActivateHandler {
			*out = uintptr(unsafe.Pointer(this))
			return 0
		}
		*out = 0
		return 0x80004002
	}),
	windows.NewCallback(func(this *activateHandler) uintptr { return 1 }),
	windows.NewCallback(func(this *activateHandler) uintptr { return 1 }),
	windows.NewCallback(func(this *activateHandler, op uintptr) uintptr { windows.SetEvent(this.done); return 0 }),
}

// handlers are kept referenced for the life of the process: Windows may still hold them.
var (
	keepMu sync.Mutex
	keep   []any
)

func activateProcessLoopback(pid uint32, exclude bool) (*com, error) {
	if pActivateAudioAsync.Find() != nil {
		return nil, errors.New("per-app audio is not available on this Windows version")
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	h := &activateHandler{&handlerVtbl, ev}
	params := &struct{ kind, pid, mode uint32 }{1, pid, 0}
	if exclude {
		params.mode = 1
	}
	pv := &struct {
		vt   uint16
		_    [6]byte
		size uint32
		_    uint32
		ptr  unsafe.Pointer
	}{vt: 65, size: 12, ptr: unsafe.Pointer(params)}
	keepMu.Lock()
	keep = append(keep, h, params, pv)
	keepMu.Unlock()
	path, _ := windows.UTF16PtrFromString(`VAD\Process_Loopback`)
	var op *com
	r, _, _ := pActivateAudioAsync.Call(uintptr(unsafe.Pointer(path)), p(&iidIAudioClient), uintptr(unsafe.Pointer(pv)), uintptr(unsafe.Pointer(h)), p(&op))
	if int32(r) < 0 || op == nil {
		return nil, hresult(uint32(r))
	}
	defer op.release()
	if s, _ := windows.WaitForSingleObject(ev, 4000); s != 0 {
		return nil, errors.New("per-app audio timed out")
	}
	var hr uint32
	var cl *com
	if err := op.call(3, p(&hr), p(&cl)); err != nil {
		return nil, err
	}
	if int32(hr) < 0 || cl == nil {
		return nil, hresult(hr)
	}
	return cl, nil
}

// ---- capture loops ----

type srcKind int

const (
	srcGame  srcKind = iota // only the game's sound
	srcOther                // everything except the game (or everything, with no game)
	srcMic
)

type AudioCapture struct {
	mix  *Mixer
	mu   sync.Mutex
	pid  uint32
	gen  int
	stop chan struct{}
	wg   sync.WaitGroup
	errs [3]string
	note string // noise removal problem, if any
	tap  func([]float32)
}

func startAudio(m *Mixer, pid uint32) *AudioCapture {
	a := &AudioCapture{mix: m, pid: pid, stop: make(chan struct{}), tap: reactor.push}
	for _, k := range []srcKind{srcGame, srcOther, srcMic} {
		a.wg.Add(1)
		go a.loop(k)
	}
	return a
}

func (a *AudioCapture) close() { close(a.stop); a.wg.Wait() }

func (a *AudioCapture) setGame(pid uint32) {
	a.mu.Lock()
	if a.pid != pid {
		a.pid = pid
		a.gen++
	}
	a.mu.Unlock()
}

func (a *AudioCapture) setErr(k srcKind, s string) {
	a.mu.Lock()
	if a.errs[k] != s && s != "" {
		logf("audio %d: %s", k, s)
	}
	a.errs[k] = s
	a.mu.Unlock()
}
func (a *AudioCapture) errors() [3]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.errs
	if e[srcMic] == "" {
		e[srcMic] = a.note
	}
	return e
}

func (a *AudioCapture) loop(k srcKind) {
	defer a.wg.Done()
	defer comInit()()
	for {
		wait := time.Second
		if err := a.session(k); err != nil {
			msg := err.Error()
			if h, raw := err.(hresult); raw {
				msg = "Sound capture was interrupted (" + h.Error() + "). Retrying."
			}
			a.setErr(k, msg)
		} else {
			wait = 20 * time.Millisecond
		}
		select {
		case <-a.stop:
			return
		case <-time.After(wait):
		}
	}
}

func (a *AudioCapture) session(k srcKind) error {
	a.mu.Lock()
	pid, gen := a.pid, a.gen
	a.mu.Unlock()
	c0 := cfg()
	// changed reports whether this stream should be reopened with new settings.
	changed := func() bool {
		a.mu.Lock()
		g := a.gen
		a.mu.Unlock()
		c := cfg()
		return g != gen || (k == srcMic && (c.MicOn != c0.MicOn || c.MicID != c0.MicID))
	}
	idle := func() error {
		a.setErr(k, "")
		for !changed() {
			select {
			case <-a.stop:
				return nil
			case <-time.After(200 * time.Millisecond):
			}
		}
		return nil
	}
	if (k == srcGame && pid == 0) || (k == srcMic && !c0.MicOn) {
		return idle()
	}
	const loopback, event, autoConvert, srcQuality = 0x20000, 0x40000, 0x80000000, 0x08000000
	var cl *com
	var err error
	flags := uintptr(autoConvert | srcQuality)
	useEvent := false
	defID := ""
	var enum *com
	if enum, err = newEnumerator(); err != nil {
		return err
	}
	defer enum.release()
	flow := uintptr(0)
	if k == srcMic {
		flow = 1
	}
	defaultDev := func() (*com, string) {
		var d *com
		if enum.call(4, flow, 0, p(&d)) != nil {
			return nil, ""
		}
		return d, deviceID(d)
	}
	if k != srcMic && pid != 0 {
		cl, err = activateProcessLoopback(pid, k == srcOther)
		if err != nil {
			if k == srcGame {
				a.setErr(k, "Game-only audio unavailable ("+err.Error()+"). Game sound is on the PC track instead.")
				for !changed() {
					select {
					case <-a.stop:
						return nil
					case <-time.After(200 * time.Millisecond):
					}
				}
				return nil
			}
			cl = nil // fall back to everything
		} else {
			flags = loopback | event | autoConvert | srcQuality
			useEvent = true
		}
	}
	if cl == nil {
		var dev *com
		if k == srcMic && c0.MicID != "" {
			id, _ := windows.UTF16PtrFromString(c0.MicID)
			enum.call(5, uintptr(unsafe.Pointer(id)), p(&dev))
		}
		if dev == nil {
			dev, defID = defaultDev()
		}
		if dev == nil {
			if k == srcMic {
				return errors.New("No microphone found.")
			}
			return errors.New("No sound output device found.")
		}
		err = dev.call(3, p(&iidIAudioClient), 23, 0, p(&cl))
		dev.release()
		if err != nil {
			if err == hresult(0x80070005) && k == srcMic {
				return errors.New("Windows is blocking the microphone. Allow it in Settings > Privacy > Microphone.")
			}
			return fmt.Errorf("Couldn't open the sound device (%w).", err)
		}
		if k != srcMic {
			flags |= loopback
		}
	}
	defer cl.release()
	if err = cl.call(3, 0, flags, 2000000, 0, uintptr(unsafe.Pointer(&floatStereo)), 0); err != nil {
		if err == hresult(0x80070005) && k == srcMic {
			return errors.New("Windows is blocking the microphone. Allow it in Settings > Privacy > Microphone.")
		}
		return fmt.Errorf("Couldn't start sound capture (%w).", err)
	}
	var ev windows.Handle
	if useEvent {
		if ev, err = windows.CreateEvent(nil, 0, 0, nil); err != nil {
			return err
		}
		defer windows.CloseHandle(ev)
		if err = cl.call(13, uintptr(ev)); err != nil {
			return err
		}
	}
	var cc *com
	if err = cl.call(14, p(&iidIAudioCaptureClient), p(&cc)); err != nil {
		return err
	}
	defer cc.release()
	if err = cl.call(10); err != nil {
		return err
	}
	defer cl.call(11)
	a.setErr(k, "")
	dst := []*ring{&a.mix.game, &a.mix.other, &a.mix.mic}[k]
	push := dst.push
	if k == srcMic {
		chain := &micChain{tap: a.tap, fail: func(s string) { a.mu.Lock(); a.note = s; a.mu.Unlock(); logf("%s", s) }}
		defer chain.close()
		push = func(s []float32) { chain.feed(s, dst.push) }
	}
	lastCheck := time.Now()
	silence := make([]float32, 0)
	for {
		select {
		case <-a.stop:
			return nil
		default:
		}
		if useEvent {
			windows.WaitForSingleObject(ev, 50)
		} else {
			time.Sleep(8 * time.Millisecond)
		}
		for {
			var data *float32
			var n, fl uint32
			r := cc.call(3, p(&data), p(&n), p(&fl), 0, 0)
			if r != nil {
				return r // device unplugged or changed: reopen
			}
			if n == 0 {
				break
			}
			if fl&2 != 0 || data == nil {
				if len(silence) < int(n)*2 {
					silence = make([]float32, n*2)
				}
				push(silence[:n*2])
			} else {
				push(unsafe.Slice(data, n*2))
			}
			cc.call(4, uintptr(n))
		}
		if time.Since(lastCheck) > 1500*time.Millisecond {
			lastCheck = time.Now()
			if changed() {
				return nil
			}
			if defID != "" {
				d, id := defaultDev()
				d.release()
				if id != "" && id != defID {
					return nil // default device switched
				}
			}
		}
	}
}
