package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

var (
	scanMu      sync.Mutex
	scanRunning bool
)

const defaultLayout = `{
  "version": 1,
  "sidebar": [
    {"id":"home","label":"Home","icon":"home","route":"/","order":10},
    {"id":"explore","label":"Explore","icon":"compass","route":"/explore","order":15},
    {"id":"catalog","label":"Catalog","icon":"search","route":"/catalog","order":16},
    {"id":"library","label":"Library","icon":"grid","route":"/library","order":20},
    {"id":"people","label":"People","icon":"person","route":"/people","order":22},
    {"id":"tags","label":"Tags","icon":"tag","route":"/tags","order":30},
    {"id":"tasks","label":"Tasks","icon":"list","route":"/tasks","order":80},
    {"id":"trash","label":"Trash","icon":"trash","route":"/trash","order":85},
    {"id":"sources","label":"Sources","icon":"rss","route":"/sources","order":70},
    {"id":"device","label":"Device","icon":"sliders","route":"/device","order":90}
  ],
  "density": "comfortable"
}`

func profileOf(r *http.Request) string {
	p := r.Header.Get("X-Nuitelle-Profile")
	if p == "" {
		p = r.Header.Get("X-Vela-Profile")
	}
	if p == "" {
		return "default"
	}
	return p
}

var (
	loginMu    sync.Mutex
	loginFails = map[string]struct {
		count int
		until time.Time
	}{}
)

func checkLoginRate(ip string) bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	st, ok := loginFails[ip]
	if ok && time.Now().Before(st.until) {
		return false
	}
	return true
}

func noteLoginFailure(ip string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	st := loginFails[ip]
	st.count++
	if st.count >= 5 {
		st.count = 0
		st.until = time.Now().Add(5 * time.Minute)
	}
	loginFails[ip] = st
}

func clearLoginFailures(ip string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	delete(loginFails, ip)
}

type mediaJobStatus struct {
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
}

// Keep finished results available to polling clients, but only running jobs
// block another request for the same item.
func startMediaJob(jobs *sync.Map, id string, run func() error) bool {
	running := mediaJobStatus{Running: true}
	if prev, loaded := jobs.LoadOrStore(id, running); loaded {
		if prev.(mediaJobStatus).Running || !jobs.CompareAndSwap(id, prev, running) {
			return false
		}
	}
	go func() {
		var status mediaJobStatus
		if err := run(); err != nil {
			status.Error = err.Error()
		}
		jobs.Store(id, status)
	}()
	return true
}

// buildMux registers every route. Tests drive it directly with httptest.
func buildMux(cfg *Config, st *Store) *http.ServeMux {
	if cfg.PasswordHash != "" && cfg.SessionKey == "" {
		cfg.SessionKey = newSessionKey()
	}
	mux := http.NewServeMux()
	registerPeopleRoutes(mux, cfg, st)

	mux.HandleFunc("GET /api/auth-info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"password": cfg.PasswordHash != "", "totp": cfg.TotpSecret != ""})
	})

	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip == "" {
			ip = r.RemoteAddr
		}
		if !checkLoginRate(ip) {
			writeJSON(w, 429, map[string]string{"error": "too many attempts"})
			return
		}
		var body struct {
			Password string `json:"password"`
			Code     string `json:"code"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		if !checkPassword(cfg.PasswordHash, body.Password) {
			noteLoginFailure(ip)
			writeJSON(w, 401, map[string]string{"error": "wrong password"})
			return
		}
		if cfg.TotpSecret != "" && !verifyTOTP(cfg.TotpSecret, body.Code) {
			noteLoginFailure(ip)
			writeJSON(w, 401, map[string]string{"error": "wrong code"})
			return
		}
		clearLoginFailures(ip)
		setSessionCookie(w, cfg)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		clearSessionCookie(w)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		scanMu.Lock()
		running := scanRunning
		scanMu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "version": version, "scanning": running})
	})

	mux.HandleFunc("GET /api/home", func(w http.ResponseWriter, r *http.Request) {
		data, err := st.Home(profileOf(r))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, data)
	})

	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, st.Stats())
	})

	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, r *http.Request) {
		tags, err := st.Tags()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"tags": tags})
	})

	mux.HandleFunc("GET /api/media", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		tag := r.URL.Query().Get("tag")
		sort := r.URL.Query().Get("sort")
		person := r.URL.Query().Get("person")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		items, total, err := st.ListFiltered(MediaFilter{Q: q, Tag: tag, Person: person, Profile: profileOf(r), Sort: sort, Limit: limit, Offset: offset})
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		for i := range items {
			items[i].Favorite = st.IsFavorite(items[i].ID, profileOf(r))
		}
		writeJSON(w, 200, map[string]any{"items": items, "total": total})
	})

	mux.HandleFunc("GET /api/media/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		people, _ := st.PeopleForMedia(m.ID)
		writeJSON(w, 200, map[string]any{"item": m, "people": people, "position_ms": st.Progress(m.ID, profileOf(r)), "favorite": st.IsFavorite(m.ID, profileOf(r))})
	})

	mux.HandleFunc("GET /api/media/{id}/hls/{file...}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		name := r.PathValue("file")
		if name == "" {
			name = "index.m3u8"
		}
		height, _ := strconv.Atoi(r.URL.Query().Get("height"))
		playlist, err := StartHLS(cfg, st, id, height)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if name == "index.m3u8" {
			if !WaitForHLS(playlist, 25*time.Second) {
				http.Error(w, "hls not ready", http.StatusServiceUnavailable)
				return
			}
		}
		full, ok := ServeHLSPath(cfg, id, name, height)
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch strings.ToLower(filepath.Ext(full)) {
		case ".m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-cache")
			if height > 0 {
				// Relative URLs do not inherit the playlist's height query.
				data, err := os.ReadFile(full)
				if err != nil {
					http.NotFound(w, r)
					return
				}
				q := "?height=" + strconv.Itoa(height)
				playlist := strings.NewReplacer("init.mp4", "init.mp4"+q, ".m4s", ".m4s"+q).Replace(string(data))
				http.ServeContent(w, r, name, time.Time{}, strings.NewReader(playlist))
				return
			}
		case ".m4s":
			w.Header().Set("Content-Type", "video/iso.segment")
			w.Header().Set("Cache-Control", "public, max-age=86400")
		case ".mp4":
			w.Header().Set("Content-Type", "video/mp4")
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		http.ServeFile(w, r, full)
	})

	mux.HandleFunc("GET /api/media/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil || m.Trashed {
			http.NotFound(w, r)
			return
		}
		if !allowedPath(cfg, m.Path) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f, err := os.Open(m.Path)
		if err != nil {
			http.Error(w, "cannot open media", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.Error(w, "cannot stat media", http.StatusInternalServerError)
			return
		}
		ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(m.Path)))
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", m.Title+filepath.Ext(m.Path)))
		} else {
			w.Header().Set("Content-Disposition", "inline")
		}
		http.ServeContent(w, r, m.Title, info.ModTime(), f)
	})

	mux.HandleFunc("GET /api/media/{id}/preview.mp4", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		m, err := st.Get(id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		out := previewPath(cfg, id)
		if _, err := os.Stat(out); err != nil {
			select {
			case previewSem <- struct{}{}:
				_ = os.MkdirAll(filepath.Dir(out), 0o700)
				bin, e := exec.LookPath("ffmpeg")
				if e == nil {
					at := float64(m.DurationMs) / 1000 * 0.2
					if at < 0 {
						at = 0
					}
					cmd := exec.Command(bin, "-v", "error", "-y", "-ss", fmt.Sprintf("%.2f", at), "-i", m.Path,
						"-t", "6", "-vf", "scale=-2:480", "-an", "-c:v", "libx264", "-preset", "veryfast", "-crf", "27",
						"-movflags", "+faststart", out)
					_ = cmd.Run()
				}
				<-previewSem
			case <-time.After(10 * time.Second):
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if _, err := os.Stat(out); err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, out)
	})

	mux.HandleFunc("GET /api/media/{id}/cover", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		at := m.CoverMs
		if q := r.URL.Query().Get("t"); q != "" {
			var f float64
			if _, err := fmt.Sscanf(q, "%f", &f); err == nil {
				at = int64(f * 1000)
			}
		}
		if at == 0 {
			if local := LocalPoster(m); local != "" {
				w.Header().Set("Cache-Control", "public, max-age=3600")
				http.ServeFile(w, r, local)
				return
			}
		}
		path := filepath.Join(cfg.CoverDir, fmt.Sprintf("%s_%d.jpg", m.ID, at))
		if _, err := os.Stat(path); err != nil {
			select {
			case coverSem <- struct{}{}:
				err := makeCoverAt(cfg, m, at)
				<-coverSem
				if err != nil {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			case <-time.After(8 * time.Second):
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, path)
	})

	mux.HandleFunc("GET /api/media/{id}/frames", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		n := 8
		if v, err := strconv.Atoi(r.URL.Query().Get("count")); err == nil && v >= 2 && v <= 20 {
			n = v
		}
		dir := filepath.Join(cfg.CoverDir, "frames")
		_ = os.MkdirAll(dir, 0o700)
		var out []map[string]any
		for i := 1; i <= n; i++ {
			at := int64(float64(m.DurationMs) * float64(i) / float64(n+1))
			fp := filepath.Join(dir, fmt.Sprintf("%s_%d.jpg", m.ID, at))
			if _, err := os.Stat(fp); err != nil {
				if err := makeCoverAt(cfg, m, at); err != nil {
					continue
				}
			}
			out = append(out, map[string]any{"t_ms": at, "url": "/api/media/" + m.ID + "/cover?t=" + fmt.Sprintf("%.2f", float64(at)/1000)})
		}
		writeJSON(w, 200, map[string]any{"frames": out})
	})

	mux.HandleFunc("POST /api/media/{id}/cover", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TMs int64 `json:"t_ms"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		if err := st.SetCoverMs(r.PathValue("id"), body.TMs); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/media/{id}/tags", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Add    []string `json:"add"`
			Remove []string `json:"remove"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		id := r.PathValue("id")
		if _, err := st.Get(id); err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		if err := st.AddTags(id, body.Add); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		for _, n := range body.Remove {
			_ = st.RemoveTag(id, n)
		}
		m, _ := st.Get(id)
		writeJSON(w, 200, map[string]any{"item": m})
	})

	mux.HandleFunc("POST /api/media/{id}/progress", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PositionMs int64 `json:"position_ms"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		if err := st.SetProgress(r.PathValue("id"), profileOf(r), body.PositionMs); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/media/{id}/trash", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		if err := trashMedia(cfg, st, m); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/media/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		if err := restoreMedia(st, m); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		scanMu.Lock()
		if scanRunning {
			scanMu.Unlock()
			writeJSON(w, 200, map[string]bool{"started": false, "running": true})
			return
		}
		scanRunning = true
		scanMu.Unlock()
		var body struct {
			Full bool `json:"full"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		go func() {
			defer func() {
				scanMu.Lock()
				scanRunning = false
				scanMu.Unlock()
			}()
			for _, root := range cfg.Roots {
				_, _ = ScanRoot(st, root, body.Full)
			}
			_ = st.RebuildFTS()
		}()
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	var subsJobs sync.Map

	var visionJobs sync.Map

	var batchMu sync.Mutex
	var batchCancel context.CancelFunc
	var batchJob map[string]any

	mux.HandleFunc("GET /api/suggestions", func(w http.ResponseWriter, r *http.Request) {
		items, err := st.PendingSuggestions(300)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]any{"items": items}
		batchMu.Lock()
		if batchJob != nil {
			out["job"] = batchJob
		}
		batchMu.Unlock()
		writeJSON(w, 200, out)
	})

	mux.HandleFunc("POST /api/ai/tag-batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs    []string `json:"ids"`
			Folder string   `json:"folder"`
			Model  string   `json:"model"`
			Frames int      `json:"frames"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		ids := body.IDs
		if len(ids) == 0 && body.Folder != "" {
			ids, _ = st.MediaIDsUnder(body.Folder)
		}
		if len(ids) == 0 {
			writeJSON(w, 400, map[string]string{"error": "no media"})
			return
		}
		batchMu.Lock()
		if batchCancel != nil {
			batchMu.Unlock()
			writeJSON(w, 200, map[string]any{"started": false, "running": true})
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		batchCancel = cancel
		batchJob = map[string]any{"running": true, "total": len(ids), "done": 0}
		batchMu.Unlock()
		if err := st.StartJob("batch", "batch", "", len(ids)); err != nil {
			batchMu.Lock()
			cancel()
			batchCancel, batchJob = nil, nil
			batchMu.Unlock()
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		go func(ids []string) {
			done, failed := TagBatch(ctx, cfg, st, ids, body.Model, body.Frames, func(n int) {
				st.UpdateJob("batch", float64(n)/float64(len(ids)))
				batchMu.Lock()
				batchJob = map[string]any{"running": true, "total": len(ids), "done": n}
				batchMu.Unlock()
			})
			batchMu.Lock()
			defer batchMu.Unlock()
			state := "done"
			if ctx.Err() != nil {
				state = "cancelled"
			}
			st.FinishJob("batch", state, "")
			cancel()
			batchCancel = nil
			batchJob = map[string]any{"running": false, "total": len(ids), "done": done, "failed": failed}
		}(ids)
		writeJSON(w, 200, map[string]any{"started": true, "total": len(ids)})
	})

	mux.HandleFunc("GET /api/export", func(w http.ResponseWriter, r *http.Request) {
		b, err := st.ExportAll()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		data, _ := json.MarshalIndent(b, "", "  ")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", "attachment; filename=nuitelle-backup.json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(data)
	})

	mux.HandleFunc("POST /api/import", func(w http.ResponseWriter, r *http.Request) {
		var b Backup
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&b); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		ms, ps, err := st.ImportAll(&b)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if b.Layout != "" {
			_ = st.SetLayout(b.Layout)
		}
		writeJSON(w, 200, map[string]any{"media": ms, "playlists": ps})
	})

	mux.HandleFunc("POST /api/subtitles/batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs    []string `json:"ids"`
			Target string   `json:"target"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || len(body.IDs) == 0 || body.Target == "" {
			writeJSON(w, 400, map[string]string{"error": "ids and target required"})
			return
		}
		st.StartJob("subtitles", "subtitles", "", len(body.IDs))
		go func() {
			done, failed := 0, 0
			for _, id := range body.IDs {
				if _, err := TranslateMediaSubtitle(cfg, st, id, body.Target); err != nil {
					failed++
				} else {
					done++
				}
				st.UpdateJob("subtitles", float64(done+failed)/float64(len(body.IDs)))
			}
			st.FinishJob("subtitles", "done", fmt.Sprintf("%d ok, %d failed", done, failed))
		}()
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	mux.HandleFunc("POST /api/transcode", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs    []string `json:"ids"`
			Height int      `json:"height"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || len(body.IDs) == 0 {
			writeJSON(w, 400, map[string]string{"error": "ids required"})
			return
		}
		if body.Height == 0 {
			body.Height = 720
		}
		st.StartJob("transcode", "transcode", "", len(body.IDs))
		go func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done, failed := TranscodeBatch(ctx, cfg, st, body.IDs, body.Height, func(n int) {
				st.UpdateJob("transcode", float64(n)/float64(len(body.IDs)))
			})
			for _, root := range cfg.Roots {
				_, _ = ScanRoot(st, root, false)
			}
			_ = st.RebuildFTS()
			st.FinishJob("transcode", "done", fmt.Sprintf("%d ok, %d failed", done, failed))
		}()
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	mux.HandleFunc("POST /api/ingest", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil || body.URL == "" {
			writeJSON(w, 400, map[string]string{"error": "url required"})
			return
		}
		st.StartJob("ingest", "ingest", "", 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			path, err := IngestURL(ctx, cfg, body.URL)
			if err != nil {
				st.FinishJob("ingest", "error", err.Error())
				return
			}
			_, _ = ScanRoot(st, filepath.Dir(path), false)
			_ = st.RebuildFTS()
			st.FinishJob("ingest", "done", "")
		}()
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	mux.HandleFunc("POST /api/media/{id}/subtitle-fetch", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		saved := 0
		for _, p := range activePlugins {
			lang, srt, err := p.Subtitle(m.Title, m.Path)
			if err != nil || srt == "" {
				continue
			}
			if _, err := saveSubtitle(cfg, st, m.ID, lang, "plugin", srt, p.ID); err == nil {
				saved++
			}
		}
		writeJSON(w, 200, map[string]int{"saved": saved})
	})

	mux.HandleFunc("POST /api/media/{id}/metadata-fetch", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		applied := map[string]any{}
		for _, p := range activePlugins {
			title, tags, err := p.Metadata(m.Title, m.Path)
			if err != nil || (title == "" && len(tags) == 0) {
				continue
			}
			if title != "" && title != m.Title {
				_ = st.UpdateTitle(m.ID, title)
				applied["title"] = title
			}
			if len(tags) > 0 {
				_ = st.AddTags(m.ID, tags)
				applied["tags"] = tags
			}
		}
		updated, _ := st.Get(m.ID)
		writeJSON(w, 200, map[string]any{"applied": applied, "item": updated})
	})

	mux.HandleFunc("POST /api/media/{id}/favorite", func(w http.ResponseWriter, r *http.Request) {
		on, err := st.ToggleFavorite(r.PathValue("id"), profileOf(r))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"favorite": on})
	})

	mux.HandleFunc("GET /api/media/{id}/markers", func(w http.ResponseWriter, r *http.Request) {
		ms, err := st.Markers(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"markers": ms})
	})

	mux.HandleFunc("POST /api/media/{id}/markers", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TMs   int64  `json:"t_ms"`
			Label string `json:"label"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		id, err := st.AddMarker(r.PathValue("id"), body.TMs, strings.TrimSpace(body.Label))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"id": id})
	})

	mux.HandleFunc("DELETE /api/markers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DeleteMarker(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/catalog/search", func(w http.ResponseWriter, r *http.Request) {
		items, err := SearchCatalog(st, r.URL.Query().Get("q"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("GET /api/catalog/wishlist", func(w http.ResponseWriter, r *http.Request) {
		items, err := st.Wishlist()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("POST /api/catalog/wishlist", func(w http.ResponseWriter, r *http.Request) {
		var it CatalogItem
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&it)
		if it.Provider == "" || it.ID == "" {
			writeJSON(w, 400, map[string]string{"error": "provider and id required"})
			return
		}
		if err := st.AddWishlist(it); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("DELETE /api/catalog/wishlist/{provider}/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.RemoveWishlist(r.PathValue("provider"), r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/feeds", func(w http.ResponseWriter, r *http.Request) {
		fs, err := st.Feeds()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"feeds": fs})
	})

	mux.HandleFunc("POST /api/feeds", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ URL, Name string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		f, err := st.AddFeed(body.URL, body.Name)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, f)
	})

	mux.HandleFunc("DELETE /api/feeds/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DeleteFeed(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/feeds/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		fs, _ := st.Feeds()
		for _, f := range fs {
			if f.ID == r.PathValue("id") {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				n, err := PollFeed(ctx, cfg, st, f)
				if err != nil {
					writeJSON(w, 500, map[string]string{"error": err.Error()})
					return
				}
				writeJSON(w, 200, map[string]int{"ingested": n})
				return
			}
		}
		writeJSON(w, 404, map[string]string{"error": "feed not found"})
	})

	mux.HandleFunc("GET /api/explore", func(w http.ResponseWriter, r *http.Request) {
		profile := profileOf(r)
		random, _ := st.Random(12)
		unwatched, _ := st.Unwatched(profile, 12)
		writeJSON(w, 200, map[string]any{"random": random, "unwatched": unwatched})
	})

	mux.HandleFunc("GET /api/haptic", func(w http.ResponseWriter, r *http.Request) {
		client, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer client.CloseNow()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		up, _, err := websocket.Dial(ctx, "ws://127.0.0.1:8771", nil)
		if err != nil {
			client.Close(websocket.StatusInternalError, "hapticsd offline")
			return
		}
		defer up.CloseNow()
		go func() {
			for {
				_, data, err := client.Read(ctx)
				if err != nil {
					cancel()
					return
				}
				if err := up.Write(ctx, websocket.MessageText, data); err != nil {
					cancel()
					return
				}
			}
		}()
		for {
			_, data, err := up.Read(ctx)
			if err != nil {
				return
			}
			if err := client.Write(ctx, websocket.MessageText, data); err != nil {
				return
			}
		}
	})

	mux.HandleFunc("GET /api/cache", func(w http.ResponseWriter, r *http.Request) {
		cf, cb := dirStats(cfg.CoverDir)
		hf, hb := dirStats(filepath.Join(cfg.CoverDir, "hls"))
		pf, pb := dirStats(filepath.Join(cfg.CoverDir, "previews"))
		writeJSON(w, 200, map[string]any{"covers_files": cf, "covers_bytes": cb, "hls_files": hf, "hls_bytes": hb, "preview_files": pf, "preview_bytes": pb})
	})

	mux.HandleFunc("POST /api/cache/clear", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Covers bool `json:"covers"`
			HLS    bool `json:"hls"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		if body.HLS {
			_ = os.RemoveAll(filepath.Join(cfg.CoverDir, "hls"))
		}
		if body.Covers {
			entries, _ := os.ReadDir(cfg.CoverDir)
			for _, e := range entries {
				if e.Name() == "hls" || e.Name() == "subs" || e.Name() == "frames" {
					continue
				}
				_ = os.RemoveAll(filepath.Join(cfg.CoverDir, e.Name()))
			}
			_ = os.RemoveAll(filepath.Join(cfg.CoverDir, "frames"))
			_ = os.RemoveAll(filepath.Join(cfg.CoverDir, "previews"))
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/device/status", func(w http.ResponseWriter, r *http.Request) {
		client := &http.Client{Timeout: 800 * time.Millisecond}
		resp, err := client.Get("http://127.0.0.1:8771/health")
		if err != nil {
			writeJSON(w, 200, map[string]any{"hapticsd": false})
			return
		}
		defer resp.Body.Close()
		var out map[string]any
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out == nil {
			writeJSON(w, 200, map[string]bool{"hapticsd": false})
			return
		}
		out["hapticsd"] = true
		writeJSON(w, 200, out)
	})

	mux.HandleFunc("GET /api/trash", func(w http.ResponseWriter, r *http.Request) {
		items, err := st.Trashed(300, r.URL.Query().Get("sort"))
		if items == nil {
			items = []Media{}
		}
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("GET /api/favorites", func(w http.ResponseWriter, r *http.Request) {
		items, err := st.Favorites(profileOf(r), 500, r.URL.Query().Get("sort"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("GET /api/profiles", func(w http.ResponseWriter, r *http.Request) {
		ps, err := st.Profiles()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"profiles": ps})
	})

	mux.HandleFunc("POST /api/profiles", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		id, err := st.AddProfile(body.Name)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"id": id})
	})

	mux.HandleFunc("GET /api/plugins", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"plugins": activePlugins})
	})

	mux.HandleFunc("GET /plugin/{id}/{file...}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var dir string
		for _, p := range activePlugins {
			if p.ID == id {
				dir = p.Dir
				break
			}
		}
		if dir == "" {
			http.NotFound(w, r)
			return
		}
		rel := filepath.Clean("/" + r.PathValue("file"))
		full := filepath.Join(dir, rel)
		if !strings.HasPrefix(full, filepath.Clean(dir)+string(os.PathSeparator)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeFile(w, r, full)
	})

	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := st.Jobs()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"jobs": jobs})
	})

	mux.HandleFunc("POST /api/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		batchMu.Lock()
		cancelled := r.PathValue("id") == "batch" && batchCancel != nil
		if cancelled {
			batchCancel()
		}
		batchMu.Unlock()
		if cancelled {
			writeJSON(w, 200, map[string]bool{"cancelled": true})
			return
		}
		writeJSON(w, 404, map[string]string{"error": "unknown job"})
	})

	mux.HandleFunc("GET /api/media/{id}/suggestions", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		items, err := st.ListSuggestions(id)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]any{"items": items}
		if v, ok := visionJobs.Load(id); ok {
			out["job"] = v
		}
		writeJSON(w, 200, out)
	})

	mux.HandleFunc("POST /api/media/{id}/ai-tag", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, err := st.Get(id); err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		var body struct {
			Model  string `json:"model"`
			Frames int    `json:"frames"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		if !startMediaJob(&visionJobs, id, func() error {
			_, err := TagMedia(cfg, st, id, body.Model, body.Frames)
			return err
		}) {
			writeJSON(w, 200, map[string]bool{"started": false, "running": true})
			return
		}
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	mux.HandleFunc("POST /api/media/{id}/suggestions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Accept []string `json:"accept"`
			Reject []string `json:"reject"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body)
		id := r.PathValue("id")
		if len(body.Accept) > 0 {
			if err := st.AcceptSuggestions(id, body.Accept); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		if len(body.Reject) > 0 {
			_ = st.RejectSuggestions(id, body.Reject)
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/media/{id}/subtitles", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if m, err := st.Get(id); err == nil {
			DiscoverSidecars(st, m)
			DiscoverEmbedded(st, m)
		}
		subs, err := st.ListSubtitles(id)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		items := make([]map[string]any, 0, len(subs))
		for _, x := range subs {
			items = append(items, map[string]any{
				"lang": x.Lang, "kind": x.Kind, "model": x.Model, "created_at": x.CreatedAt,
				"url": "/api/media/" + id + "/subtitles/" + x.Lang + "?kind=" + x.Kind,
			})
		}
		status := map[string]any{"items": items}
		if v, ok := subsJobs.Load(id); ok {
			status["job"] = v
		}
		writeJSON(w, 200, status)
	})

	mux.HandleFunc("GET /api/media/{id}/subtitles/{lang}", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		if kind == "" {
			kind = "transcript"
		}
		sub, ok := st.GetSubtitle(r.PathValue("id"), kind, r.PathValue("lang"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		var path string
		if sub.Kind == "embedded" {
			path, ok = EnsureEmbeddedSRT(cfg, st, sub)
		} else {
			path, ok = EnsureSubtitleVTT(cfg, sub)
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if strings.HasSuffix(strings.ToLower(path), ".vtt") {
			w.Write(b)
			return
		}
		w.Write([]byte(srtToVTT(string(b))))
	})

	mux.HandleFunc("POST /api/media/{id}/subtitles", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, err := st.Get(id); err != nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		var body struct {
			Model     string `json:"model"`
			Lang      string `json:"lang"`
			Translate string `json:"translate"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		if body.Lang == "" {
			body.Lang = "auto"
		}
		if body.Model == "" {
			body.Model = cfg.WhisperModel
		}
		if !startMediaJob(&subsJobs, id, func() error {
			_, err := GenerateSubtitles(cfg, st, id, SubOptions{Model: body.Model, Lang: body.Lang, Translate: body.Translate})
			return err
		}) {
			writeJSON(w, 200, map[string]bool{"started": false, "running": true})
			return
		}
		writeJSON(w, 200, map[string]bool{"started": true})
	})

	mux.HandleFunc("GET /api/playlists", func(w http.ResponseWriter, r *http.Request) {
		ps, err := st.Playlists()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"playlists": ps})
	})

	mux.HandleFunc("POST /api/playlists", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		p, err := st.AddPlaylist(body.Name)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, p)
	})

	mux.HandleFunc("GET /api/playlists/archived", func(w http.ResponseWriter, r *http.Request) {
		ps, err := st.ArchivedPlaylists()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"playlists": ps})
	})

	mux.HandleFunc("POST /api/playlists/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if err := st.ArchivePlaylist(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/playlists/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		if err := st.RestorePlaylist(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/playlists/{id}/clear", func(w http.ResponseWriter, r *http.Request) {
		if err := st.ClearPlaylist(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("DELETE /api/playlists/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DeletePlaylist(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/playlists/{id}", func(w http.ResponseWriter, r *http.Request) {
		items, err := st.PlaylistItems(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("POST /api/playlists/{id}/items", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs []string `json:"ids"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		n, err := st.AddToPlaylist(r.PathValue("id"), body.IDs)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"added": n})
	})

	mux.HandleFunc("DELETE /api/playlists/{id}/items/{mid}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.RemoveFromPlaylist(r.PathValue("id"), r.PathValue("mid")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/playlists/{id}/order", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs []string `json:"ids"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err := st.ReorderPlaylist(r.PathValue("id"), body.IDs); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/collections", func(w http.ResponseWriter, r *http.Request) {
		cs, err := st.Collections()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"collections": cs})
	})

	mux.HandleFunc("POST /api/collections", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name, Query string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		c, err := st.AddCollection(body.Name, body.Query)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, c)
	})

	mux.HandleFunc("DELETE /api/collections/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DeleteCollection(r.PathValue("id")); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/tags/rename", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ From, To string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		if err := st.RenameTag(body.From, body.To); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/tags/merge", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ From, To string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		if err := st.MergeTags(body.From, body.To); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/tags/alias", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Alias, Target string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		if err := st.AddTagAlias(body.Alias, body.Target); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("DELETE /api/tags/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DeleteTag(r.PathValue("name")); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/duplicates", func(w http.ResponseWriter, r *http.Request) {
		EnsureHashes(st, 300)
		groups, err := st.Duplicates(50)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"groups": groups})
	})

	mux.HandleFunc("GET /api/library/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, st.LibraryHealth())
	})

	mux.HandleFunc("GET /api/library/missing", func(w http.ResponseWriter, r *http.Request) {
		all, err := st.AllMediaPaths()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		var items []map[string]string
		for _, m := range all {
			if _, err := os.Stat(m.Path); os.IsNotExist(err) {
				items = append(items, map[string]string{"id": m.ID, "title": m.Title})
				if len(items) >= 500 {
					break
				}
			}
		}
		writeJSON(w, 200, map[string]any{"count": len(items), "items": items})
	})

	mux.HandleFunc("POST /api/library/missing/cleanup", func(w http.ResponseWriter, r *http.Request) {
		all, err := st.AllMediaPaths()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		removed := 0
		for _, m := range all {
			if _, err := os.Stat(m.Path); os.IsNotExist(err) {
				if st.RemoveMedia(m.ID) == nil {
					removed++
				}
			}
		}
		_ = st.RebuildFTS()
		writeJSON(w, 200, map[string]int{"removed": removed})
	})

	mux.HandleFunc("POST /api/remap", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Old, New string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
		n, err := st.RemapPaths(body.Old, body.New)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"updated": n})
	})

	mux.HandleFunc("POST /api/bulk", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs    []string `json:"ids"`
			Action string   `json:"action"`
			Value  string   `json:"value"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		done, failed := 0, []string{}
		for _, id := range body.IDs {
			m, err := st.Get(id)
			if err != nil {
				failed = append(failed, id)
				continue
			}
			switch body.Action {
			case "tag":
				err = st.AddTags(id, []string{body.Value})
			case "untag":
				err = st.RemoveTag(id, body.Value)
			case "trash":
				err = trashMedia(cfg, st, m)
			case "restore":
				err = restoreMedia(st, m)
			default:
				err = fmt.Errorf("unknown action")
			}
			if err != nil {
				failed = append(failed, id)
			} else {
				done++
			}
		}
		writeJSON(w, 200, map[string]any{"done": done, "failed": failed})
	})

	mux.HandleFunc("GET /api/layout", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(normalizeLayout(st.Layout())))
	})

	mux.HandleFunc("PUT /api/layout", func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			b = append(b, buf[:n]...)
			if err != nil {
				break
			}
			if len(b) > 64<<10 {
				writeJSON(w, 413, map[string]string{"error": "layout too large"})
				return
			}
		}
		var lay struct {
			Version int `json:"version"`
			Sidebar []struct {
				ID     string `json:"id"`
				Label  string `json:"label"`
				URL    string `json:"url"`
				Type   string `json:"type"`
				Order  int    `json:"order"`
				Hidden bool   `json:"hidden"`
			} `json:"sidebar"`
			Theme json.RawMessage `json:"theme"`
		}
		if err := json.Unmarshal(b, &lay); err != nil {
			writeJSON(w, 400, map[string]string{"error": "layout must be an object"})
			return
		}
		if len(lay.Sidebar) > 50 {
			writeJSON(w, 400, map[string]string{"error": "too many sidebar items"})
			return
		}
		for _, it := range lay.Sidebar {
			if len(it.ID) > 64 || len(it.Label) > 80 {
				writeJSON(w, 400, map[string]string{"error": "sidebar item too long"})
				return
			}
			if it.URL != "" {
				u, err := url.Parse(it.URL)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
					writeJSON(w, 400, map[string]string{"error": "link must be http(s)"})
					return
				}
			}
		}
		if lay.Version == 0 {
			lay.Version = 1
		}
		canon, _ := json.Marshal(lay)
		if err := st.SetLayout(string(canon)); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	return mux
}

// Serve runs the HTTP server until it stops.
var coverSem = make(chan struct{}, 2)
var previewSem = make(chan struct{}, 2)

func previewPath(cfg *Config, id string) string {
	return filepath.Join(cfg.CoverDir, "previews", id+".mp4")
}

func dirStats(root string) (files int64, bytes int64) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil {
				files++
				bytes += info.Size()
			}
		}
		return nil
	})
	return
}

func Serve(cfg *Config, st *Store) error {
	mux := buildMux(cfg, st)
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		return err
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/" {
			if _, err := fs.Stat(sub, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
				r.URL.Path = "/"
			}
		}
		w.Header().Set("X-Robots-Tag", "noindex")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		fileServer.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           securityMiddleware(cfg, mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}

// securityMiddleware blocks DNS rebinding and cross-site writes.
func securityMiddleware(cfg *Config, next http.Handler) http.Handler {
	hostName := func(h string) string {
		if host, _, err := net.SplitHostPort(h); err == nil {
			return strings.ToLower(host)
		}
		return strings.ToLower(h)
	}
	loopback := func(h string) bool {
		switch hostName(h) {
		case "127.0.0.1", "localhost", "::1", "[::1]":
			return true
		}
		return false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopback(r.Host) && !cfg.AllowLAN {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
			okOrigin := loopback(u.Host)
			if cfg.AllowLAN && hostName(u.Host) == hostName(r.Host) {
				okOrigin = true
			}
			if !okOrigin {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		protected := strings.HasPrefix(r.URL.Path, "/api/") &&
			r.URL.Path != "/api/health" && r.URL.Path != "/api/login" && r.URL.Path != "/api/logout" && r.URL.Path != "/api/auth-info"
		if protected && (cfg.Token != "" || cfg.PasswordHash != "") {
			authed := false
			if cfg.Token != "" {
				got := r.Header.Get("X-Nuitelle-Token")
				if got == "" {
					got = r.URL.Query().Get("token")
				}
				if got == "" {
					if c, err := r.Cookie("nuitelle_token"); err == nil {
						got = c.Value
					}
				}
				if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.Token)) == 1 {
					authed = true
				}
			}
			if !authed && sessionCookie(r, cfg) {
				authed = true
			}
			if !authed {
				writeJSON(w, 401, map[string]string{"error": "authentication required"})
				return
			}
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete {
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "text/plain") || strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
				http.Error(w, "unsupported content type", http.StatusUnsupportedMediaType)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// normalizeLayout upgrades old layouts and keeps the sidebar usable.
func normalizeLayout(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return defaultLayout
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil || m == nil {
		return defaultLayout
	}
	if _, ok := m["version"]; !ok {
		m["version"] = 1
	}
	var src []any
	if v, ok := m["sidebar"].([]any); ok {
		src = v
	}
	seen := map[string]bool{}
	var out []any
	for i, it := range src {
		obj, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, _ := obj["id"].(string)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if v, ok := obj["order"].(float64); !ok || v <= 0 {
			obj["order"] = (i + 1) * 10
		}
		out = append(out, obj)
	}
	if !seen["people"] {
		out = append(out, map[string]any{"id": "people", "label": "People", "order": 22})
	}
	if !seen["favorites"] {
		out = append(out, map[string]any{"id": "favorites", "label": "Favourites", "order": 25})
	}
	if !seen["trash"] {
		out = append(out, map[string]any{"id": "trash", "label": "Trash", "order": 85})
	}
	for _, extra := range []map[string]any{
		{"id": "explore", "label": "Explore", "order": 15},
		{"id": "catalog", "label": "Catalog", "order": 16},
		{"id": "tasks", "label": "Tasks", "order": 80},
		{"id": "sources", "label": "Sources", "order": 70},
		{"id": "device", "label": "Device", "order": 90},
	} {
		if !seen[extra["id"].(string)] {
			out = append(out, extra)
		}
	}
	m["sidebar"] = out
	b, _ := json.Marshal(m)
	return string(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func allowedPath(cfg *Config, path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, root := range cfg.Roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(r, real)
		if err != nil {
			continue
		}
		if rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != ".." && !filepath.IsAbs(rel)) {
			return true
		}
	}
	return false
}

func makeCoverAt(cfg *Config, m Media, atMs int64) error {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.CoverDir, 0o700); err != nil {
		return err
	}
	out := filepath.Join(cfg.CoverDir, fmt.Sprintf("%s_%d.jpg", m.ID, atMs))
	secs := float64(atMs) / 1000
	if secs <= 0 {
		if m.DurationMs > 0 {
			secs = float64(m.DurationMs) / 10000 // 10% into the clip
			if secs > 2 {
				secs = 2
			}
			if secs < 0.2 {
				secs = 0.2
			}
		} else {
			secs = 0.5
		}
	}
	cmd := exec.Command(bin, "-v", "error", "-ss", fmt.Sprintf("%.2f", secs), "-i", m.Path,
		"-frames:v", "1", "-vf", "scale=480:-2", "-q:v", "4", "-y", out)
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

func trashMedia(cfg *Config, st *Store, m Media) error {
	if m.Trashed {
		return fmt.Errorf("media already trashed")
	}
	moved, err := moveToTrash(cfg, m)
	if err != nil {
		return err
	}
	if err := st.RecordTrash(m.ID, m.Path, moved); err != nil {
		return err
	}
	return st.SetTrashed(m.ID, true)
}

func restoreMedia(st *Store, m Media) error {
	orig, moved, ok := st.TrashRecord(m.ID)
	if ok {
		if err := os.MkdirAll(filepath.Dir(orig), 0o700); err != nil {
			return err
		}
		// Reserve the destination so a new file at the old path is never replaced.
		dst, err := os.OpenFile(orig, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := renameToReserved(moved, dst); err != nil {
			return err
		}
		if err := st.ClearTrashRecord(m.ID); err != nil {
			return err
		}
	}
	return st.SetTrashed(m.ID, false)
}

func renameToReserved(src string, dst *os.File) error {
	err := dst.Close()
	if err == nil {
		err = os.Rename(src, dst.Name())
	}
	if err != nil {
		_ = os.Remove(dst.Name())
	}
	return err
}

func moveToTrash(cfg *Config, m Media) (string, error) {
	// Prefer the deepest configured root that contains the file.
	root := ""
	for _, r := range cfg.Roots {
		r = filepath.Clean(r)
		rel, err := filepath.Rel(r, m.Path)
		if err == nil && filepath.IsLocal(rel) && rel != "." && len(r) > len(root) {
			root = r
		}
	}
	if root == "" {
		return "", fmt.Errorf("file is outside configured folders")
	}
	// The CIFS mount can be nested below a configured root; rename across the
	// mount boundary fails with EXDEV, so fall back to a trash folder in the
	// file's own directory (same filesystem).
	candidates := []string{
		filepath.Join(root, ".nuitelle-trash"),
		filepath.Join(filepath.Dir(m.Path), ".nuitelle-trash"),
	}
	var lastErr error
	for _, dir := range candidates {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			lastErr = err
			continue
		}
		dst, err := os.CreateTemp(dir, "*_"+filepath.Base(m.Path))
		if err != nil {
			lastErr = err
			continue
		}
		if lastErr = renameToReserved(m.Path, dst); lastErr == nil {
			return dst.Name(), nil
		}
	}
	return "", lastErr
}
