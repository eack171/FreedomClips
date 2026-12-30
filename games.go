package main

import (
	"path/filepath"
	"strings"
	"time"
)

// Folders that game stores install into. The part right after the marker is the game's own folder.
var storeDirs = []string{`\steamapps\common\`, `\epic games\`, `\gog games\`, `\gog galaxy\games\`, `\riot games\`, `\ea games\`, `\origin games\`, `\ubisoft game launcher\games\`, `\xboxgames\`, `\rockstar games\`}

var notGames = []string{"wallpaper_engine", "steamvr", "steamworks shared", "soundpad", "launcher", "riot client", "borderless gaming", "directxredist", "obs studio", "blender", "aseprite", "social club"}

func matchGame(path, title string, c Config) (string, bool) {
	l := strings.ToLower(filepath.ToSlash(path))
	l = strings.ReplaceAll(l, "/", `\`)
	for _, i := range c.Ignored {
		if strings.EqualFold(i, path) {
			return "", false
		}
	}
	for _, g := range c.Games {
		if strings.EqualFold(g.Path, path) {
			return g.Name, true
		}
	}
	for _, d := range storeDirs {
		i := strings.Index(l, d)
		if i < 0 {
			continue
		}
		rest := path[i+len(d):]
		name, _, ok := strings.Cut(rest, `\`)
		if !ok {
			return "", false
		}
		for _, n := range notGames {
			if strings.EqualFold(name, n) || (n == "launcher" && strings.EqualFold(name, "launcher")) {
				return "", false
			}
		}
		if strings.Contains(l, "crashhandler") || strings.Contains(l, "crashreport") {
			return "", false
		}
		return name, true
	}
	base := l[strings.LastIndex(l, `\`)+1:]
	if (base == "javaw.exe" && strings.HasPrefix(title, "Minecraft")) || base == "minecraft.windows.exe" {
		return "Minecraft", true
	}
	if base == "robloxplayerbeta.exe" {
		return "Roblox", true
	}
	return "", false
}

// watchGames starts recording when a game comes to the front and stops once it closes.
func watchGames() {
	var gonePid uint32
	var goneAt time.Time
	var declined uint32 // the user stopped recording this running game by hand
	for {
		time.Sleep(1500 * time.Millisecond)
		if !engReady.Load() || updInfo().Busy {
			continue
		}
		c := cfg()
		h, _, _ := pGetForegroundWindow.Call()
		pid := uint32(0)
		name, isGame := "", false
		if h != 0 {
			if pid = windowPid(h); pid != 0 {
				if path := exePath(pid); path != "" {
					name, isGame = matchGame(path, windowTitle(h), c)
				}
			}
		}
		st := rec.State()
		cur := rec.pidNow()
		if d := manualStopped.Swap(0); d != 0 {
			declined = d
		}
		if declined != 0 && !alive(declined) {
			declined = 0
		}
		if isGame {
			if st.On && pid != cur {
				rec.Start(false, name, pid, false) // point game audio at it
			} else if !st.On && c.AutoStart && pid != declined {
				if err := rec.Start(true, name, pid, c.AutoSession && c.React != "only"); err == nil {
					what := "Clips ready"
					if c.React == "only" {
						what = "Listening for reactions"
					} else if c.AutoSession {
						what = "Recording " + name
					}
					notify(what, false)
				} else {
					notify(err.Error(), false)
					declined = pid // don't retry in a loop
				}
			}
			gonePid = 0
			continue
		}
		if st.On && cur != 0 && !alive(cur) {
			if gonePid != cur {
				gonePid, goneAt = cur, time.Now()
			} else if time.Since(goneAt) > 6*time.Second { // launchers hand over to the real game
				gonePid = 0
				rec.mu.Lock()
				auto := rec.auto
				if !auto {
					rec.pid, rec.game = 0, ""
					if rec.audio != nil {
						rec.audio.setGame(0)
					}
				}
				rec.mu.Unlock()
				if auto {
					rec.Stop()
				}
			}
		}
	}
}
