package main

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed ui
var uiFS embed.FS

var baseURL string

func startServer() error {
	addr := "127.0.0.1:0"
	b := make([]byte, 18)
	rand.Read(b)
	token := hex.EncodeToString(b)
	if t := os.Getenv("FREEDOMCLIPS_TEST"); t != "" { // used by the automated tests only
		addr, token = "127.0.0.1:"+t, "test"
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return err
	}
	host := ln.Addr().String()
	baseURL = "http://" + host + "/" + token + "/"
	mux := http.NewServeMux()
	routes(mux)
	h := http.StripPrefix("/"+token, mux)
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only this app's own window knows the token; other pages and programs get nothing.
		if r.Host != host || !strings.HasPrefix(r.URL.Path, "/"+token+"/") {
			http.Error(w, "not found", 404)
			return
		}
		if r.Method == "POST" && r.Header.Get("X-FreedomClips") != "1" {
			http.Error(w, "forbidden", 403)
			return
		}
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		h.ServeHTTP(w, r)
	}))
	return nil
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		w.WriteHeader(400)
		v = map[string]string{"error": err.Error()}
	} else if v == nil {
		v = map[string]bool{"ok": true}
	}
	json.NewEncoder(w).Encode(v)
}

func post[T any](mux *http.ServeMux, path string, f func(T) (any, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var q T
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q); err != nil {
			reply(w, nil, errors.New("Bad request."))
			return
		}
		v, err := f(q)
		reply(w, v, err)
	})
}

type idReq struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type none struct{}

func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := uiFS.ReadFile("ui/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:")
		w.Write(b)
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"rec": rec.State(), "jobs": jobList(), "hotkeys": hotkeyErrors(), "muted": micMuted.Load(), "notice": lastNotice(), "version": versionName(), "update": updInfo(), "engine": engineInfo()}, nil)
	})
	mux.HandleFunc("GET /library", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"items": library(), "clipBytes": dirSize(clipsDir()), "sessionBytes": dirSize(sessionsDir()), "free": freeSpace(cfg().SaveDir)}, nil)
	})
	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"config": cfg(), "mics": listMics(), "monitors": listMonitors()}, nil)
	})
	mux.HandleFunc("GET /apps", func(w http.ResponseWriter, r *http.Request) { reply(w, runningApps(), nil) })
	file := func(f func(string, *http.Request) (string, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p, err := itemPath(r.URL.Query().Get("id"))
			if err == nil {
				p, err = f(p, r)
			}
			if err != nil {
				http.Error(w, err.Error(), 404)
				return
			}
			fh, err := openShared(p)
			if err != nil {
				http.Error(w, "unavailable", 404)
				return
			}
			defer fh.Close()
			st, _ := fh.Stat()
			w.Header().Set("Content-Type", map[string]string{".mp4": "video/mp4", ".m4a": "audio/mp4", ".jpg": "image/jpeg", ".json": "application/json"}[strings.ToLower(filepath.Ext(p))])
			http.ServeContent(w, r, "", st.ModTime(), fh)
		}
	}
	mux.HandleFunc("GET /media", file(func(p string, r *http.Request) (string, error) { return p, nil }))
	mux.HandleFunc("GET /thumb", file(func(p string, r *http.Request) (string, error) { return thumb(p) }))
	mux.HandleFunc("GET /peaks", file(func(p string, r *http.Request) (string, error) { return peaks(p) }))
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, r *http.Request) {
		p, err := rec.liveFrame()
		if err != nil {
			http.Error(w, "none", 404)
			return
		}
		b, _ := os.ReadFile(p)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	})
	mux.HandleFunc("GET /mictest", func(w http.ResponseWriter, r *http.Request) { reply(w, mtest.state(), nil) })
	mux.HandleFunc("GET /mictest.wav", func(w http.ResponseWriter, r *http.Request) {
		lv := r.URL.Query().Get("level")
		b, err := mtest.wav(lv)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	})
	mux.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(filepath.Join(dataDir, "freedomclips.log"))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(b[max(0, len(b)-6000):])
	})
	mux.HandleFunc("GET /changelog", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(changelog)
	})
	flags, _ := fs.Sub(uiFS, "ui/flags")
	mux.Handle("GET /flags/", http.StripPrefix("/flags/", http.FileServerFS(flags)))
	mux.HandleFunc("GET /icon.png", func(w http.ResponseWriter, r *http.Request) {
		b, _ := uiFS.ReadFile("ui/icon.png")
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
	})
	post(mux, "/update/check", func(none) (any, error) { return nil, updCheck() })
	post(mux, "/update/apply", func(none) (any, error) { return nil, updApply() })
	post(mux, "/update/seen", func(none) (any, error) { updSeen(); return nil, nil })
	post(mux, "/engine/retry", func(none) (any, error) { go engineFetch(); return nil, nil })
	post(mux, "/mictest", func(none) (any, error) { return nil, mtest.start() })
	post(mux, "/mute", func(q struct {
		On bool `json:"on"`
	}) (any, error) {
		micMuted.Store(q.On)
		return nil, nil
	})
	post(mux, "/fav", func(q struct {
		ID string `json:"id"`
		On bool   `json:"on"`
	}) (any, error) {
		p, err := itemPath(q.ID)
		if err != nil {
			return nil, err
		}
		m := readMeta(p)
		if m.Created.IsZero() {
			if st, e := os.Stat(p); e == nil {
				m.Created = st.ModTime()
			}
		}
		m.Fav = q.On
		writeMeta(p, m)
		return nil, nil
	})
	post(mux, "/frame", func(q struct {
		ID string  `json:"id"`
		At float64 `json:"at"`
	}) (any, error) {
		p, err := itemPath(q.ID)
		if err != nil {
			return nil, err
		}
		o, err := saveFrame(p, q.At)
		if err != nil {
			return nil, err
		}
		if cfg().AutoCopy {
			copyFile(o)
		}
		return map[string]string{"name": filepath.Base(o)}, nil
	})
	mux.HandleFunc("GET /track", file(func(p string, r *http.Request) (string, error) {
		n, err := strconv.Atoi(r.URL.Query().Get("n"))
		if err != nil || n < 0 || n > 3 {
			return "", errors.New("bad track")
		}
		if n == 3 && r.URL.Query().Get("clean") == "1" {
			return cleanTrackFile(p)
		}
		return trackFile(p, n)
	}))
	post(mux, "/buffer", func(q struct {
		On bool `json:"on"`
	}) (any, error) {
		if q.On {
			err := manualStart(false)
			rec.mu.Lock()
			rec.keepBuffer = true
			rec.mu.Unlock()
			return nil, err
		}
		manualStop()
		return nil, nil
	})
	post(mux, "/session", func(q struct {
		On bool `json:"on"`
	}) (any, error) {
		if q.On {
			return nil, manualStart(true)
		}
		rec.EndSession()
		return nil, nil
	})
	post(mux, "/clip", func(none) (any, error) {
		p, err := rec.SaveClip(float64(cfg().ClipSeconds))
		if err != nil {
			return nil, err
		}
		if cfg().AutoCopy {
			copyFile(p)
		}
		return map[string]string{"id": idOf(p)}, nil
	})
	post(mux, "/mark", func(none) (any, error) { return nil, rec.Bookmark() })
	post(mux, "/config", func(c Config) (any, error) {
		old := cfg()
		c.sanitize()
		if err := os.MkdirAll(c.SaveDir, 0o755); err != nil {
			return nil, errors.New("Can't use that folder.")
		}
		if err := saveConfig(c); err != nil {
			return nil, errors.New("Settings couldn't be saved.")
		}
		if c.HotClip != old.HotClip || c.HotMark != old.HotMark || c.HotRec != old.HotRec || c.HotLong != old.HotLong || c.HotMute != old.HotMute {
			rebindHotkeys()
		}
		if c.StartWithWindows != old.StartWithWindows {
			setAutostart(c.StartWithWindows)
		}
		return cfg(), nil
	})
	post(mux, "/rename", func(q idReq) (any, error) {
		id, err := renameItem(q.ID, q.Name)
		return map[string]string{"id": id}, err
	})
	post(mux, "/delete", func(q idReq) (any, error) {
		p, err := itemPath(q.ID)
		if err != nil {
			return nil, err
		}
		if err := recycle(p); err != nil {
			return nil, err
		}
		dropSide(p)
		return nil, nil
	})
	post(mux, "/reveal", func(q idReq) (any, error) {
		p, err := itemPath(q.ID)
		if err == nil {
			reveal(p)
		}
		return nil, err
	})
	post(mux, "/copy", func(q idReq) (any, error) {
		p, err := itemPath(q.ID)
		if err != nil {
			return nil, err
		}
		return nil, copyFile(p)
	})
	post(mux, "/export", func(q ExportReq) (any, error) {
		n, err := startExport(q)
		return map[string]int{"job": n}, err
	})
	post(mux, "/reel", func(q ReelReq) (any, error) {
		n, err := startReel(q)
		return map[string]int{"job": n}, err
	})
	egg := filepath.Join(dataDir, "picture.bin")
	mux.HandleFunc("GET /egg", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(egg)
		if err != nil {
			http.Error(w, "none", 404)
			return
		}
		w.Header().Set("Content-Type", http.DetectContentType(b))
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	})
	mux.HandleFunc("POST /egg", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 20<<20))
		if err != nil {
			reply(w, nil, errors.New("That picture is over 20 MB."))
			return
		}
		switch http.DetectContentType(b) {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			reply(w, nil, os.WriteFile(egg, b, 0o644))
		default:
			if len(b) == 0 { // back to the default
				os.Remove(egg)
				reply(w, nil, nil)
				return
			}
			reply(w, nil, errors.New("Pick a PNG, JPG, GIF or WebP picture."))
		}
	})
	post(mux, "/cancel", func(q struct {
		Job int `json:"job"`
	}) (any, error) {
		jobMu.Lock()
		defer jobMu.Unlock()
		for _, j := range jobs {
			if j.ID == q.Job && !j.Done {
				j.stopped = true
				if j.kill != nil {
					j.kill()
				}
			}
		}
		return nil, nil
	})
	post(mux, "/pickfolder", func(none) (any, error) { return map[string]string{"path": pickFolder()}, nil })
	post(mux, "/movefolder", func(q struct {
		Path string `json:"path"`
	}) (any, error) {
		n, err := moveRecordings(q.Path)
		return map[string]int{"left": n}, err
	})
	post(mux, "/openfolder", func(none) (any, error) { os.MkdirAll(cfg().SaveDir, 0o755); openPath(cfg().SaveDir); return nil, nil })
	post(mux, "/quit", func(none) (any, error) { go quitApp(); return nil, nil })
}
