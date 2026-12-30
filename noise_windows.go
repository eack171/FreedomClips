package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	nsFrame   = 480
	nsLatency = 1440 // samples the filter runs behind
)

var (
	nsOnce                             sync.Once
	nsErr                              error
	pnCreate, pnFree, pnLimit, pnFrame *syscall.Proc
)

func nsLoad() error {
	nsOnce.Do(func() {
		d, err := syscall.LoadDLL(filepath.Join(enginePos, "clipnoise.dll"))
		if err != nil {
			nsErr = errors.New("Noise removal is off because clipnoise.dll couldn't be loaded.")
			return
		}
		for n, p := range map[string]**syscall.Proc{"cn_create": &pnCreate, "cn_free": &pnFree, "cn_limit": &pnLimit, "cn_process": &pnFrame} {
			if *p, err = d.FindProc(n); err != nil {
				nsErr = errors.New("Noise removal is off because clipnoise.dll is damaged.")
			}
		}
	})
	return nsErr
}

// Denoiser is one AI voice filter (DeepFilterNet 3). Not safe for concurrent use.
type Denoiser struct {
	h     uintptr
	level string
}

func newDenoiser(level string) (*Denoiser, error) {
	if err := nsLoad(); err != nil {
		return nil, err
	}
	h, _, _ := pnCreate.Call()
	if h == 0 {
		return nil, errors.New("Noise removal couldn't start on this PC.")
	}
	d := &Denoiser{h: h}
	d.set(level)
	return d, nil
}

func (d *Denoiser) set(level string) {
	if level != d.level {
		d.level = level
		pnLimit.Call(d.h, map[string]uintptr{"low": 120, "medium": 240}[level]+map[bool]uintptr{true: 1000}[level != "low" && level != "medium"])
	}
}
func (d *Denoiser) frame(in, out *[nsFrame]float32) {
	if r, _, _ := pnFrame.Call(d.h, uintptr(unsafe.Pointer(in)), uintptr(unsafe.Pointer(out))); r != 0 {
		*out = *in
	}
}
func (d *Denoiser) close() {
	if d != nil && d.h != 0 {
		pnFree.Call(d.h)
		d.h = 0
	}
}

var micMuted atomic.Bool

// micChain turns raw mic sound into what gets recorded: one voice in both ears,
// background noise removed, volume evened out.
type micChain struct {
	buf   []float32
	ns    *Denoiser
	nsBad bool
	gain  float32
	fail  func(string)
	tap   func([]float32)
	useR  float32
	useL  float32
}

func (m *micChain) close() { m.ns.close(); m.ns = nil }

func (m *micChain) feed(st []float32, out func([]float32)) {
	for i := 0; i+1 < len(st); i += 2 { // many mics arrive on one side only: follow the live side
		l, r := st[i], st[i+1]
		m.useL = max(m.useL*0.99999, max(l, -l))
		m.useR = max(m.useR*0.99999, max(r, -r))
		v := (l + r) / 2
		if m.useR < m.useL*0.05 {
			v = l
		} else if m.useL < m.useR*0.05 {
			v = r
		}
		if v != v || v > 4 || v < -4 {
			v = 0
		}
		m.buf = append(m.buf, v)
	}
	for len(m.buf) >= nsFrame {
		var in, o [nsFrame]float32
		copy(in[:], m.buf)
		m.buf = append(m.buf[:0], m.buf[nsFrame:]...)
		if m.tap != nil {
			m.tap(in[:])
		}
		c := cfg()
		m.process(&in, &o, c.MicNoise, c.MicLevel)
		var s [nsFrame * 2]float32
		if !micMuted.Load() {
			for i, v := range o {
				s[i*2], s[i*2+1] = v, v
			}
		}
		out(s[:])
	}
}

func (m *micChain) process(in, o *[nsFrame]float32, level string, even bool) {
	if level == "off" {
		m.close()
		*o = *in
	} else {
		if m.ns == nil && !m.nsBad {
			d, err := newDenoiser(level)
			if err != nil {
				m.nsBad = true
				if m.fail != nil {
					m.fail(err.Error())
				}
			}
			m.ns = d
		}
		if m.ns != nil {
			m.ns.set(level)
			m.ns.frame(in, o)
		} else {
			*o = *in
		}
	}
	if !even {
		m.gain = 1
		return
	}
	if m.gain == 0 {
		m.gain = 1
	}
	var e float64
	for _, v := range o {
		e += float64(v * v)
	}
	g0 := m.gain
	if rms := float32(math.Sqrt(e / nsFrame)); rms > 0.004 { // only while someone is talking
		want := min(6, max(0.4, 0.13/rms))
		if want < m.gain {
			m.gain += (want - m.gain) * 0.15
		} else {
			m.gain += (want - m.gain) * 0.012
		}
	}
	for i := range o {
		o[i] *= g0 + (m.gain-g0)*float32(i)/nsFrame
	}
}

// ---------- mic test ----------

type micTest struct {
	mu      sync.Mutex
	running bool
	raw     []float32
	peak    float32
	err     string
	heard   []string
}

var mtest micTest

const micTestSecs = 5

func (t *micTest) start() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		return nil
	}
	t.running, t.raw, t.err = true, nil, ""
	go func() {
		done := make(chan struct{})
		var once sync.Once
		a := &AudioCapture{mix: &Mixer{}, stop: make(chan struct{})}
		a.tap = func(s []float32) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if len(t.raw) < micTestSecs*rate {
				t.raw = append(t.raw, s...)
				for _, v := range s {
					t.peak = max(t.peak, max(v, -v))
				}
			} else {
				once.Do(func() { close(done) })
			}
		}
		a.wg.Add(1)
		go a.loop(srcMic)
		select {
		case <-done:
		case <-time.After((micTestSecs + 4) * time.Second):
		}
		a.close()
		t.mu.Lock()
		raw := t.raw
		t.mu.Unlock()
		heard := caught(raw, cfg().ReactSens)
		t.mu.Lock()
		t.running, t.heard = false, heard
		if e := a.errors()[srcMic]; len(t.raw) < rate {
			t.err = "The microphone didn't send any sound."
			if e != "" {
				t.err = e
			}
			t.raw = nil
		}
		t.mu.Unlock()
	}()
	return nil
}

func (t *micTest) state() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	pk := t.peak
	t.peak = 0
	return map[string]any{"running": t.running, "progress": float64(len(t.raw)) / (micTestSecs * rate), "level": pk, "error": t.err, "ready": !t.running && len(t.raw) > 0, "heard": t.heard}
}

// wav replays the test recording through the filter at a chosen strength.
func (t *micTest) wav(level string) ([]byte, error) {
	t.mu.Lock()
	raw := t.raw
	busy := t.running
	t.mu.Unlock()
	if busy || len(raw) == 0 {
		return nil, errors.New("Record a test first.")
	}
	c := cfg()
	out, err := cleanSamples(raw, level, level != "raw" && c.MicLevel)
	if err != nil {
		return nil, err
	}
	g := float32(1)
	if level != "raw" {
		g = float32(c.MicGain)
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	n := uint32(len(out) * 2)
	for _, v := range []any{n + 36, []byte("WAVEfmt "), uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16), []byte("data"), n} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	for _, v := range out {
		binary.Write(&b, binary.LittleEndian, int16(softClip(v*g)*32767))
	}
	return b.Bytes(), nil
}

func cleanSamples(raw []float32, level string, even bool) ([]float32, error) {
	if level == "raw" {
		level = "off"
	}
	m := &micChain{}
	defer m.close()
	var fail error
	m.fail = func(s string) { fail = errors.New(s) }
	skip := 0
	if level != "off" {
		skip = nsLatency
	}
	in := append(append([]float32{}, raw...), make([]float32, skip+nsFrame)...)
	out := make([]float32, 0, len(in))
	for i := 0; i+nsFrame <= len(in); i += nsFrame {
		var a, b [nsFrame]float32
		copy(a[:], in[i:])
		m.process(&a, &b, level, even)
		if fail != nil {
			return nil, fail
		}
		out = append(out, b[:]...)
	}
	return out[skip : skip+len(raw)], nil
}

// cleanMic writes the mic track of a recording with the background noise removed.
func cleanMic(j *Job, src, out string, start, dur float64) error {
	dec := ffCmd("-nostdin", "-loglevel", "error", "-ss", fmt.Sprintf("%.3f", start), "-t", fmt.Sprintf("%.3f", dur), "-i", src, "-map", "0:a:3", "-af", "aresample=async=1:first_pts=0",
		"-ac", "1", "-ar", "48000", "-f", "f32le", "pipe:1")
	enc := ffCmd("-loglevel", "error", "-f", "f32le", "-ar", "48000", "-ac", "1", "-i", "pipe:0", "-ac", "2", "-c:a", "aac", "-b:a", "160k", "-movflags", "+faststart", "-y", out)
	r, err := dec.StdoutPipe()
	if err != nil {
		return err
	}
	w, err := enc.StdinPipe()
	if err != nil {
		return err
	}
	d, err := newDenoiser("high")
	if err != nil {
		return err
	}
	defer d.close()
	if err = dec.Start(); err != nil {
		return err
	}
	jobAdd(dec.Process)
	if err = enc.Start(); err != nil {
		dec.Process.Kill()
		dec.Wait()
		return err
	}
	jobAdd(enc.Process)
	skip, tail, b := nsLatency/nsFrame, nsLatency/nsFrame, make([]byte, nsFrame*4)
	for {
		if j != nil {
			jobMu.Lock()
			st := j.stopped
			jobMu.Unlock()
			if st {
				err = errors.New("cancelled")
				dec.Process.Kill()
				break
			}
		}
		n, e := io.ReadFull(r, b)
		if n == 0 {
			if tail == 0 {
				break
			}
			tail--
		}
		_ = e
		clear(b[n:])
		var in, o [nsFrame]float32
		for i := range in {
			in[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
		}
		d.frame(&in, &o)
		if skip > 0 {
			skip--
			continue
		}
		for i, v := range o {
			binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(v))
		}
		if _, err = w.Write(b); err != nil {
			break
		}
	}
	w.Close()
	e1, e2 := dec.Wait(), enc.Wait()
	for _, e := range []error{err, e1, e2} {
		if e != nil {
			os.Remove(out)
			return e
		}
	}
	return nil
}
