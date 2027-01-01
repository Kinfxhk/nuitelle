package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRemapKeepsFolderBoundariesAndMediaID(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	st := newTestStore(t)
	root := t.TempDir()
	old := filepath.Join(root, "影集_100%")
	dst := filepath.Join(root, "relocated")
	path := filepath.Join(old, "clip.mp4")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("clip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := ScanRoot(st, root, false); err != nil || n != 1 {
		t.Fatalf("initial scan: %d %v", n, err)
	}
	id := mediaID(path)
	sibling := filepath.Join(old+"-extra", "clip.mp4")
	if err := st.Upsert(Media{ID: "sibling", Path: sibling}); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.MediaIDsUnder(old); err != nil || !slices.Equal(ids, []string{id}) {
		t.Errorf("folder IDs: %v %v", ids, err)
	}
	if err := os.Rename(old, dst); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RemapPaths(old+string(os.PathSeparator), dst); err != nil || n != 1 {
		t.Errorf("remap: %d %v", n, err)
	}
	if m, _ := st.Get("sibling"); m.Path != sibling {
		t.Errorf("remapped sibling to %q", m.Path)
	}
	if m, _ := st.Get(id); m.Path != filepath.Join(dst, "clip.mp4") {
		t.Fatalf("remapped path: %q", m.Path)
	}
	if _, n, err := st.List("relocated", "", "", 10, 0); err != nil || n != 1 {
		t.Errorf("remapped path not searchable: %d %v", n, err)
	}
	if err := os.WriteFile(filepath.Join(dst, "clip.nfo"), []byte("<movie><title>New Title</title><tag>outdoor</tag></movie>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := ScanRoot(st, dst, true); err != nil || n != 1 {
		t.Fatalf("rescan: %d %v", n, err)
	}
	if m, _ := st.Get(id); m.Title != "New Title" || !slices.Equal(m.Tags, []string{"outdoor"}) {
		t.Errorf("rescan metadata: %+v", m)
	}
}

func TestScanUsesStoredRulesAndIgnoresPartialTranscodes(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	st := newTestStore(t)
	root := t.TempDir()
	for _, name := range []string{"clip.mp4", "promo.mp4", "clip.720p.part.mp4"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("clip"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rule, err := st.AddBlacklist("^promo$", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ScanRoot(st, root, false); err != nil || n != 1 {
		t.Errorf("first scan: %d %v", n, err)
	}
	if err := st.RemoveBlacklist(rule.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := ScanRoot(st, root, false); err != nil || n != 1 {
		t.Errorf("scan after removing rule: %d %v", n, err)
	}
	if items, err := st.AllMediaPaths(); err != nil || len(items) != 2 {
		t.Fatalf("indexed: %+v %v", items, err)
	}
}

func TestRemapMovesTrashRecordWithRoot(t *testing.T) {
	st := newTestStore(t)
	dir := t.TempDir()
	root, dst := filepath.Join(dir, "old"), filepath.Join(dir, "new")
	m := Media{ID: "m", Path: filepath.Join(root, "clip.mp4")}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Path, []byte("clip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(m); err != nil {
		t.Fatal(err)
	}
	if err := trashMedia(&Config{Roots: []string{root}}, st, m); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, dst); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RemapPaths(root, dst); err != nil || n != 1 {
		t.Fatalf("remap: %d %v", n, err)
	}
	if err := restoreMedia(st, m); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "clip.mp4")); err != nil || string(b) != "clip" {
		t.Fatalf("restored: %q %v", b, err)
	}
}
