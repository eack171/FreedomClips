package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// build is stamped in by the release workflow; 0 means a build made by hand.
var build = "0"

const (
	repo      = "eack171/FreedomClips"
	assetExe  = "FreedomClips.exe"
	userAgent = "FreedomClips-Updater"
)

//go:embed ui/changelog.json
var changelog []byte

func buildNo() int { n, _ := strconv.Atoi(build); return n }
func versionName() string {
	if buildNo() == 0 {
		return "dev build"
	}
	return "build-" + build
}

// ---------- GitHub releases ----------

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}
type release struct {
	Tag    string  `json:"tag_name"`
	Assets []asset `json:"assets"`
}

func (r release) find(name string) *asset {
	for i := range r.Assets {
		if strings.EqualFold(r.Assets[i].Name, name) {
			return &r.Assets[i]
		}
	}
	return nil
}

var apiBase = "https://api.github.com"

func latestRelease() (rel release, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	q, _ := http.NewRequestWithContext(ctx, "GET", apiBase+"/repos/"+repo+"/releases/latest", nil)
	q.Header.Set("User-Agent", userAgent)
	q.Header.Set("Accept", "application/vnd.github+json")
	res, err := http.DefaultClient.Do(q)
	if err != nil {
		return rel, errors.New("GitHub couldn't be reached. Check your internet connection.")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 404:
		return rel, errors.New("No release has been published yet.")
	case res.StatusCode == 403 || res.StatusCode == 429:
		return rel, errors.New("GitHub is limiting checks from your connection. Try again in an hour.")
	case res.StatusCode != 200:
		return rel, fmt.Errorf("GitHub answered with error %d.", res.StatusCode)
	}
	return rel, json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&rel)
}

// fetch downloads one release file, reports progress (done, total, bytes per second) and checks GitHub's checksum.
func fetch(a *asset, to string, tell func(done, total int64, speed float64)) error {
	if a.Digest == "" || !strings.HasPrefix(a.Digest, "sha256:") {
		return errors.New("GitHub gave no checksum for the download, so it wasn't used.")
	}
	if !strings.HasPrefix(a.URL, "https://github.com/"+repo+"/") && apiBase == "https://api.github.com" {
		return errors.New("The download address isn't the Freedom Clips page.")
	}
	q, err := http.NewRequest("GET", a.URL, nil)
	if err != nil {
		return err
	}
	q.Header.Set("User-Agent", userAgent)
	res, err := http.DefaultClient.Do(q)
	if err != nil {
		return errors.New("The download couldn't start. Check your internet connection.")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("The download failed with error %d.", res.StatusCode)
	}
	f, err := os.Create(to)
	if err != nil {
		return errors.New("Can't write to " + filepath.Dir(to) + ". Move Freedom Clips to a folder you own, like Documents.")
	}
	sum := sha256.New()
	buf := make([]byte, 1<<17)
	var done, tick int64
	var speed float64
	last := time.Now()
	idle := time.AfterFunc(45*time.Second, func() { res.Body.Close() })
	defer idle.Stop()
	for {
		n, e := res.Body.Read(buf)
		if n > 0 {
			idle.Reset(45 * time.Second)
			sum.Write(buf[:n])
			if _, w := f.Write(buf[:n]); w != nil {
				f.Close()
				return errors.New("The drive is full or can't be written to.")
			}
			done += int64(n)
			tick += int64(n)
		}
		if d := time.Since(last); d > 400*time.Millisecond || e != nil {
			if s := float64(tick) / d.Seconds(); speed == 0 {
				speed = s
			} else {
				speed = speed*0.7 + s*0.3
			}
			tick, last = 0, time.Now()
			tell(done, a.Size, speed)
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			f.Close()
			return errors.New("The download was interrupted. Try again.")
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != strings.ToLower(a.Digest[7:]) {
		os.Remove(to)
		return errors.New("The download was damaged. Try again.")
	}
	return nil
}

// ---------- in-app updates ----------

type updState struct {
	Current   string    `json:"current"`
	Build     int       `json:"build"`
	Latest    int       `json:"latest"`
	Available bool      `json:"available"`
	Busy      bool      `json:"busy"`
	Status    string    `json:"status"`
	Progress  float64   `json:"progress"`
	Eta       int       `json:"eta"`
	Error     string    `json:"error"`
	Checked   time.Time `json:"checked"`
	NewFrom   int       `json:"newFrom"` // show What's new since this build
}

type updMemory struct {
	From    int       `json:"from"`
	Started time.Time `json:"started"`
	Restart float64   `json:"restart"` // how long restarting takes on this PC
	NewFrom int       `json:"newFrom"`
}

var upd struct {
	mu  sync.Mutex
	st  updState
	mem updMemory
	exe *asset
}

func updFile() string { return filepath.Join(dataDir, "update.json") }

func updInit() {
	upd.mu.Lock()
	defer upd.mu.Unlock()
	upd.st.Current, upd.st.Build = versionName(), buildNo()
	if b, err := os.ReadFile(updFile()); err == nil {
		json.Unmarshal(b, &upd.mem)
	}
	if m := &upd.mem; !m.Started.IsZero() {
		m.Restart = clampF(time.Since(m.Started).Seconds(), 2, 90)
		if buildNo() > m.From {
			m.NewFrom = m.From
		}
		m.Started = time.Time{}
		writeJSON(updFile(), m)
	}
	upd.st.NewFrom = upd.mem.NewFrom
	exe, _ := os.Executable()
	for _, n := range []string{"FreedomClips.old.exe", "FreedomClips.update.exe"} {
		os.Remove(filepath.Join(filepath.Dir(exe), n))
	}
}

func updInfo() updState { upd.mu.Lock(); defer upd.mu.Unlock(); return upd.st }
func updSeen() {
	upd.mu.Lock()
	defer upd.mu.Unlock()
	upd.mem.NewFrom, upd.st.NewFrom = 0, 0
	writeJSON(updFile(), upd.mem)
}

func updCheck() error {
	rel, err := latestRelease()
	upd.mu.Lock()
	defer upd.mu.Unlock()
	upd.st.Checked = time.Now()
	if err != nil {
		upd.st.Error = err.Error()
		return err
	}
	upd.st.Error = ""
	upd.st.Latest, _ = strconv.Atoi(strings.TrimPrefix(rel.Tag, "build-"))
	upd.exe = rel.find(assetExe)
	upd.st.Available = upd.exe != nil && upd.st.Latest > buildNo() && buildNo() > 0
	return nil
}

func updLoop() {
	time.Sleep(15 * time.Second)
	told, fails := 0, 0
	for {
		wait := time.Hour
		if cfg().AutoUpdateCheck {
			if updCheck() != nil {
				fails++
				wait = time.Duration(min(60, 2<<min(fails, 5))) * time.Minute
			} else {
				fails = 0
				if s := updInfo(); s.Available && s.Latest != told && !rec.State().On {
					told = s.Latest
					notify("A Freedom Clips update is ready", false)
				}
			}
		}
		time.Sleep(wait)
	}
}

func updApply() error {
	if rec.State().On || rec.State().Finishing {
		return errors.New("Stop recording first, then update.")
	}
	for _, j := range jobList() {
		if !j.Done {
			return errors.New("Wait for your exports to finish, then update.")
		}
	}
	upd.mu.Lock()
	a := upd.exe
	if upd.st.Busy || a == nil || !upd.st.Available {
		upd.mu.Unlock()
		return errors.New("There's no update to install right now.")
	}
	restart := upd.mem.Restart
	if restart == 0 {
		restart = 6
	}
	upd.st.Busy, upd.st.Error, upd.st.Status = true, "", "Downloading"
	upd.st.Progress, upd.st.Eta = 0, int(restart)+10
	upd.mu.Unlock()
	set := func(s string, p float64, eta float64) {
		upd.mu.Lock()
		upd.st.Status, upd.st.Progress, upd.st.Eta = s, p, int(eta+0.99)
		upd.mu.Unlock()
	}
	go func() {
		err := func() error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			dir := filepath.Dir(exe)
			in, old := filepath.Join(dir, "FreedomClips.update.exe"), filepath.Join(dir, "FreedomClips.old.exe")
			defer os.Remove(in)
			if err = fetch(a, in, func(d, t int64, sp float64) {
				if t > 0 && sp > 0 {
					set("Downloading", 85*float64(d)/float64(t), float64(t-d)/sp+restart+1)
				}
			}); err != nil {
				return err
			}
			set("Checking the download", 88, restart+1)
			if err = isOurs(in); err != nil {
				return err
			}
			if rec.State().On { // a game started while downloading
				return errors.New("A recording started, so the update was put off. Try again when it's done.")
			}
			set("Installing", 92, restart)
			os.Remove(old)
			if err = os.Rename(exe, old); err != nil {
				return errors.New("The old version couldn't be replaced. Move Freedom Clips to a folder you own, like Documents.")
			}
			if err = os.Rename(in, exe); err != nil {
				os.Rename(old, exe)
				return errors.New("The new version couldn't be put in place, so nothing was changed.")
			}
			set("Restarting", 96, restart)
			upd.mu.Lock()
			upd.mem.From, upd.mem.Started = buildNo(), time.Now()
			writeJSON(updFile(), upd.mem)
			upd.mu.Unlock()
			if err = exec.Command(exe, "--updated").Start(); err != nil {
				os.Rename(exe, in)
				os.Rename(old, exe)
				return errors.New("The new version wouldn't start, so the old one was put back.")
			}
			quitApp()
			return nil
		}()
		if err != nil {
			logf("update: %v", err)
			upd.mu.Lock()
			upd.st.Busy, upd.st.Status, upd.st.Error, upd.st.Progress = false, "", err.Error(), 0
			upd.mu.Unlock()
		}
	}()
	return nil
}

// isOurs refuses anything that isn't a Freedom Clips program.
func isOurs(path string) error {
	bad := errors.New("That file isn't a Freedom Clips build.")
	var zero windows.Handle
	n, err := windows.GetFileVersionInfoSize(path, &zero)
	if err != nil || n == 0 {
		return bad
	}
	b := make([]byte, n)
	if windows.GetFileVersionInfo(path, 0, n, unsafe.Pointer(&b[0])) != nil {
		return bad
	}
	for k, want := range map[string]string{"ProductName": "Freedom Clips", "CompanyName": "Eack171"} {
		var v *uint16
		var l uint32
		if windows.VerQueryValue(unsafe.Pointer(&b[0]), `\StringFileInfo\040904b0\`+k, unsafe.Pointer(&v), &l) != nil || v == nil || windows.UTF16PtrToString(v) != want {
			return bad
		}
	}
	return nil
}

// ---------- the video engine and noise filter, packed into this program by build.sh ----------

//go:embed pack/engine.zip
var enginePack []byte

type engineFile struct {
	name string
	size int64
	sum  string
}

var engineFiles = []engineFile{
	{"reactions.dll", 7484416, "78a645b1b833f0a69e227b692eb5fd73c35c6d115d03382368d80e263d540972"},
	{"hdrcap.exe", 90624, "a632a63fee1402dbaf631d1894dd9904ec6ed08dbd1dc0fc46caf24cd3373eef"},
	{"ffmpeg.exe", 99264000, "5af82a0d4fe2b9eae211b967332ea97edfc51c6b328ca35b827e73eac560dc0d"},
	{"clipnoise.dll", 21573632, "352a8e0deb68eb2f86e835e5430271b6c6cb6d00b5be63a1cbcd302319f46f63"},
}

type engineState struct {
	Ready    bool    `json:"ready"`
	Busy     bool    `json:"busy"`
	Progress float64 `json:"progress"`
	Eta      int     `json:"eta"`
	Error    string  `json:"error"`
}

var (
	engMu     sync.Mutex
	engSt     engineState
	engReady  atomic.Bool
	enginePos string
)

func engineInfo() engineState { engMu.Lock(); defer engMu.Unlock(); return engSt }

func engineDirs() []string {
	exe, _ := os.Executable()
	local, _ := os.UserCacheDir()
	return []string{filepath.Dir(exe), filepath.Join(local, appID, "engine")}
}

func engineStamp() (s string) {
	for _, f := range engineFiles {
		s += f.sum[:12]
	}
	return
}

func engineFind() bool {
	exe, _ := os.Executable()
next:
	for _, d := range engineDirs() {
		for _, f := range engineFiles {
			if st, err := os.Stat(filepath.Join(d, f.name)); err != nil || st.Size() != f.size {
				continue next
			}
		}
		if d != filepath.Dir(exe) { // our own unpacked copy has to come from this exact set
			if b, _ := os.ReadFile(filepath.Join(d, "version.txt")); string(b) != engineStamp() {
				continue
			}
		}
		ffPath, enginePos = filepath.Join(d, "ffmpeg.exe"), d
		engMu.Lock()
		engSt = engineState{Ready: true}
		engMu.Unlock()
		engReady.Store(true)
		return true
	}
	return false
}

// engineFetch unpacks the engine carried inside this program into the user's own app folder.
// It runs once, and again only when a new version carries a different engine.
func engineFetch() {
	engMu.Lock()
	if engSt.Busy || engSt.Ready {
		engMu.Unlock()
		return
	}
	engSt = engineState{Busy: true}
	engMu.Unlock()
	err := func() error {
		dir := engineDirs()[1]
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return errors.New("Can't write to " + dir + ".")
		}
		z, err := zip.NewReader(bytes.NewReader(enginePack), int64(len(enginePack)))
		if err != nil {
			return errors.New("This copy of Freedom Clips is damaged. Download it again.")
		}
		for i, f := range engineFiles {
			ok := false
			for _, e := range z.File {
				if e.Name == f.name {
					if err = unpack(e, filepath.Join(dir, f.name), f.sum); err != nil {
						return err
					}
					ok = true
				}
			}
			if !ok {
				return errors.New("This copy of Freedom Clips is damaged. Download it again.")
			}
			if i == len(engineFiles)-1 {
				if err = os.WriteFile(filepath.Join(dir, "version.txt"), []byte(engineStamp()), 0o644); err != nil {
					return err
				}
			}
			engMu.Lock()
			engSt.Progress = 100 * float64(i+1) / float64(len(engineFiles))
			engMu.Unlock()
		}
		return nil
	}()
	if err == nil && !engineFind() {
		err = errors.New("The video engine didn't install correctly. Try again.")
	}
	if err != nil {
		logf("engine: %v", err)
		engMu.Lock()
		engSt = engineState{Error: err.Error()}
		engMu.Unlock()
	}
}

func unpack(e *zip.File, to, want string) error {
	r, err := e.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.Create(to + ".part")
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(w, sum), r)
	w.Close()
	if err != nil || hex.EncodeToString(sum.Sum(nil)) != want {
		os.Remove(to + ".part")
		return errors.New("Unpacking " + e.Name + " failed. The drive may be full, or your antivirus may have blocked it.")
	}
	return os.Rename(to+".part", to)
}
