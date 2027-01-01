package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHLSRenditionURLs(t *testing.T) {
	st := newTestStore(t)
	m := seedMedia(t, st, "clip")[0]
	cfg := &Config{CoverDir: t.TempDir()}
	dir := HLSDir(cfg, m.ID, 480)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const manifest = "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nseg00000.m4s\n"
	for name, body := range map[string]string{"index.m3u8": manifest, "init.mp4": "init", "seg00000.m4s": "segment"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mux := buildMux(cfg, st)
	get := func(name string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/media/"+m.ID+"/hls/"+name, nil))
		return w
	}
	index := get("index.m3u8?height=480")
	for uri, want := range map[string]string{"init.mp4?height=480": "init", "seg00000.m4s?height=480": "segment"} {
		if !strings.Contains(index.Body.String(), uri) {
			t.Errorf("missing %q in playlist: %s", uri, index.Body)
		}
		if resp := get(uri); resp.Code != 200 || resp.Body.String() != want {
			t.Errorf("%s: %d %s", uri, resp.Code, resp.Body)
		}
	}
	if err := st.SetTrashed(m.ID, true); err != nil {
		t.Fatal(err)
	}
	if resp := get("seg00000.m4s?height=480"); resp.Code != 404 {
		t.Errorf("trashed item served from cache: %d", resp.Code)
	}
}
