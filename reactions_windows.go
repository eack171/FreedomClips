package main

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The app listens to your microphone while recording and notices laughing and yelling.
// Everything runs on this PC; sound is only looked at, never sent anywhere.

const (
	rxWindow = 46944 // just under a second at 48 kHz
	rxHop    = rate * 48 / 100
)

var (
	rxOnce  sync.Once
	rxErr   error
	rxScore *syscall.Proc
)

func rxLoad() error {
	rxOnce.Do(func() {
		rxErr = errors.New("Catching reactions isn't available: reactions.dll couldn't be loaded.")
		d, err := syscall.LoadDLL(filepath.Join(enginePos, "reactions.dll"))
		if err != nil {
			return
		}
		init, err := d.FindProc("rx_init")
		if err != nil {
			return
		}
		if r, _, _ := init.Call(); r == 0 {
			return
		}
		if rxScore, err = d.FindProc("rx_score"); err == nil {
			rxErr = nil
		}
	})
	return rxErr
}

// how sure the model has to be of a laugh or a yell, and how much louder (dB) than your usual talking counts by itself
var rxLevels = map[string][3]float32{"low": {0.30, 0.50, 14}, "medium": {0.12, 0.25, 10}, "high": {0.06, 0.12, 7}}

// Reactor turns microphone sound into "laugh" and "yell".
type Reactor struct {
	mu    sync.Mutex
	buf   []float32
	talks []float64 // how loud the last minute or so of talking was, in dB
}

var reactor = &Reactor{}

func (r *Reactor) push(s []float32) {
	r.mu.Lock()
	r.buf = append(r.buf, s...)
	if len(r.buf) > rxWindow*4 { // fell behind: only the newest matters
		r.buf = append(r.buf[:0], r.buf[len(r.buf)-rxWindow:]...)
	}
	r.mu.Unlock()
}

func (r *Reactor) next() []float32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) < rxWindow {
		return nil
	}
	w := append([]float32{}, r.buf[:rxWindow]...)
	r.buf = append(r.buf[:0], r.buf[rxHop:]...)
	return w
}

// usual is the louder end of how this person normally talks.
func (r *Reactor) usual() float64 {
	l := append([]float64{}, r.talks...)
	sort.Float64s(l)
	return l[len(l)*3/4]
}

// loudness is the level of the louder part of the window, so a short yell still counts.
func loudness(w []float32) float64 {
	const n = rate / 50
	l := []float64{}
	for i := 0; i+n <= len(w); i += n {
		e := 0.0
		for _, v := range w[i : i+n] {
			e += float64(v * v)
		}
		l = append(l, 10*math.Log10(e/n+1e-10))
	}
	sort.Float64s(l)
	return l[len(l)*8/10]
}

func (r *Reactor) judge(w []float32, sens string) string {
	db := loudness(w)
	if db < -55 { // silence
		return ""
	}
	var o [3]float32
	if ok, _, _ := rxScore.Call(uintptr(unsafe.Pointer(&w[0])), uintptr(len(w)), uintptr(unsafe.Pointer(&o[0]))); ok == 0 {
		return ""
	}
	lim, ok := rxLevels[sens]
	if !ok {
		lim = rxLevels["medium"]
	}
	voice := max(o[0], o[1], o[2]) > 0.3
	loud := voice && len(r.talks) >= 25 && db > r.usual()+float64(lim[2])
	what := ""
	switch {
	case o[0] >= lim[0] && o[0] >= o[1]:
		what = "laugh"
	case o[1] >= lim[1] || loud:
		what = "yell"
	}
	if o[2] > 0.5 { // everything counts, so turning your mic up only confuses it briefly
		if r.talks = append(r.talks, db); len(r.talks) > 160 {
			r.talks = append(r.talks[:0], r.talks[1:]...)
		}
	}
	return what
}

// listen runs for the life of the app; it only works while something is being recorded.
func (r *Reactor) listen() {
	told := false
	for {
		time.Sleep(60 * time.Millisecond)
		c := cfg()
		if c.React == "off" || !c.MicOn || micMuted.Load() || !engReady.Load() {
			r.mu.Lock()
			r.buf = r.buf[:0]
			r.mu.Unlock()
			continue
		}
		w := r.next()
		if w == nil {
			continue
		}
		if err := rxLoad(); err != nil {
			if !told {
				told = true
				logf("%v", err)
				notify(err.Error(), false)
			}
			continue
		}
		if what := r.judge(w, c.ReactSens); what != "" {
			rec.reaction(what)
		}
	}
}

// caught lists what a mic test would have triggered, for the settings page.
func caught(raw []float32, sens string) []string {
	out := []string{}
	if rxLoad() != nil {
		return out
	}
	r := &Reactor{}
	last := -10.0
	for i := 0; i+rxWindow <= len(raw); i += rxHop / 2 {
		w := append([]float32{}, raw[i:i+rxWindow]...)
		if what := r.judge(w, sens); what != "" {
			if t := float64(i) / rate; t-last > 1.5 {
				out = append(out, fmt.Sprintf("a %s at %.0f s", what, t+0.5))
				last = t
			} else {
				last = t
			}
		}
	}
	return out
}

// ---------- what happens when a reaction is noticed ----------

type moment struct {
	start, end float64
	kinds      []string
}

const momentMax = 150 // seconds, however long the fun goes on

func (r *Recorder) reaction(what string) {
	c := cfg()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.on || r.status != "recording" || r.lastEnd == 0 || r.brk.Load() {
		return
	}
	t := max(0, r.now()-0.5)
	if s := r.sess; s != nil && s.hasOne && t-r.lastReact > 15 { // one bookmark per outburst
		s.mark(t)
		if c.React == "mark" {
			go notify("Bookmarked a "+what, false)
		}
	}
	r.lastReact = t
	if c.React == "mark" {
		return
	}
	if m := r.mom; m != nil { // still going: one longer clip instead of several
		m.end = min(t+float64(c.ReactAfter), m.start+momentMax)
		if !slices.Contains(m.kinds, what) {
			m.kinds = append(m.kinds, what)
		}
		return
	}
	r.mom = &moment{start: max(0, t-float64(c.ReactBefore), r.lastMom), end: t + float64(c.ReactAfter), kinds: []string{what}}
}

// closeMoment saves the open reaction. Call with r.mu held; what it needs from the buffer is held on to first.
func (r *Recorder) closeMoment() {
	m := r.mom
	if m == nil {
		return
	}
	r.mom = nil
	r.lastMom = min(m.end, r.lastEnd)
	pick := r.pickLocked(m.start, m.end)
	if len(pick) == 0 {
		return
	}
	game, kind := r.game, strings.Join(m.kinds, " and ")
	r.finishing++
	go func() {
		defer func() { r.mu.Lock(); r.finishing--; r.mu.Unlock() }()
		name := game
		if name == "" {
			name = "Desktop"
		}
		if _, err := writeClip(pick, recName(name+" "+kind), Meta{Game: game, Auto: kind, Created: time.Now()}); err != nil {
			notify(err.Error(), false)
			return
		}
		notify("Saved a "+kind, false)
	}()
}
