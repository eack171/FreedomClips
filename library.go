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
	ID    string     `json:"id"`
	Start float64    `json:"start"`
	End   float64    `json:"end"`
	Mode  string     `json:"mode"` // fast, exact, discord
	MB    int        `json:"mb"`
	Vol   [3]float64 `json:"vol"` // game, other, mic
	Name  string     `json:"name"`
	Clean bool       `json:"clean"` // take background noise out of the mic track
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
	os.MkdirAll(clipsDir(), 0o755)
	out := freshPath(clipsDir(), name)
	jobMu.Lock()
	jobSeq++
	j := &Job{ID: jobSeq, Name: strings.TrimSuffix(filepath.Base(out), ".mp4")}
	jobs = append(jobs, j)
	if len(jobs) > 60 {
		jobs = jobs[len(jobs)-60:]
	}
	jobMu.Unlock()
	go func() {
		tmp := filepath.Join(clipsDir(), fmt.Sprintf("~export-%d-%d.mp4", os.Getpid(), j.ID))
		exportSem <- struct{}{} // one at a time, so games and the editor stay smooth
		defer func() { <-exportSem }()
		note, err := export(j, src, tmp, m, q)
		if err == nil {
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
		nm := Meta{Game: m.Game, Created: time.Now()}
		for _, k := range m.Marks {
			if k >= q.Start && k <= q.End {
				nm.Marks = append(nm.Marks, k-q.Start)
			}
		}
		writeMeta(out, nm)
		if st, e := os.Stat(out); e == nil {
			j.Bytes = st.Size()
		}
		j.Progress, j.Note, j.Item = 1, note, idOf(out)
	}()
	return j.ID, nil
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
		a = append(a, "-c:v", "libx264", "-preset", "fast", "-crf", "19", "-pix_fmt", "yuv420p")
		return "", j.run(dur, 0, 1, append(a, fin...)...)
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
