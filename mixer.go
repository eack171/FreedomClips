package main

import (
	"encoding/binary"
	"io"
	"math"
	"sync"
	"time"
)

const rate = 48000

// ring is a stereo float queue between a capture thread and the mixer.
type ring struct {
	mu     sync.Mutex
	buf    []float32
	primed bool
	pos    float64 // fractional read position within buf, in frames
	gen    int
}

const (
	ringTarget = rate * 30 / 1000
	ringHigh   = rate * 90 / 1000
	ringMax    = rate * 400 / 1000
)

func (r *ring) push(s []float32) {
	r.mu.Lock()
	r.buf = append(r.buf, s...)
	if n := len(r.buf) / 2; n > ringMax { // far behind: jump forward
		drop := n - ringTarget
		r.buf = append(r.buf[:0], r.buf[drop*2:]...)
		r.pos = 0
	}
	r.mu.Unlock()
}

func (r *ring) reset() { r.mu.Lock(); r.buf, r.primed, r.pos = r.buf[:0], false, 0; r.mu.Unlock() }

// read fills out (stereo). Missing audio becomes silence; small clock drift between
// the sound device and the video clock is absorbed by reading very slightly faster.
func (r *ring) read(out []float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(out) / 2
	have := len(r.buf) / 2
	if !r.primed {
		if have < ringTarget {
			clear(out)
			return
		}
		r.primed = true
	}
	step := 1.0
	if have > ringHigh {
		step = 1.004
	}
	if step == 1 {
		r.pos = math.Floor(r.pos)
	}
	for i := 0; i < n; i++ {
		p := int(r.pos)
		if p+3 >= have {
			clear(out[i*2:])
			r.primed = false
			r.buf, r.pos = r.buf[:0], 0
			return
		}
		f := float32(r.pos - float64(p))
		for c := 0; c < 2; c++ {
			if f == 0 {
				out[i*2+c] = r.buf[p*2+c]
				continue
			}
			a, b, d, e := r.buf[max(p-1, 0)*2+c], r.buf[p*2+c], r.buf[(p+1)*2+c], r.buf[(p+2)*2+c]
			c1, c2, c3 := 0.5*(d-a), a-2.5*b+2*d-0.5*e, 0.5*(e-a)+1.5*(b-d)
			out[i*2+c] = ((c3*f+c2)*f+c1)*f + b
		}
		r.pos += step
	}
	drop := int(r.pos)
	r.buf = append(r.buf[:0], r.buf[drop*2:]...)
	r.pos -= float64(drop)
}

func softClip(x float32) float32 {
	a := x
	if a < 0 {
		a = -a
	}
	if a <= 0.85 {
		return x
	}
	y := 0.85 + 0.15*float32(math.Tanh(float64((a-0.85)/0.15)))
	if x < 0 {
		return -y
	}
	return y
}

// Mixer owns the three sound sources and writes one steady 8-channel stream:
// mix, game, other, mic (stereo each).
type Mixer struct {
	game, other, mic ring
	mu               sync.Mutex
	peaks            [3]float32
}

func (m *Mixer) levels() [3]float32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.peaks
	m.peaks = [3]float32{}
	return p
}

func (m *Mixer) run(w io.Writer, stop <-chan struct{}) error {
	src := [3]*ring{&m.game, &m.other, &m.mic}
	for _, s := range src {
		s.reset()
	}
	start, sent := time.Now(), int64(0)
	const chunk = rate / 100
	var in [3][]float32
	for i := range in {
		in[i] = make([]float32, chunk*2)
	}
	out := make([]byte, chunk*16)
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-t.C:
		}
		due := int64(time.Since(start).Seconds() * rate)
		for sent+chunk <= due {
			c := cfg()
			g := [3]float32{float32(c.GameGain), float32(c.OtherGain), float32(c.MicGain)}
			var pk [3]float32
			for k, s := range src {
				s.read(in[k])
			}
			for i := 0; i < chunk; i++ {
				for ch := 0; ch < 2; ch++ {
					var sum float32
					for k := range in {
						v := in[k][i*2+ch] * g[k]
						sum += v
						pk[k] = max(pk[k], max(v, -v))
						binary.LittleEndian.PutUint16(out[(i*8+2+k*2+ch)*2:], uint16(int16(softClip(v)*32767)))
					}
					binary.LittleEndian.PutUint16(out[(i*8+ch)*2:], uint16(int16(softClip(sum)*32767)))
				}
			}
			if _, err := w.Write(out); err != nil {
				return err
			}
			m.mu.Lock()
			for k := range pk {
				m.peaks[k] = max(m.peaks[k], pk[k])
			}
			m.mu.Unlock()
			sent += chunk
		}
	}
}
