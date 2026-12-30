package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func clipsDir() string    { return filepath.Join(cfg().SaveDir, "Clips") }
func sessionsDir() string { return filepath.Join(cfg().SaveDir, "Sessions") }
func metaDir() string     { return filepath.Join(cfg().SaveDir, ".library") }

type Meta struct {
	Game     string    `json:"game"`
	Created  time.Time `json:"created"`
	Marks    []float64 `json:"marks,omitempty"`
	Duration float64   `json:"duration"`
	W        int       `json:"w"`
	H        int       `json:"h"`
	Tracks   int       `json:"tracks"`
	FPS      float64   `json:"fps"`
	Fav      bool      `json:"fav"`
	Auto     string    `json:"auto,omitempty"` // the reaction that made this clip
	Size     int64     `json:"probedSize"`
}

type Item struct {
	ID    string `json:"id"` // clips/<file> or sessions/<file>
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	Ready bool   `json:"ready"`
	Meta
}

func itemPath(id string) (string, error) {
	kind, file, ok := strings.Cut(id, "/")
	if !ok || file != filepath.Base(file) || strings.ContainsAny(file, `/\:`) || !strings.EqualFold(filepath.Ext(file), ".mp4") {
		return "", errors.New("Unknown recording.")
	}
	dir := map[string]string{"clips": clipsDir(), "sessions": sessionsDir()}[kind]
	if dir == "" {
		return "", errors.New("Unknown recording.")
	}
	p := filepath.Join(dir, file)
	if _, err := os.Stat(p); err != nil {
		return "", errors.New("That file is no longer there.")
	}
	return p, nil
}

func idOf(path string) string {
	k := "clips"
	if filepath.Base(filepath.Dir(path)) == "Sessions" {
		k = "sessions"
	}
	return k + "/" + filepath.Base(path)
}
func side(path, ext string) string {
	return filepath.Join(metaDir(), strings.ReplaceAll(idOf(path), "/", "_")+ext)
}

var metaMu sync.Mutex

func readMeta(path string) (m Meta) {
	metaMu.Lock()
	defer metaMu.Unlock()
	if b, err := os.ReadFile(side(path, ".json")); err == nil {
		json.Unmarshal(b, &m)
	}
	return
}
func writeMeta(path string, m Meta) {
	if m.Duration == 0 {
		probe(path, &m)
	}
	metaMu.Lock()
	defer metaMu.Unlock()
	os.MkdirAll(metaDir(), 0o755)
	hideFile(metaDir())
	writeJSON(side(path, ".json"), m)
}

var (
	reDur = regexp.MustCompile(`Duration: (\d+):(\d+):([\d.]+)`)
	reDim = regexp.MustCompile(`Video:.*? (\d{2,5})x(\d{2,5})`)
)

func probe(path string, m *Meta) {
	out, _ := runFF(20*time.Second, "-hide_banner", "-i", path)
	if d := reDur.FindStringSubmatch(out); d != nil {
		h, _ := strconv.ParseFloat(d[1], 64)
		mi, _ := strconv.ParseFloat(d[2], 64)
		s, _ := strconv.ParseFloat(d[3], 64)
		m.Duration = h*3600 + mi*60 + s
	}
	if d := reDim.FindStringSubmatch(out); d != nil {
		m.W, _ = strconv.Atoi(d[1])
		m.H, _ = strconv.Atoi(d[2])
	}
	if d := regexp.MustCompile(`([\d.]+) fps`).FindStringSubmatch(out); d != nil {
		m.FPS, _ = strconv.ParseFloat(d[1], 64)
	}
	m.Tracks = strings.Count(out, "Audio:")
	if st, err := os.Stat(path); err == nil {
		m.Size = st.Size()
	}
}

func library() []Item {
	out := []Item{}
	rec.mu.Lock()
	busy := ""
	if rec.sess != nil {
		busy = rec.sess.path
	}
	rec.mu.Unlock()
	for kind, dir := range map[string]string{"clips": clipsDir(), "sessions": sessionsDir()} {
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			p := filepath.Join(dir, e.Name())
			if e.IsDir() || !strings.EqualFold(filepath.Ext(p), ".mp4") || p == busy || strings.HasPrefix(e.Name(), "~") {
				continue
			}
			st, err := e.Info()
			if err != nil {
				continue
			}
			it := Item{ID: kind + "/" + e.Name(), Kind: kind, Name: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), Bytes: st.Size(), Meta: readMeta(p)}
			if it.Created.IsZero() {
				it.Created = st.ModTime()
			}
			it.Ready = it.Duration > 0
			if !it.Ready && time.Since(st.ModTime()) > 5*time.Second {
				queueProbe(p, it.Meta)
			}
			out = append(out, it)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Created.After(out[b].Created) })
	return out
}

var (
	probing sync.Map
	ffSlots = make(chan struct{}, 2)
)

func queueProbe(path string, m Meta) {
	if _, dup := probing.LoadOrStore(path, true); dup {
		return
	}
	go func() {
		ffSlots <- struct{}{}
		defer func() { <-ffSlots }()
		probe(path, &m)
		if m.Duration > 0 {
			writeMeta(path, m)
			probing.Delete(path)
		}
	}()
}

var thumbMu sync.Mutex

func thumb(path string) (string, error) {
	t := side(path, ".jpg")
	if _, err := os.Stat(t); err == nil {
		return t, nil
	}
	thumbMu.Lock()
	defer thumbMu.Unlock()
	if _, err := os.Stat(t); err == nil {
		return t, nil
	}
	m := readMeta(path)
	if m.Duration == 0 {
		return "", errors.New("not ready")
	}
	os.MkdirAll(metaDir(), 0o755)
	_, err := runFF(20*time.Second, "-loglevel", "error", "-ss", fmt.Sprintf("%.2f", m.Duration*0.6), "-i", path, "-frames:v", "1", "-vf", "scale=480:-2", "-q:v", "4", "-y", t)
	return t, err
}

// trackFile pulls one audio track out so the editor can preview volume changes live.
func trackFile(path string, n int) (string, error) {
	t := side(path, fmt.Sprintf(".%d.m4a", n))
	if _, err := os.Stat(t); err == nil {
		return t, nil
	}
	tmp := side(path, fmt.Sprintf(".%d.%d.tmp.m4a", n, time.Now().UnixNano()))
	if out, err := runFF(60*time.Second, "-loglevel", "error", "-i", path, "-map", fmt.Sprintf("0:a:%d", n), "-c", "copy", "-movflags", "+faststart", "-y", tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("%w %s", err, lastLine(out))
	}
	return t, os.Rename(tmp, t)
}

func dropSide(path string) {
	for _, e := range []string{".json", ".jpg", ".0.m4a", ".1.m4a", ".2.m4a", ".3.m4a", ".3c.m4a", ".peaks.json"} {
		os.Remove(side(path, e))
	}
}

func renameItem(id, name string) (string, error) {
	p, err := itemPath(id)
	if err != nil {
		return "", err
	}
	name = safeName(name)
	if name == "" {
		return "", errors.New("Type a name first.")
	}
	n := filepath.Join(filepath.Dir(p), name+".mp4")
	if n == p {
		return id, nil
	}
	if _, err := os.Stat(n); err == nil && !strings.EqualFold(n, p) {
		return "", errors.New("Another recording already has that name.")
	}
	m := readMeta(p)
	if err := os.Rename(p, n); err != nil {
		return "", errors.New("Couldn't rename it. Is it open in another program?")
	}
	dropSide(p)
	writeMeta(n, m)
	return idOf(n), nil
}

// ---------- export ----------

type ExportReq struct {
	ID    string       `json:"id"`
	Start float64      `json:"start"`
	End   float64      `json:"end"`
	Mode  string       `json:"mode"` // fast, exact, discord
	MB    int          `json:"mb"`
	Vol   [3]float64   `json:"vol"` // game, other, mic
	Name  string       `json:"name"`
	Crop  [4]float64   `json:"crop"`  // vertical: x, y, width, height as parts of the picture; all 0 fits the whole picture
	Cuts  [][2]float64 `json:"cuts"`  // parts to leave out
	Clean bool         `json:"clean"` // take background noise out of the mic track
}

type Job struct {
	ID       int     `json:"id"`
	Name     string  `json:"name"`
	Progress float64 `json:"progress"`
	Done     bool    `json:"done"`
	Error    string  `json:"error"`
	Item     string  `json:"item"`
	Bytes    int64   `json:"bytes"`
	Note     string  `json:"note"`
	kill     func()
	stopped  bool
}

var (
	jobMu  sync.Mutex
	jobs   []*Job
	jobSeq int
)

func jobList() []Job {
	jobMu.Lock()
	defer jobMu.Unlock()
	out := []Job{}
	for _, j := range jobs {
		out = append(out, *j)
	}
	return out
}

func startExport(q ExportReq) (int, error) {
	src, err := itemPath(q.ID)
	if err != nil {
		return 0, err
	}
	m := readMeta(src)
	if m.Duration == 0 || m.FPS == 0 {
		probe(src, &m)
	}
	q.Start = max(0, q.Start)
	q.End = min(m.Duration, q.End)
	if q.End-q.Start < 0.5 {
		return 0, errors.New("Pick at least half a second.")
	}
	for i := range q.Vol {
		q.Vol[i] = clampF(q.Vol[i], 0, 3)
	}
	q.MB = max(3, min(500, q.MB))
	name := safeName(q.Name)
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)) + " trim"
	}
	if len(q.Cuts) > 60 {
		return 0, errors.New("That's more than 60 cuts. Export it in two halves.")
	}
	nm := Meta{Game: m.Game}
	at, keep := 0.0, q.parts()
	for _, p := range keep {
		for _, k := range m.Marks {
			if k >= p[0] && k <= p[1] {
				nm.Marks = append(nm.Marks, at+k-p[0])
			}
		}
		at += p[1] - p[0]
	}
	if at < 0.5 {
		return 0, errors.New("There's nothing left after those cuts.")
	}
	return newJob(name, nm, func(j *Job, tmp string) (string, error) { return export(j, src, tmp, m, q) }), nil
}

// newJob queues one export and adds the result to Clips when it's done.
func newJob(name string, nm Meta, work func(j *Job, tmp string) (string, error)) int {
	os.MkdirAll(clipsDir(), 0o755)
	jobMu.Lock()
	jobSeq++
	j := &Job{ID: jobSeq, Name: name}
	jobs = append(jobs, j)
	if len(jobs) > 60 {
		jobs = jobs[len(jobs)-60:]
	}
	jobMu.Unlock()
	go func() {
		tmp := filepath.Join(clipsDir(), fmt.Sprintf("~export-%d-%d.mp4", os.Getpid(), j.ID))
		exportSem <- struct{}{} // one at a time, so games and the editor stay smooth
		defer func() { <-exportSem }()
		note, err := work(j, tmp)
		out := ""
		if err == nil {
			out = freshPath(clipsDir(), name)
			err = os.Rename(tmp, out)
		}
		jobMu.Lock()
		defer jobMu.Unlock()
		j.Done = true
		if err != nil {
			os.Remove(tmp)
			if j.stopped {
				j.Error = "Cancelled"
			} else {
				logf("export failed: %v", err)
				j.Error = "Export failed: " + err.Error()
			}
			return
		}
		nm.Created = time.Now()
		writeMeta(out, nm)
		if st, e := os.Stat(out); e == nil {
			j.Bytes = st.Size()
		}
		j.Name = strings.TrimSuffix(filepath.Base(out), ".mp4")
		j.Progress, j.Note, j.Item = 1, note, idOf(out)
	}()
	return j.ID
}

// parts is what stays: the chosen range without the cuts. Slivers under a fifth of a second go too.
func (q ExportReq) parts() [][2]float64 {
	cuts := append([][2]float64{}, q.Cuts...)
	sort.Slice(cuts, func(a, b int) bool { return cuts[a][0] < cuts[b][0] })
	out, at := [][2]float64{}, q.Start
	add := func(a, b float64) {
		if b-a >= 0.2 {
			out = append(out, [2]float64{a, b})
		}
	}
	for _, c := range cuts {
		if c[1] <= at || c[0] >= q.End || c[1] <= c[0] {
			continue
		}
		add(at, c[0])
		at = max(at, c[1])
	}
	add(at, q.End)
	return out
}

// ---------- graphics card exports ----------

var expEnc struct {
	once sync.Once
	args []string // nil when only the processor works
	name string
}

var cpuEnc = []string{"-c:v", "libx264", "-preset", "fast", "-crf", "20", "-pix_fmt", "yuv420p"}

func exportEncoder() []string {
	if !cfg().ExportGPU {
		return nil
	}
	expEnc.once.Do(func() {
		for _, e := range []struct {
			name string
			args []string
		}{
			{"AMD", []string{"-c:v", "h264_amf", "-usage", "transcoding", "-quality", "quality", "-rc", "cqp", "-qp_i", "19", "-qp_p", "21", "-pix_fmt", "nv12"}},
			{"NVIDIA", []string{"-c:v", "h264_nvenc", "-preset", "p5", "-rc", "vbr", "-cq", "21", "-b:v", "0", "-pix_fmt", "nv12"}},
			{"Intel", []string{"-c:v", "h264_qsv", "-preset", "medium", "-global_quality", "21", "-pix_fmt", "nv12"}},
			{"Windows", []string{"-c:v", "h264_mf", "-hw_encoding", "1", "-rate_control", "quality", "-quality", "80", "-pix_fmt", "nv12"}},
		} {
			a := append([]string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=1280x720:r=60", "-frames:v", "20"}, e.args...)
			if _, err := runFF(12*time.Second, append(a, "-f", "null", "-")...); err == nil {
				expEnc.args, expEnc.name = e.args, e.name
				logf("exports use: %s graphics", e.name)
				return
			}
		}
		logf("exports use: processor")
	})
	return expEnc.args
}

// encode makes video with the graphics card, and quietly falls back to the processor if the card refuses.
func (j *Job) encode(dur, from, to float64, args func(enc []string) []string) error {
	if e := exportEncoder(); e != nil {
		err := j.run(dur, from, to, args(e)...)
		jobMu.Lock()
		stopped := j.stopped
		jobMu.Unlock()
		if err == nil || stopped {
			return err
		}
		logf("graphics card export failed, using the processor: %v", err)
	}
	return j.run(dur, from, to, args(cpuEnc)...)
}

func (j *Job) run(dur, from, to float64, args ...string) error {
	cmd := ffCmd(append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-progress", "pipe:1"}, args...)...)
	so, _ := cmd.StdoutPipe()
	t := &tail{}
	cmd.Stderr = t
	jobMu.Lock()
	if j.stopped {
		jobMu.Unlock()
		return errors.New("cancelled")
	}
	if err := cmd.Start(); err != nil {
		jobMu.Unlock()
		return err
	}
	jobAdd(cmd.Process)
	j.kill = func() { cmd.Process.Kill() }
	jobMu.Unlock()
	sc := bufio.NewScanner(so)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "out_time_us="); ok {
			if us, e := strconv.ParseFloat(strings.TrimSpace(v), 64); e == nil {
				jobMu.Lock()
				j.Progress = from + (to-from)*clampF(us/1e6/dur, 0, 1)
				jobMu.Unlock()
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		return errors.New(lastLine(t.String()))
	}
	return nil
}

func export(j *Job, src, out string, m Meta, q ExportReq) (string, error) {
	if p := q.parts(); len(p) == 1 {
		q.Start, q.End = p[0][0], p[0][1]
	} else {
		return exportParts(j, src, out, m, q, p)
	}
	dur := q.End - q.Start
	in := []string{"-ss", fmt.Sprintf("%.3f", q.Start), "-t", fmt.Sprintf("%.3f", dur), "-i", src}
	if q.Clean && m.Tracks >= 4 {
		mic := out + ".mic.m4a"
		defer os.Remove(mic)
		if err := cleanMic(j, src, mic, q.Start, dur); err != nil {
			return "", fmt.Errorf("noise removal: %w", err)
		}
		in = append(in, "-i", mic)
	}
	plain := !q.Clean && q.Vol == [3]float64{1, 1, 1}
	// audio: untouched tracks are kept as they are; changed volumes make a new mix.
	audio := func(keepTracks bool, kbps int) []string {
		switch {
		case m.Tracks == 0:
			return []string{"-an"}
		case plain && keepTracks:
			return []string{"-map", "0:a", "-c:a", "copy"}
		case plain || m.Tracks < 4:
			return []string{"-map", "0:a:0", "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", kbps)}
		}
		micIn := "0:a:3"
		if q.Clean {
			micIn = "1:a:0"
		}
		f := fmt.Sprintf("[0:a:1]volume=%.3f[g];[0:a:2]volume=%.3f[o];["+micIn+"]volume=%.3f[k];[g][o][k]amix=inputs=3:normalize=0,alimiter=limit=0.97:level=0[mix]", q.Vol[0], q.Vol[1], q.Vol[2])
		return []string{"-filter_complex", f, "-map", "[mix]", "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", kbps)}
	}
	fin := []string{"-map_metadata", "-1", "-movflags", "+faststart", "-y", out}
	switch q.Mode {
	case "exact":
		a := append(append([]string{}, in...), "-map", "0:v:0")
		a = append(a, audio(false, 192)...)
		return "", j.encode(dur, 0, 1, func(enc []string) []string { return append(append(append([]string{}, a...), enc...), fin...) })
	case "vertical":
		vf := "split[a][b];[a]scale=1080:1920:force_original_aspect_ratio=increase,crop=1080:1920,scale=108:192,gblur=sigma=5,scale=1080:1920:flags=bicubic,eq=brightness=-0.12[bg];" +
			"[b]scale=1080:1920:force_original_aspect_ratio=decrease:flags=lanczos[fg];[bg][fg]overlay=(W-w)/2:(H-h)/2,setsar=1"
		note := "vertical, whole picture"
		if c := q.Crop; c[2] > 0 && c[3] > 0 {
			w, h := clampF(c[2], 0.02, 1), clampF(c[3], 0.02, 1)
			vf = fmt.Sprintf("crop=trunc(iw*%.5f/2)*2:trunc(ih*%.5f/2)*2:iw*%.5f:ih*%.5f,scale=1080:1920:flags=lanczos,setsar=1", w, h, clampF(c[0], 0, 1-w), clampF(c[1], 0, 1-h))
			note = "vertical"
		}
		a := append(append([]string{}, in...), "-map", "0:v:0", "-vf", vf)
		a = append(a, audio(false, 192)...)
		return note, j.encode(dur, 0, 1, func(enc []string) []string { return append(append(append([]string{}, a...), enc...), fin...) })
	case "discord":
		target := float64(q.MB) * 1e6 * 0.96
		ak := 96
		if target*8/dur < 600e3 {
			ak = 64
		}
		tried := 0
		scale := 1.0
		for {
			vk := (target*8*scale/dur)/1000 - float64(ak) - 6
			if vk < 90 {
				return "", fmt.Errorf("%.0f seconds is too long for %d MB. Trim it shorter or raise the limit", dur, q.MB)
			}
			w, h, fps := discordShape(vk, m)
			vk = min(vk, 25000)
			vf := fmt.Sprintf("scale=%d:%d:flags=lanczos,fps=%d", w, h, fps)
			pass := filepath.Join(os.TempDir(), fmt.Sprintf("freedomclips-pass-%d-%d", os.Getpid(), j.ID))
			vargs := []string{"-c:v", "libx264", "-preset", "medium", "-pix_fmt", "yuv420p", "-b:v", fmt.Sprintf("%.0fk", vk), "-passlogfile", pass}
			a := append(append([]string{}, in...), "-map", "0:v:0", "-vf", vf)
			a = append(append(a, vargs...), "-pass", "1", "-an", "-f", "null", "-")
			err := j.run(dur, 0, 0.4, a...)
			if err == nil {
				b := append(append([]string{}, in...), "-map", "0:v:0", "-vf", vf)
				b = append(append(b, audio(false, ak)...), vargs...)
				b = append(b, "-pass", "2", "-maxrate", fmt.Sprintf("%.0fk", vk*2), "-bufsize", fmt.Sprintf("%.0fk", vk*3))
				err = j.run(dur, 0.4, 1, append(b, fin...)...)
			}
			for _, f := range []string{"-0.log", "-0.log.mbtree", "-0.log.temp", "-0.log.mbtree.temp"} {
				os.Remove(pass + f)
			}
			if err != nil {
				return "", err
			}
			st, err := os.Stat(out)
			if err != nil {
				return "", err
			}
			if st.Size() <= int64(q.MB)*1e6 {
				return fmt.Sprintf("%dp %d fps", h, fps), nil
			}
			if tried++; tried > 2 {
				return "", fmt.Errorf("couldn't get it under %d MB", q.MB)
			}
			scale *= target / float64(st.Size()) * 0.97
		}
	}
	a := append(append([]string{}, in...), "-map", "0:v:0", "-c:v", "copy")
	a = append(a, audio(true, 192)...)
	return "", j.run(dur, 0, 1, append(a, append([]string{"-avoid_negative_ts", "make_zero"}, fin...)...)...)
}

// exportParts leaves the cuts out. A quick trim joins the original video; everything else first
// makes a frame-exact version of what stays, then runs the chosen export on that.
func exportParts(j *Job, src, out string, m Meta, q ExportReq, parts [][2]float64) (string, error) {
	mid := strings.TrimSuffix(out, ".mp4") + "-mid.mp4"
	defer os.Remove(mid)
	total := 0.0
	for _, p := range parts {
		total += p[1] - p[0]
	}
	plain := !q.Clean && q.Vol == [3]float64{1, 1, 1}
	next := q
	next.Cuts, next.Start = nil, 0
	tell := func(v float64) { jobMu.Lock(); j.Progress = v; jobMu.Unlock() }
	if q.Mode == "fast" {
		// each piece starts on the full frame just before the cut, sound included, so nothing drifts
		list := out + ".txt"
		defer os.Remove(list)
		var l strings.Builder
		done := 0.0
		for i, p := range parts {
			ts := fmt.Sprintf("%s-%d.ts", strings.TrimSuffix(out, ".mp4"), i)
			defer os.Remove(ts)
			d := p[1] - p[0]
			if err := j.run(d, 0.8*done/total, 0.8*(done+d)/total, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", p[0]), "-t", fmt.Sprintf("%.3f", d), "-i", src,
				"-map", "0:v:0", "-map", "0:a?", "-c", "copy", "-copypriorss:v", "1", "-copypriorss:a", "1", "-avoid_negative_ts", "make_zero", "-f", "mpegts", "-y", ts); err != nil {
				return "", err
			}
			done += d
			fmt.Fprintf(&l, "file '%s'\n", filepath.Base(ts))
		}
		if err := os.WriteFile(list, []byte(l.String()), 0o644); err != nil {
			return "", err
		}
		to := out
		if !plain {
			to = mid
		}
		if err := j.run(total, 0.8, 1, "-f", "concat", "-safe", "0", "-i", list, "-map", "0", "-c", "copy", "-map_metadata", "-1", "-movflags", "+faststart", "-y", to); err != nil {
			return "", err
		}
		note := fmt.Sprintf("%d parts joined", len(parts))
		if plain {
			return note, nil
		}
		var mm Meta
		probe(mid, &mm)
		next.End = mm.Duration
		_, err := export(j, mid, out, mm, next)
		return note, err
	}
	rate := 60
	if m.FPS > 0 && m.FPS < 31 {
		rate = 30
	} else if m.FPS > 61 {
		rate = 120
	}
	var g strings.Builder
	var in []string
	join := ""
	for i, p := range parts {
		d := math.Floor((p[1]-p[0])*float64(rate)) / float64(rate)
		in = append(in, "-ss", fmt.Sprintf("%.4f", p[0]), "-t", fmt.Sprintf("%.4f", d+0.5), "-i", src)
		fmt.Fprintf(&g, "[%d:v:0]setsar=1,fps=%d,setpts=PTS-STARTPTS,tpad=stop_mode=clone:stop_duration=1,trim=0:%.4f[v%d];\n", i, rate, d, i)
		join += fmt.Sprintf("[v%d]", i)
		for t := 0; t < m.Tracks; t++ {
			// a hair of fade at each join, so there's no click
			fmt.Fprintf(&g, "[%d:a:%d]aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo,apad,atrim=0:%.4f,afade=t=in:d=0.01,afade=t=out:st=%.4f:d=0.01[a%d_%d];\n", i, t, d, max(0, d-0.01), i, t)
			join += fmt.Sprintf("[a%d_%d]", i, t)
		}
	}
	fmt.Fprintf(&g, "%sconcat=n=%d:v=1:a=%d[vout]", join, len(parts), m.Tracks)
	for t := 0; t < m.Tracks; t++ {
		fmt.Fprintf(&g, "[aout%d]", t)
	}
	script := out + ".graph.txt"
	if err := os.WriteFile(script, []byte(g.String()), 0o644); err != nil {
		return "", err
	}
	defer os.Remove(script)
	last := q.Mode == "exact" && plain
	to, share := mid, 0.5
	if last {
		to, share = out, 1
	}
	a := append(in, "-/filter_complex", script, "-map", "[vout]")
	for t := 0; t < m.Tracks; t++ {
		a = append(a, "-map", fmt.Sprintf("[aout%d]", t))
	}
	if err := j.encode(total, 0, share, func(enc []string) []string {
		return append(append(append([]string{}, a...), enc...), "-g", strconv.Itoa(rate), "-c:a", "aac", "-b:a", "192k", "-map_metadata", "-1", "-movflags", "+faststart", "-y", to)
	}); err != nil {
		return "", err
	}
	note := fmt.Sprintf("%d parts joined", len(parts))
	if last {
		return note, nil
	}
	tell(0.5)
	var mm Meta
	probe(mid, &mm)
	next.End = mm.Duration
	if q.Mode == "exact" { // only the sound still has to change
		next.Mode = "fast"
	}
	n2, err := export(j, mid, out, mm, next)
	if n2 != "" {
		note += ", " + n2
	}
	return note, err
}

// discordShape picks the largest picture that still looks clean at this bitrate.
func discordShape(kbps float64, m Meta) (int, int, int) {
	mw, mh := m.W, m.H
	if mw == 0 || mh == 0 {
		mw, mh = 1920, 1080
	}
	opts := []struct{ h, fps int }{{1080, 60}, {1080, 30}, {720, 60}, {720, 30}, {480, 30}, {360, 30}}
	for i, o := range opts {
		if m.FPS > 0 && float64(o.fps) > m.FPS+1 { // never invent frames
			continue
		}
		h := min(o.h, mh)
		w := int(math.Round(float64(mw)*float64(h)/float64(mh)/2)) * 2
		if kbps*1000/float64(w*h*o.fps) >= 0.04 || i == len(opts)-1 {
			return w, h &^ 1, o.fps
		}
	}
	return 640, 360, 30
}

var exportSem = make(chan struct{}, 1)

// saveFrame keeps one still picture at full size.
func saveFrame(path string, at float64) (string, error) {
	dir := filepath.Join(cfg().SaveDir, "Pictures")
	os.MkdirAll(dir, 0o755)
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) + fmt.Sprintf(" %.1fs", at)
	out := filepath.Join(dir, base+".png")
	if s, err := runFF(20*time.Second, "-loglevel", "error", "-ss", fmt.Sprintf("%.3f", max(0, at)), "-i", path, "-frames:v", "1", "-y", out); err != nil {
		logf("picture failed: %s", lastLine(s))
		return "", errors.New("That frame couldn't be saved.")
	}
	if _, err := os.Stat(out); err != nil {
		return "", errors.New("There's no frame at that spot.")
	}
	return out, nil
}

// peaks is the loudness outline drawn on the editor's timeline.
func peaks(path string) (string, error) {
	t := side(path, ".peaks.json")
	if _, err := os.Stat(t); err == nil {
		return t, nil
	}
	m := readMeta(path)
	if m.Duration == 0 || m.Tracks == 0 {
		return "", errors.New("not ready")
	}
	peakMu.Lock()
	defer peakMu.Unlock()
	const hz = 8000
	n := int(math.Min(6000, math.Max(600, m.Duration*20)))
	cmd := ffCmd("-nostdin", "-loglevel", "error", "-vn", "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", strconv.Itoa(hz), "-f", "u8", "pipe:1")
	so, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		return "", err
	}
	jobAdd(cmd.Process)
	pk := make([]int, n)
	rd := bufio.NewReaderSize(so, 1<<16)
	for i := 0; ; i++ {
		b, e := rd.ReadByte()
		if e != nil {
			break
		}
		k := int(float64(i) / hz / m.Duration * float64(n))
		if k < n {
			v := int(b) - 128
			pk[k] = max(pk[k], max(v, -v))
		}
	}
	if err = cmd.Wait(); err != nil {
		return "", err
	}
	return t, writeJSON(t, pk)
}

var peakMu sync.Mutex

func cleanTrackFile(path string) (string, error) {
	t := side(path, ".3c.m4a")
	peakMu.Lock()
	defer peakMu.Unlock()
	if _, err := os.Stat(t); err == nil {
		return t, nil
	}
	m := readMeta(path)
	if m.Tracks < 4 || m.Duration > 300 {
		return "", errors.New("not available")
	}
	tmp := side(path, ".3c.tmp.m4a")
	if err := cleanMic(nil, path, tmp, 0, m.Duration); err != nil {
		return "", err
	}
	return t, os.Rename(tmp, t)
}

// enforceCap removes the oldest sessions once the user's own storage limit is passed.
// Favorites, and files Freedom Clips didn't record, are never touched.
func enforceCap() {
	limit := int64(cfg().SessionCapGB) * 1e9
	if limit <= 0 {
		return
	}
	var ss []Item
	var total int64
	for _, i := range library() {
		if i.Kind == "sessions" {
			total += i.Bytes
			ss = append(ss, i)
		}
	}
	for k := len(ss) - 1; k > 0 && total > limit; k-- { // the newest always stays
		p, err := itemPath(ss[k].ID)
		if err != nil || ss[k].Fav {
			continue
		}
		if _, err := os.Stat(side(p, ".json")); err != nil {
			continue
		}
		if os.Remove(p) == nil {
			total -= ss[k].Bytes
			dropSide(p)
			logf("storage limit: removed %s", ss[k].Name)
		}
	}
}

func dirSize(d string) (n int64) {
	es, _ := os.ReadDir(d)
	for _, e := range es {
		if i, err := e.Info(); err == nil {
			n += i.Size()
		}
	}
	return
}

// moveRecordings changes the recordings folder and takes everything already recorded along.
// Nothing is overwritten or deleted; files whose name is taken stay where they were.
func moveRecordings(to string) (left int, err error) {
	if !filepath.IsAbs(to) {
		return 0, errors.New("Pick a folder first.")
	}
	c := cfg()
	from := c.SaveDir
	if strings.EqualFold(filepath.Clean(from), filepath.Clean(to)) {
		return 0, nil
	}
	if st := rec.State(); st.On || st.Finishing {
		return 0, errors.New("Stop recording first, then move your recordings.")
	}
	for _, j := range jobList() {
		if !j.Done {
			return 0, errors.New("Wait for your exports to finish first.")
		}
	}
	if !strings.EqualFold(filepath.VolumeName(from), filepath.VolumeName(to)) {
		return 0, errors.New("That folder is on another drive. Copy your recordings there in File Explorer, then change the folder without moving.")
	}
	moved := 0
	for _, sub := range []string{"Clips", "Sessions", "Pictures", ".library"} {
		es, _ := os.ReadDir(filepath.Join(from, sub))
		if len(es) == 0 {
			continue
		}
		if err := os.MkdirAll(filepath.Join(to, sub), 0o755); err != nil {
			return 0, errors.New("Can't write to that folder.")
		}
		for _, e := range es {
			n := filepath.Join(to, sub, e.Name())
			if _, err := os.Stat(n); err == nil {
				left++
			} else if os.Rename(filepath.Join(from, sub, e.Name()), n) != nil {
				left++
			} else {
				moved++
			}
		}
		os.Remove(filepath.Join(from, sub)) // only goes if it's empty
	}
	hideFile(filepath.Join(to, ".library"))
	os.Remove(filepath.Join(from, ".buffer"))
	os.Remove(from)
	c.SaveDir = to
	logf("moved %d files to %s, %d left behind", moved, to, left)
	return left, saveConfig(c)
}

// ---------- highlight reel ----------

type ReelReq struct {
	IDs  []string `json:"ids"`
	Fade bool     `json:"fade"`
	Name string   `json:"name"`
}

const (
	reelFade = 0.5
	reelMax  = 40
)

// startReel joins clips, in the order given, into one video. The separate sound tracks are
// kept when every clip has them, so the reel's volumes can still be changed in the editor.
func startReel(q ReelReq) (int, error) {
	if len(q.IDs) < 2 {
		return 0, errors.New("Pick at least two clips.")
	}
	if len(q.IDs) > reelMax {
		return 0, fmt.Errorf("A reel can have up to %d clips.", reelMax)
	}
	var src []string
	var ms []Meta
	total := 0.0
	w, h, fps, tracks, game := 0, 0, 0.0, 4, ""
	for i, id := range q.IDs {
		p, err := itemPath(id)
		if err != nil {
			return 0, err
		}
		m := readMeta(p)
		if m.Duration == 0 || m.FPS == 0 {
			probe(p, &m)
		}
		if m.Duration < 1.2 || m.W == 0 {
			return 0, errors.New(strings.TrimSuffix(filepath.Base(p), ".mp4") + " is too short or can't be read.")
		}
		if m.W*m.H > w*h {
			w, h = m.W, m.H
		}
		fps = max(fps, m.FPS)
		if m.Tracks < 4 {
			tracks = 1
		}
		if i == 0 {
			game = m.Game
		} else if m.Game != game {
			game = "Highlights"
		}
		total += m.Duration
		src, ms = append(src, p), append(ms, m)
	}
	if total > 3600 {
		return 0, errors.New("That adds up to more than an hour. Pick fewer clips, or trim them first.")
	}
	w, h = w&^1, h&^1
	rate := 60
	if fps > 0 && fps < 31 {
		rate = 30
	} else if fps > 61 {
		rate = 120
	}
	var g strings.Builder
	for i, m := range ms {
		d := math.Floor(m.Duration*float64(rate)) / float64(rate)
		ms[i].Duration = d
		fmt.Fprintf(&g, "[%d:v:0]scale=%d:%d:force_original_aspect_ratio=decrease:flags=bicubic,pad=%d:%d:-1:-1,setsar=1,fps=%d,format=yuv420p,setpts=PTS-STARTPTS,tpad=stop_mode=clone:stop_duration=2,trim=0:%.4f,settb=1/%d[v%d];\n", i, w, h, w, h, rate, d, rate, i)
		for t := 0; t < tracks; t++ {
			if m.Tracks == 0 {
				fmt.Fprintf(&g, "anullsrc=r=48000:cl=stereo,atrim=0:%.4f[a%d_%d];\n", d, i, t)
			} else {
				fmt.Fprintf(&g, "[%d:a:%d]aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo,apad,atrim=0:%.4f,asetpts=PTS-STARTPTS[a%d_%d];\n", i, t, d, i, t)
			}
		}
	}
	length := 0.0
	if q.Fade {
		v := "v0"
		length = ms[0].Duration
		for i := 1; i < len(ms); i++ {
			fmt.Fprintf(&g, "[%s][v%d]xfade=transition=fade:duration=%.2f:offset=%.4f[x%d];\n", v, i, reelFade, length-reelFade, i)
			v = fmt.Sprintf("x%d", i)
			length += ms[i].Duration - reelFade
		}
		fmt.Fprintf(&g, "[%s]null[vout]", v)
		for t := 0; t < tracks; t++ {
			a := fmt.Sprintf("a0_%d", t)
			for i := 1; i < len(ms); i++ {
				fmt.Fprintf(&g, ";\n[%s][a%d_%d]acrossfade=d=%.2f[y%d_%d]", a, i, t, reelFade, i, t)
				a = fmt.Sprintf("y%d_%d", i, t)
			}
			fmt.Fprintf(&g, ";\n[%s]anull[aout%d]", a, t)
		}
	} else {
		for i, m := range ms {
			fmt.Fprintf(&g, "[v%d]", i)
			for t := 0; t < tracks; t++ {
				fmt.Fprintf(&g, "[a%d_%d]", i, t)
			}
			length += m.Duration
		}
		fmt.Fprintf(&g, "concat=n=%d:v=1:a=%d[vout]", len(ms), tracks)
		for t := 0; t < tracks; t++ {
			fmt.Fprintf(&g, "[aout%d]", t)
		}
	}
	name := safeName(q.Name)
	if name == "" {
		name = "Highlights " + time.Now().Format("2006-01-02")
	}
	return newJob(name, Meta{Game: game}, func(j *Job, tmp string) (string, error) {
		script := tmp + ".txt" // too long for a command line with many clips
		if err := os.WriteFile(script, []byte(g.String()), 0o644); err != nil {
			return "", err
		}
		defer os.Remove(script)
		var a []string
		for _, p := range src {
			a = append(a, "-i", p)
		}
		a = append(a, "-/filter_complex", script, "-map", "[vout]")
		for t := 0; t < tracks; t++ {
			a = append(a, "-map", fmt.Sprintf("[aout%d]", t))
		}
		if tracks == 4 {
			for t, n := range []string{"Mix", "Game", "PC and chat", "Microphone"} {
				a = append(a, fmt.Sprintf("-metadata:s:a:%d", t), "handler_name="+n)
			}
			a = append(a, "-disposition:a:0", "default")
		}
		return fmt.Sprintf("%d clips", len(src)), j.encode(length, 0, 1, func(enc []string) []string {
			return append(append(append([]string{}, a...), enc...), "-g", strconv.Itoa(rate), "-c:a", "aac", "-b:a", "192k", "-map_metadata", "-1", "-movflags", "+faststart", "-y", tmp)
		})
	}), nil
}
