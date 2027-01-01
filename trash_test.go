package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrashSameBasename(t *testing.T) {
	st := newTestStore(t)
	root := t.TempDir()
	cfg := &Config{Roots: []string{root + string(os.PathSeparator)}}
	for _, name := range []string{"first", "second"} {
		path := filepath.Join(root, name, "clip.mp4")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		m := Media{ID: name, Title: name, Path: path}
		if err := st.Upsert(m); err != nil {
			t.Fatal(err)
		}
		if err := trashMedia(cfg, st, m); err != nil {
			t.Fatal(err)
		}
		if _, moved, ok := st.TrashRecord(m.ID); !ok || filepath.Dir(moved) != filepath.Join(root, ".nuitelle-trash") {
			t.Fatalf("unexpected trash path: %q", moved)
		}
	}
	if err := st.RebuildFTS(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		m, err := st.Get(name)
		if err != nil || !m.Trashed {
			t.Fatalf("trashed: %+v %v", m, err)
		}
		if err := restoreMedia(st, m); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(m.Path); err != nil || string(b) != name {
			t.Fatalf("restored %s as %q: %v", name, b, err)
		}
		if _, n, err := st.List(name, "", "", 10, 0); err != nil || n != 1 {
			t.Errorf("restored file missing from search: %d %v", n, err)
		}
	}
}

func TestRestoreKeepsRecordOnFailure(t *testing.T) {
	st := newTestStore(t)
	root := t.TempDir()
	m := Media{ID: "clip", Path: filepath.Join(root, "clip.mp4")}
	if err := st.Upsert(m); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTrashed(m.ID, true); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "saved.mp4")
	if err := st.RecordTrash(m.ID, m.Path, moved); err != nil {
		t.Fatal(err)
	}
	if err := restoreMedia(st, m); err == nil {
		t.Fatal("restore reported success with no saved file")
	}
	if err := os.WriteFile(moved, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreMedia(st, m); err == nil {
		t.Fatal("restore overwrote an occupied path")
	}
	if got, _ := st.Get(m.ID); !got.Trashed {
		t.Fatal("failed restore cleared trash state")
	}
	if _, path, ok := st.TrashRecord(m.ID); !ok || path != moved {
		t.Fatal("lost the restore record")
	}
	for path, want := range map[string]string{m.Path: "replacement", moved: "original"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("got %q, want %q: %v", b, want, err)
		}
	}
}

func TestMoveNoReplaceCompetingWriter(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 30; i++ {
		dir, err := os.MkdirTemp(root, "race")
		if err != nil {
			t.Fatal(err)
		}
		src, dst := filepath.Join(dir, "saved"), filepath.Join(dir, "clip")
		if err := os.WriteFile(src, []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		done := make(chan error)
		go func() {
			<-start
			done <- moveNoReplace(src, dst)
		}()
		close(start)
		writer, writeErr := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if writeErr == nil {
			if _, err := writer.WriteString("other"); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
		}
		moveErr := <-done
		if (writeErr == nil) == (moveErr == nil) {
			t.Fatalf("expected exactly one winner: write %v, move %v", writeErr, moveErr)
		}
		want := "saved"
		if writeErr == nil {
			want = "other"
			if data, err := os.ReadFile(src); err != nil || string(data) != "saved" {
				t.Fatalf("lost trash file: %q %v", data, err)
			}
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != want {
			t.Fatalf("wrong winner: %q %v", data, err)
		}
	}
}

func TestRestoreRetryAfterMove(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"record", "BEFORE DELETE ON trash"},
		{"flag", "BEFORE UPDATE OF trashed ON media"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			db := filepath.Join(root, "library.db")
			st, err := OpenStore(db)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			m := Media{ID: "clip", Path: filepath.Join(root, "clip.mp4")}
			if err := os.WriteFile(m.Path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := st.Upsert(m); err != nil {
				t.Fatal(err)
			}
			if err := trashMedia(&Config{Roots: []string{root}}, st, m); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec("CREATE TEMP TRIGGER fail_restore " + tc.trigger +
				" BEGIN SELECT RAISE(ABORT, 'interrupted'); END"); err != nil {
				t.Fatal(err)
			}
			if err := restoreMedia(st, m); err == nil || !strings.Contains(err.Error(), "interrupted") {
				t.Fatalf("expected database error, got %v", err)
			}
			if _, _, ok := st.TrashRecord(m.ID); !ok {
				t.Fatal("lost record before restore committed")
			}
			if current, err := st.Get(m.ID); err != nil || !current.Trashed {
				t.Fatalf("lost trash state: %+v %v", current, err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err = OpenStore(db)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			// An unrelated file at the restored path must not count as a successful retry.
			aside := filepath.Join(root, "aside")
			if err := os.Rename(m.Path, aside); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.Path, []byte("impostor"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := restoreMedia(st, m); err == nil {
				t.Fatal("accepted a different file")
			}
			if err := os.Remove(m.Path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(aside, m.Path); err != nil {
				t.Fatal(err)
			}
			if err := restoreMedia(st, m); err != nil {
				t.Fatalf("could not resume restore: %v", err)
			}
			if current, err := st.Get(m.ID); err != nil || current.Trashed {
				t.Fatalf("still trashed: %+v %v", current, err)
			}
			if _, _, ok := st.TrashRecord(m.ID); ok {
				t.Fatal("stale record after restore")
			}
			if b, err := os.ReadFile(m.Path); err != nil || string(b) != "original" {
				t.Fatalf("restored %q: %v", b, err)
			}
		})
	}
}

func TestMissingCleanupSkipsStatErrors(t *testing.T) {
	st := newTestStore(t)
	root := t.TempDir()
	for _, id := range []string{"gone", "unknown"} {
		path := filepath.Join(root, id)
		if id == "unknown" {
			path += strings.Repeat("x", 5000)
		}
		if err := st.Upsert(Media{ID: id, Path: path}); err != nil {
			t.Fatal(err)
		}
	}
	mux := buildMux(&Config{}, st)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/library/missing", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "unknown") || !strings.Contains(w.Body.String(), "gone") {
		t.Errorf("missing: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/library/missing/cleanup", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"removed":1`) {
		t.Fatalf("cleanup: %d %s", w.Code, w.Body)
	}
	if _, err := st.Get("unknown"); err != nil {
		t.Fatal("cleanup deleted an inaccessible entry")
	}
}
