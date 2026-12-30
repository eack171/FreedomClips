package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	appName = "Freedom Clips" // shown to people
	appID   = "FreedomClips"  // folders, registry
)

type GameEntry struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type Config struct {
	SaveDir          string      `json:"saveDir"`
	ClipSeconds      int         `json:"clipSeconds"`
	Res              int         `json:"res"` // target height, 0 = match monitor
	FPS              int         `json:"fps"`
	Quality          string      `json:"quality"`
	Monitor          int         `json:"monitor"` // -1 = the one the game is on
	Cursor           bool        `json:"cursor"`
	MicOn            bool        `json:"micOn"`
	MicID            string      `json:"micId"`
	GameGain         float64     `json:"gameGain"`
	OtherGain        float64     `json:"otherGain"`
	MicGain          float64     `json:"micGain"`
	AudioOffsetMs    int         `json:"audioOffsetMs"`
	AutoStart        bool        `json:"autoStart"`
	AutoSession      bool        `json:"autoSession"`
	Sound            bool        `json:"sound"`
	Overlay          bool        `json:"overlay"`
	HotClip          string      `json:"hotClip"`
	HotRec           string      `json:"hotRec"`
	HotMark          string      `json:"hotMark"`
	StartWithWindows bool        `json:"startWithWindows"`
	Games            []GameEntry `json:"games"`
	Ignored          []string    `json:"ignored"`
	DiscordMB        int         `json:"discordMB"`
	HotLong          string      `json:"hotLong"`
	LongSeconds      int         `json:"longSeconds"`
	HotMute          string      `json:"hotMute"`
	MicNoise         string      `json:"micNoise"` // off, low, medium, high
	MicLevel         bool        `json:"micLevel"`
	SessionCapGB     int         `json:"sessionCapGB"` // 0 = keep everything
	Look             Look        `json:"look"`
	AutoUpdateCheck  bool        `json:"autoUpdateCheck"`
	AutoCopy         bool        `json:"autoCopy"`
	GameOnly         bool        `json:"gameOnly"`    // pause whenever something else is in front of the game
	HDRGain          float64     `json:"hdrGain"`     // brightness of HDR games in recordings
	ExportGPU        bool        `json:"exportGPU"`   // make exports with the graphics card when it can
	React            string      `json:"react"`       // off, mark, clip, only (reactions and nothing else)
	ReactSens        string      `json:"reactSens"`   // low, medium, high
	ReactBefore      int         `json:"reactBefore"` // seconds kept before and after a reaction
	ReactAfter       int         `json:"reactAfter"`
	SetupDone        bool        `json:"setupDone"`
}

func defaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{SaveDir: filepath.Join(home, "Videos", appName), ClipSeconds: 30, Res: 1080, FPS: 60, Quality: "standard",
		Monitor: -1, Cursor: true, MicOn: true, GameGain: 1, OtherGain: 1, MicGain: 1, AutoStart: true, AutoSession: true,
		Sound: true, Overlay: true, HotClip: "Alt+F8", HotRec: "Alt+F9", HotMark: "Alt+F7", DiscordMB: 10, HotLong: "Alt+Shift+F8", LongSeconds: 120, HotMute: "Alt+F6", MicNoise: "high", AutoUpdateCheck: true, React: "off", ReactSens: "medium", ReactBefore: 15, ReactAfter: 6, GameOnly: true, HDRGain: 1, ExportGPU: true, Look: Look{Preset: "freedom", Custom: []Preset{}},
		Games: []GameEntry{}, Ignored: []string{}}
}

func clampF(v, lo, hi float64) float64 { return max(lo, min(hi, v)) }

func (c *Config) sanitize() {
	d := defaultConfig()
	if !filepath.IsAbs(c.SaveDir) {
		c.SaveDir = d.SaveDir
	}
	c.ClipSeconds = max(5, min(600, c.ClipSeconds))
	if c.Res != 0 && c.Res != 720 && c.Res != 1080 && c.Res != 1440 && c.Res != 2160 {
		c.Res = 1080
	}
	if c.FPS != 30 && c.FPS != 60 && c.FPS != 120 {
		c.FPS = 60
	}
	if c.Quality != "low" && c.Quality != "high" {
		c.Quality = "standard"
	}
	c.GameGain, c.OtherGain, c.MicGain = clampF(c.GameGain, 0, 3), clampF(c.OtherGain, 0, 3), clampF(c.MicGain, 0, 3)
	if c.React != "mark" && c.React != "clip" && c.React != "only" {
		c.React = "off"
	}
	if c.ReactSens != "low" && c.ReactSens != "high" {
		c.ReactSens = "medium"
	}
	c.ReactBefore, c.ReactAfter = max(3, min(60, c.ReactBefore)), max(2, min(30, c.ReactAfter))
	c.HDRGain = clampF(c.HDRGain, 0.4, 2.5)
	c.AudioOffsetMs = max(-1000, min(1000, c.AudioOffsetMs))
	c.DiscordMB = max(3, min(500, c.DiscordMB))
	c.LongSeconds = max(30, min(900, c.LongSeconds))
	c.SessionCapGB = max(0, min(20000, c.SessionCapGB))
	if c.MicNoise != "off" && c.MicNoise != "low" && c.MicNoise != "medium" {
		c.MicNoise = "high"
	}
	c.Look.sanitize()
	if c.Games == nil {
		c.Games = []GameEntry{}
	}
	if c.Ignored == nil {
		c.Ignored = []string{}
	}
}

var (
	cfgMu   sync.Mutex
	cfgVal  Config
	dataDir string // settings, log
)

func cfg() Config { cfgMu.Lock(); defer cfgMu.Unlock(); return cfgVal }

func loadConfig() {
	c := defaultConfig()
	if b, err := os.ReadFile(filepath.Join(dataDir, "config.json")); err == nil {
		if json.Unmarshal(b, &c) != nil {
			os.Rename(filepath.Join(dataDir, "config.json"), filepath.Join(dataDir, "config.damaged.json"))
			c = defaultConfig()
		}
	}
	c.sanitize()
	cfgMu.Lock()
	cfgVal = c
	cfgMu.Unlock()
}

func saveConfig(c Config) error {
	c.sanitize()
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfgVal = c
	return writeJSON(filepath.Join(dataDir, "config.json"), c)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// ---------- themes ----------

// Preset is one of the user's own themes. The built-in ones live in the window's code and are locked.
type Preset struct {
	Name   string            `json:"name"`
	Header string            `json:"header"`
	Colors map[string]string `json:"colors"`
}

type Look struct {
	Preset string   `json:"preset"` // freedom, betsy, gadsden, gold, a250, plain or custom:Name
	Custom []Preset `json:"custom"`
}

var (
	builtIn = map[string]string{"freedom": "#0f1115", "betsy": "#0e1420", "gadsden": "#12110c", "gold": "#0b0a07", "a250": "#0c1220", "plain": "#0f1115"}
	headers = map[string]bool{"stars": true, "betsy": true, "gadsden": true, "gold": true, "a250": true, "plain": true}
	reColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	reKey   = regexp.MustCompile(`^[a-zA-Z0-9]{1,16}$`)
)

func (l *Look) sanitize() {
	ok := []Preset{}
	seen := map[string]bool{}
	for _, p := range l.Custom {
		p.Name = strings.TrimSpace(p.Name)
		if n := len([]rune(p.Name)); n == 0 || n > 30 || seen[p.Name] || len(ok) >= 20 {
			continue
		}
		seen[p.Name] = true
		if !headers[p.Header] {
			p.Header = "stars"
		}
		c := map[string]string{}
		for k, v := range p.Colors {
			if reKey.MatchString(k) && reColor.MatchString(v) && len(c) < 20 {
				c[k] = v
			}
		}
		p.Colors = c
		ok = append(ok, p)
	}
	l.Custom = ok
	if n, own := strings.CutPrefix(l.Preset, "custom:"); own && seen[n] {
		return
	}
	if _, known := builtIn[l.Preset]; !known {
		l.Preset = "freedom"
	}
}

func (l Look) background() string {
	if n, own := strings.CutPrefix(l.Preset, "custom:"); own {
		for _, p := range l.Custom {
			if p.Name == n && p.Colors["bg"] != "" {
				return p.Colors["bg"]
			}
		}
	}
	if c := builtIn[l.Preset]; c != "" {
		return c
	}
	return builtIn["freedom"]
}
