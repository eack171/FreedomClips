package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type segment struct {
	path       string
	start, end float64
	hold       atomic.Int32 // readers still needing the file
	dead       atomic.Bool
}

func (s *segment) unhold() {
	if s.hold.Add(-1) == 0 && s.dead.Load() {
		os.Remove(s.path)
	}
}

// Recorder keeps a rolling set of one-second video pieces on disk. Clips are cut from
// those pieces; a full session is the same pieces copied into one growing file.
type Recorder struct {
	mu         sync.Mutex
	opMu       sync.Mutex // serialises start/stop
	on         bool
	auto       bool
	game       string
	pid        uint32
	status     string // "", starting, recording, stopping
	lastErr    string
	enc        string
	runDir     string
	segs       []*segment
	started    time.Time
	lastEnd    float64
	lastAt     time.Time
	quit       chan struct{}
	finished   chan struct{}
	sess       *session
	finishing  int
	keepBuffer bool // clips were asked for, not just a session
	mix        *Mixer
	audio      *AudioCapture
}

type session struct {
	path   string
	name   string
	game   string
	cmd    *exec.Cmd
	in     io.WriteCloser
	q      chan *segment
	done   chan struct{}
	first  float64
	hasOne bool
	at     time.Time
	marks  []float64
	err    error
}

// mark adds a bookmark, merging presses that land on the same moment.
func (s *session) mark(t float64) {
	t = max(0, t-s.first)
	if n := len(s.marks); n > 0 && t-s.marks[n-1] < 2 {
		return
	}
	s.marks = append(s.marks, t)
}

var rec = &Recorder{mix: &Mixer{}}

// ---------- encoder choice ----------

type pipeline struct {
	Name string
	args func(m Monitor, w, h, fps int, br int) (in, enc []string)
}

func outSize(m Monitor, res int) (int, int) {
	h := m.H
	if res > 0 && res < h {
		h = res
	}
	w := int(math.Round(float64(m.W)*float64(h)/float64(m.H)/2)) * 2
	return w, h &^ 1
}

func bitrate(q string, w, h, fps int) int { // kbit/s
	base := map[string]float64{"low": 12000, "standard": 20000, "high": 40000}[q]
	return int(base * math.Pow(float64(w*h*fps)/(1920*1080*60), 0.75))
}

func dda(m Monitor, fps int) string {
	c := 0
	if cfg().Cursor {
		c = 1
	}
	return fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d", m.Index, fps, c)
}

func rc(br int) []string {
	return []string{"-b:v", fmt.Sprintf("%dk", br), "-maxrate", fmt.Sprintf("%dk", br*3/2), "-bufsize", fmt.Sprintf("%dk", br*2)}
}

func gpuEnc(codec string) []string {
	switch codec {
	case "h264_amf":
		return []string{"-c:v", codec, "-usage", "transcoding", "-quality", "balanced", "-rc", "vbr_peak"}
	case "h264_nvenc":
		return []string{"-c:v", codec, "-preset", "p4", "-rc", "vbr"}
	case "h264_qsv":
		return []string{"-c:v", codec, "-preset", "fast"}
	}
	return []string{"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p"}
}

func pipelines() []pipeline {
	var out []pipeline
	cpuScale := func(w, h int) string {
		return fmt.Sprintf("scale=%d:%d:flags=bilinear:out_color_matrix=bt709:out_range=tv,format=nv12", w, h)
	}
	tags := []string{"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-color_range", "tv"}
	names := map[string]string{"h264_amf": "AMD graphics card", "h264_nvenc": "NVIDIA graphics card", "h264_qsv": "Intel graphics"}
	for _, codec := range []string{"h264_amf", "h264_nvenc"} {
		out = append(out, pipeline{names[codec], func(m Monitor, w, h, fps, br int) ([]string, []string) {
			g := dda(m, fps)
			if w != m.W || h != m.H {
				g += fmt.Sprintf(",scale_d3d11=width=%d:height=%d:format=nv12", w, h)
			}
			return []string{"-f", "lavfi", "-i", g}, append(gpuEnc(codec), rc(br)...)
		}})
	}
	for _, codec := range []string{"h264_amf", "h264_nvenc", "h264_qsv", "libx264"} {
		n := names[codec] + " (compatible mode)"
		if codec == "libx264" {
			n = "Processor (slower)"
		}
		out = append(out, pipeline{n, func(m Monitor, w, h, fps, br int) ([]string, []string) {
			g := dda(m, fps) + ",hwdownload,format=bgra," + cpuScale(w, h)
			return []string{"-f", "lavfi", "-i", g}, append(append(gpuEnc(codec), rc(br)...), tags...)
		}})
	}
	out = append(out, pipeline{"Processor, basic capture (slowest)", func(m Monitor, w, h, fps, br int) ([]string, []string) {
		c := "0"
		if cfg().Cursor {
			c = "1"
		}
		return []string{"-f", "gdigrab", "-framerate", strconv.Itoa(fps), "-draw_mouse", c, "-offset_x", strconv.Itoa(m.X), "-offset_y", strconv.Itoa(m.Y),
				"-video_size", fmt.Sprintf("%dx%d", m.W, m.H), "-i", "desktop"},
			append(append([]string{"-vf", cpuScale(w, h)}, append(gpuEnc("libx264"), rc(br)...)...), tags...)
	}})
	return out
}

var (
	probeMu   sync.Mutex
	probeKey  string
	probeFrom int
	probeHit  int
)

// pickPipeline tries each capture method for real and keeps the first that produces video.
func pickPipeline(m Monitor, w, h, fps, br int, skipCurrent bool) (pipeline, error) {
	probeMu.Lock()
	defer probeMu.Unlock()
	all := pipelines()
	key := fmt.Sprint(m, w, h, fps)
	if key != probeKey {
		probeKey, probeFrom, probeHit = key, 0, -1
	}
	if skipCurrent && probeHit >= 0 {
		probeFrom, probeHit = probeHit+1, -1
	}
	if probeHit >= 0 {
		return all[probeHit], nil
	}
	for i := probeFrom; i < len(all); i++ {
		in, enc := all[i].args(m, w, h, fps, br)
		a := append([]string{"-hide_banner", "-loglevel", "error"}, in...)
		a = append(a, "-frames:v", "20")
		a = append(append(a, enc...), "-f", "null", "-")
		out, err := runFF(12*time.Second, a...)
		if err == nil {
			probeHit = i
			logf("video method: %s", all[i].Name)
			return all[i], nil
		}
		logf("method %q not usable: %s", all[i].Name, lastLine(out))
	}
	probeKey = ""
	return pipeline{}, errors.New("Couldn't capture the screen with any method. Update your graphics driver, then try again.")
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l[len(l)-1])
}

// ---------- recording ----------

func (r *Recorder) Start(auto bool, game string, pid uint32, withSession bool) error {
	if !engReady.Load() {
		return errors.New("The video engine is still being set up.")
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.Lock()
	if r.on {
		if pid != 0 {
			r.game, r.pid = game, pid
			if r.audio != nil {
				r.audio.setGame(pid)
			}
		}
		need := withSession && r.sess == nil
		r.mu.Unlock()
		if need {
			return r.startSession()
		}
		return nil
	}
	c := cfg()
	r.runDir = filepath.Join(c.SaveDir, ".buffer", time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(r.runDir, 0o755); err != nil {
		r.lastErr = "Can't write to " + c.SaveDir + ". Pick another folder in Settings."
		r.mu.Unlock()
		return errors.New(r.lastErr)
	}
	hideFile(filepath.Join(c.SaveDir, ".buffer"))
	if freeSpace(c.SaveDir) < minFree {
		r.lastErr = "Less than 3 GB free on the recording drive. Clear some space first."
		r.mu.Unlock()
		return errors.New(r.lastErr)
	}
	r.on, r.auto, r.game, r.pid, r.status, r.lastErr = true, auto, game, pid, "starting", ""
	r.keepBuffer = auto
	r.segs, r.lastEnd, r.started = nil, 0, time.Now()
	r.quit, r.finished = make(chan struct{}), make(chan struct{})
	r.audio = startAudio(r.mix, pid)
	r.mu.Unlock()
	go r.supervise(c)
	if withSession {
		return r.startSession()
	}
	return nil
}

const minFree = 3 << 30

func (r *Recorder) Stop() {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.Lock()
	if !r.on {
		r.mu.Unlock()
		return
	}
	r.status = "stopping"
	fin := r.finished
	select {
	case <-r.quit:
	default:
		close(r.quit)
	}
	r.mu.Unlock()
	<-fin
}

// supervise restarts capture if it drops out (resolution change, lock screen, exclusive fullscreen switch).
func (r *Recorder) supervise(c Config) {
	fails, n := 0, 0
	var w, h int
	for {
		m := pickMonitor(c.Monitor, r.pidNow())
		if w == 0 {
			w, h = outSize(m, c.Res) // fixed for the whole run so pieces always join
		}
		br := bitrate(c.Quality, w, h, c.FPS)
		pl, err := pickPipeline(m, w, h, c.FPS, br, fails > 0 && fails%4 == 0)
		if err == nil {
			t0 := time.Now()
			r.mu.Lock()
			r.enc = pl.Name
			offset := 0.0
			if n > 0 {
				offset = r.lastEnd + time.Since(r.lastAt).Seconds()
			}
			r.mu.Unlock()
			got := 0
			got, err = r.capture(c, pl, m, w, h, br, n, offset)
			n++
			if got > 3 || time.Since(t0) > 30*time.Second {
				fails = 0
			}
		}
		select {
		case <-r.quit:
			r.finish("")
			return
		default:
		}
		if err == errDisk {
			r.finish("Recording stopped: less than 3 GB free on the recording drive.")
			return
		}
		fails++
		logf("capture dropped (%d): %v", fails, err)
		if fails > 12 {
			r.finish("Recording stopped: the screen couldn't be captured. " + errText(err))
			return
		}
		select {
		case <-r.quit:
		case <-time.After(time.Duration(min(fails*300, 2000)) * time.Millisecond):
		}
	}
}

func errText(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

func (r *Recorder) pidNow() uint32 { r.mu.Lock(); defer r.mu.Unlock(); return r.pid }

func (r *Recorder) finish(msg string) {
	r.closeSession()
	r.mu.Lock()
	a, dir, segs, fin := r.audio, r.runDir, r.segs, r.finished
	r.audio, r.segs, r.on, r.status, r.game, r.pid = nil, nil, false, "", "", 0
	if msg != "" {
		r.lastErr = msg
	}
	r.mu.Unlock()
	if a != nil {
		a.close()
	}
	for _, s := range segs {
		s.dead.Store(true)
		if s.hold.Load() == 0 {
			os.Remove(s.path)
		}
	}
	os.Remove(dir) // only if empty; leftovers are cleared at next launch
	if msg != "" {
		notify(msg, false)
	}
	close(fin)
}

var errDisk = errors.New("disk full")

func (r *Recorder) capture(c Config, pl pipeline, m Monitor, w, h, br, n int, offset float64) (got int, err error) {
	pipeName := fmt.Sprintf(`\\.\pipe\freedomclips-%d-%d`, os.Getpid(), time.Now().UnixNano())
	pipe, err := createPipe(pipeName)
	if err != nil {
		return 0, err
	}
	in, enc := pl.args(m, w, h, c.FPS, br)
	a := append([]string{"-hide_banner", "-loglevel", "warning"}, in...)
	if c.AudioOffsetMs != 0 {
		a = append(a, "-itsoffset", fmt.Sprintf("%.3f", float64(c.AudioOffsetMs)/1000))
	}
	a = append(a, "-thread_queue_size", "1024", "-probesize", "32", "-analyzeduration", "0", "-f", "s16le", "-ar", "48000", "-ac", "8", "-i", pipeName,
		"-filter_complex", "[1:a]asplit=4[p0][p1][p2][p3];[p0]pan=stereo|c0=c0|c1=c1[a0];[p1]pan=stereo|c0=c2|c1=c3[a1];[p2]pan=stereo|c0=c4|c1=c5[a2];[p3]pan=stereo|c0=c6|c1=c7[a3]",
		"-map", "0:v", "-map", "[a0]", "-map", "[a1]", "-map", "[a2]", "-map", "[a3]")
	a = append(a, enc...)
	a = append(a, "-g", strconv.Itoa(c.FPS), "-bf", "0", "-c:a", "aac", "-b:a", "160k",
		"-output_ts_offset", fmt.Sprintf("%.3f", offset),
		"-f", "segment", "-segment_time", "1", "-segment_format", "mpegts", "-segment_list", "pipe:1", "-segment_list_type", "csv",
		"-y", filepath.Join(r.runDir, fmt.Sprintf("%03d_%%06d.ts", n)))
	cmd := ffCmd(a...)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	errBuf := &tail{}
	cmd.Stderr = errBuf
	if err = cmd.Start(); err != nil {
		pipe.Close()
		return 0, err
	}
	jobAdd(cmd.Process)
	exited := make(chan struct{})
	stopMix := make(chan struct{})
	mixDone := make(chan struct{})
	go func() {
		defer close(mixDone)
		if connectPipe(pipe, exited) == nil {
			r.mix.run(pipe, stopMix)
		}
	}()
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	diskFull := atomic.Bool{}
	go func() { // stop on request, on stall, or when the drive fills
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		asked := time.Time{}
		nextDisk := time.Now().Add(10 * time.Second)
		for {
			select {
			case <-exited:
				return
			case <-t.C:
			}
			quitNow := false
			select {
			case <-r.quit:
				quitNow = true
			default:
			}
			if time.Now().After(nextDisk) {
				nextDisk = time.Now().Add(10 * time.Second)
				if freeSpace(c.SaveDir) < minFree {
					diskFull.Store(true)
				}
			}
			stalled := time.Since(time.Unix(0, last.Load())) > 8*time.Second
			if (quitNow || diskFull.Load()) && asked.IsZero() {
				asked = time.Now()
				stdin.Write([]byte("q\n"))
			}
			if stalled || (!asked.IsZero() && time.Since(asked) > 5*time.Second) {
				if stalled {
					logf("capture stalled, restarting it")
				}
				cmd.Process.Kill()
				return
			}
		}
	}()
	sc := bufio.NewScanner(stdout)
	base := math.NaN()
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ",")
		if len(f) < 3 {
			continue
		}
		s0, e1 := strconv.ParseFloat(f[1], 64)
		s1, e2 := strconv.ParseFloat(f[2], 64)
		if e1 != nil || e2 != nil {
			continue
		}
		if math.IsNaN(base) { // some builds report times without the offset
			base = 0
			if offset > 0 && s0 < offset-0.5 {
				base = offset
			}
		}
		got++
		last.Store(time.Now().UnixNano())
		r.addSegment(&segment{path: filepath.Join(r.runDir, filepath.Base(f[0])), start: s0 + base, end: s1 + base}, c)
	}
	err = cmd.Wait()
	close(exited)
	close(stopMix)
	pipe.Close()
	<-mixDone
	if diskFull.Load() {
		return got, errDisk
	}
	if err == nil {
		err = errors.New("capture ended")
	}
	if s := lastLine(errBuf.String()); s != "" {
		err = fmt.Errorf("%w: %s", err, s)
	}
	return got, err
}

func (r *Recorder) addSegment(s *segment, c Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == "starting" {
		r.status = "recording"
	}
	r.lastEnd, r.lastAt = s.end, time.Now()
	r.segs = append(r.segs, s)
	if ss := r.sess; ss != nil {
		if !ss.hasOne {
			ss.hasOne, ss.first = true, s.start
			ss.at = time.Now().Add(-time.Duration((s.end - s.start) * float64(time.Second)))
		}
		s.hold.Add(1)
		select {
		case ss.q <- s:
		default:
			s.unhold()
		}
	}
	cc := cfg()
	keep := float64(cc.ClipSeconds) + 6
	if cc.HotLong != "" {
		keep = max(keep, float64(cc.LongSeconds)+6)
	}
	i := 0
	for i < len(r.segs)-1 && r.segs[i].end < s.end-keep {
		r.segs[i].dead.Store(true)
		if r.segs[i].hold.Load() == 0 {
			os.Remove(r.segs[i].path)
		}
		i++
	}
	r.segs = r.segs[i:]
}

// now is the current position on the recording's own clock.
func (r *Recorder) now() float64 { return r.lastEnd + time.Since(r.lastAt).Seconds() }

var badName = regexp.MustCompile(`[^\p{L}\p{N} ._-]+`)

func safeName(s string) string {
	s = strings.Trim(badName.ReplaceAllString(s, ""), " .")
	if len([]rune(s)) > 90 {
		s = strings.TrimSpace(string([]rune(s)[:90]))
	}
	return s
}

func freshPath(dir, base string) string {
	for i := 1; ; i++ {
		p := filepath.Join(dir, base+".mp4")
		if i > 1 {
			p = filepath.Join(dir, fmt.Sprintf("%s %d.mp4", base, i))
		}
		if _, err := os.Stat(p); err != nil {
			return p
		}
	}
}

func recName(game string) string {
	if game == "" {
		game = "Desktop"
	}
	return safeName(game) + " " + time.Now().Format("2006-01-02 15.04.05")
}

// joiner is a copy-only ffmpeg: pieces go in on stdin, one normal mp4 comes out.
func joiner(out string) (*exec.Cmd, io.WriteCloser, *tail, error) {
	cmd := ffCmd("-hide_banner", "-loglevel", "error", "-fflags", "+genpts", "-f", "mpegts", "-i", "pipe:0", "-map", "0", "-c", "copy",
		"-metadata:s:a:0", "handler_name=Mix", "-metadata:s:a:1", "handler_name=Game", "-metadata:s:a:2", "handler_name=PC and chat", "-metadata:s:a:3", "handler_name=Microphone",
		"-disposition:a:0", "default", "-movflags", "+hybrid_fragmented", "-y", out)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	t := &tail{}
	cmd.Stderr = t
	return cmd, in, t, cmd.Start()
}

func feed(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (r *Recorder) SaveClip(secs float64) (string, error) {
	r.mu.Lock()
	if !r.on || r.lastEnd == 0 {
		st := r.status
		r.mu.Unlock()
		if st == "starting" {
			return "", errors.New("Still starting up. Try again in a second.")
		}
		return "", errors.New("Nothing is recording right now, so there's no clip to save.")
	}
	end := r.now()
	game := r.game
	if s := r.sess; s != nil && s.hasOne { // also mark it in the session
		s.mark(end)
	}
	r.finishing++
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.finishing--; r.mu.Unlock() }()
	var pick []*segment
	deadline := time.Now().Add(4 * time.Second)
	for {
		r.mu.Lock()
		if r.lastEnd >= end || !r.on || time.Now().After(deadline) {
			for _, s := range r.segs {
				if s.end > end-secs+0.05 && s.start < end {
					s.hold.Add(1)
					pick = append(pick, s)
				}
			}
			r.mu.Unlock()
			break
		}
		r.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if len(pick) == 0 {
		return "", errors.New("The clip buffer was empty.")
	}
	release := func() {
		for _, s := range pick {
			s.unhold()
		}
	}
	defer release()
	out := freshPath(clipsDir(), recName(game))
	os.MkdirAll(clipsDir(), 0o755)
	cmd, in, t, err := joiner(out)
	if err != nil {
		return "", err
	}
	for _, s := range pick {
		if err = feed(in, s.path); err != nil {
			break
		}
	}
	in.Close()
	if e := cmd.Wait(); e != nil || err != nil {
		os.Remove(out)
		logf("clip failed: %v %v %s", e, err, t.String())
		return "", errors.New("The clip couldn't be written. Check that the recording drive has space.")
	}
	writeMeta(out, Meta{Game: game, Created: time.Now()})
	return out, nil
}

func (r *Recorder) startSession() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.on || r.sess != nil {
		return nil
	}
	os.MkdirAll(sessionsDir(), 0o755)
	s := &session{path: freshPath(sessionsDir(), recName(r.game)), game: r.game, q: make(chan *segment, 4096), done: make(chan struct{}), at: time.Now()}
	r.sess = s
	go func() {
		defer close(s.done)
		var t *tail
		for g := range s.q {
			if s.cmd == nil && s.err == nil {
				s.cmd, s.in, t, s.err = joiner(s.path)
			}
			if s.err == nil {
				s.err = feed(s.in, g.path)
				if s.err != nil {
					logf("session write failed: %v %s", s.err, t.String())
				}
			}
			g.unhold()
		}
		if s.in != nil {
			s.in.Close()
			if e := s.cmd.Wait(); e != nil && s.err == nil {
				s.err = e
			}
		}
	}()
	return nil
}

// closeSession ends the full-session file but leaves the clip buffer running.
func (r *Recorder) closeSession() {
	r.mu.Lock()
	s := r.sess
	r.sess = nil
	if s == nil {
		r.mu.Unlock()
		return
	}
	close(s.q)
	r.finishing++
	marks := append([]float64{}, s.marks...)
	r.mu.Unlock()
	go func() {
		<-s.done
		if s.hasOne {
			writeMeta(s.path, Meta{Game: s.game, Created: s.at, Marks: marks})
			if s.err != nil {
				notify("The session may be cut short: writing to the drive failed.", false)
			} else {
				notify("Session saved", false)
				enforceCap()
			}
		}
		r.mu.Lock()
		r.finishing--
		r.mu.Unlock()
	}()
}

func (r *Recorder) Bookmark() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess == nil || !r.sess.hasOne {
		return errors.New("Bookmarks need a full session recording. Start one first.")
	}
	r.sess.mark(r.now())
	return nil
}

// EndSession finishes the session. If it was started by hand with clips off, everything stops.
func (r *Recorder) EndSession() {
	r.mu.Lock()
	all := r.on && !r.keepBuffer
	r.mu.Unlock()
	if all {
		r.Stop()
	} else {
		r.closeSession()
	}
}

type RecState struct {
	On        bool       `json:"on"`
	Status    string     `json:"status"`
	Game      string     `json:"game"`
	Session   bool       `json:"session"`
	Elapsed   float64    `json:"elapsed"`
	Marks     int        `json:"marks"`
	Buffered  float64    `json:"buffered"`
	Encoder   string     `json:"encoder"`
	Error     string     `json:"error"`
	Levels    [3]float32 `json:"levels"`
	AudioErr  [3]string  `json:"audioErr"`
	Finishing bool       `json:"finishing"`
}

func (r *Recorder) State() RecState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RecState{On: r.on, Status: r.status, Game: r.game, Session: r.sess != nil, Encoder: r.enc, Error: r.lastErr, Finishing: r.finishing > 0}
	if r.sess != nil {
		st.Elapsed, st.Marks = time.Since(r.sess.at).Seconds(), len(r.sess.marks)
	}
	if len(r.segs) > 0 {
		st.Buffered = min(r.lastEnd-r.segs[0].start, float64(cfg().ClipSeconds))
	}
	if r.on {
		st.Levels = r.mix.levels()
	}
	if r.audio != nil {
		st.AudioErr = r.audio.errors()
	}
	return st
}

// liveFrame makes a small picture from the newest piece, so the window can show what's being captured.
func (r *Recorder) liveFrame() (string, error) {
	r.mu.Lock()
	if len(r.segs) == 0 {
		r.mu.Unlock()
		return "", errors.New("nothing yet")
	}
	s := r.segs[len(r.segs)-1]
	s.hold.Add(1)
	r.mu.Unlock()
	defer s.unhold()
	liveMu.Lock()
	defer liveMu.Unlock()
	out := filepath.Join(os.TempDir(), fmt.Sprintf("freedomclips-live-%d.jpg", os.Getpid()))
	_, err := runFF(6*time.Second, "-loglevel", "error", "-i", s.path, "-an", "-frames:v", "1", "-vf", "scale=192:-2", "-q:v", "5", "-y", out)
	return out, err
}

var liveMu sync.Mutex

// ---------- ffmpeg helpers ----------

type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, b...)
	if len(t.b) > 8192 {
		t.b = append([]byte{}, t.b[len(t.b)-4096:]...)
	}
	return len(b), nil
}
func (t *tail) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.b) }

func runFF(limit time.Duration, args ...string) (string, error) {
	cmd := ffCmd(append([]string{"-nostdin"}, args...)...)
	t := &tail{}
	cmd.Stderr = t
	if err := cmd.Start(); err != nil {
		return "", err
	}
	jobAdd(cmd.Process)
	k := time.AfterFunc(limit, func() { cmd.Process.Kill() })
	err := cmd.Wait()
	if !k.Stop() && err != nil {
		err = errors.New("timed out")
	}
	return t.String(), err
}
