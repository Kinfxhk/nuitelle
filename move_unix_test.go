//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMoveUnsupportedExclusiveRename(t *testing.T) {
	for _, reason := range []error{unix.EINVAL, unix.ENOSYS, unix.ENOTSUP, unix.EOPNOTSUPP} {
		t.Run(reason.Error(), func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "clip"), filepath.Join(dir, "trash")
			if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			id, err := fileIdentity(src)
			if err != nil {
				t.Fatal(err)
			}
			unsupported := func(string, string) error { return reason }
			if err := moveWithFallback(src, dst, unsupported); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("source still present: %v", err)
			}
			if got, err := fileIdentity(dst); err != nil || got != id {
				t.Fatalf("identity changed: %q, %v", got, err)
			}
			if err := os.WriteFile(src, []byte("replacement"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := moveWithFallback(dst, src, unsupported); !errors.Is(err, os.ErrExist) {
				t.Fatalf("restore to occupied path: %v", err)
			}
			for path, want := range map[string]string{src: "replacement", dst: "original"} {
				if data, err := os.ReadFile(path); err != nil || string(data) != want {
					t.Fatalf("%s: %q, %v", path, data, err)
				}
			}
		})
	}
}

func TestLinkMoveAfterUnlinkError(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "clip"), filepath.Join(dir, "trash")
	if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	original, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := resolveUnlinkError(src, dst, original, unix.EIO); err != unix.EIO {
		t.Fatalf("both names still present: %v", err)
	}
	// The failed move rolled back the extra link. Retry with a lost reply.
	if err := os.Link(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := resolveUnlinkError(src, dst, original, unix.EIO); err != nil {
		t.Fatalf("completed move reported as failed: %v", err)
	}
	if err := os.WriteFile(src, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := resolveUnlinkError(src, dst, original, unix.EIO); err != nil {
		t.Fatalf("source name reused after move: %v", err)
	}
	if err := os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := resolveUnlinkError(src, dst, original, unix.EIO); err != unix.EIO {
		t.Fatalf("wrong file at destination: %v", err)
	}
}

func TestMovePreservesRenameErrors(t *testing.T) {
	for _, reason := range []error{unix.EXDEV, unix.EEXIST, unix.EACCES, unix.ENOENT} {
		err := moveWithFallback("missing", "unused", func(string, string) error { return reason })
		if err != reason {
			t.Errorf("got %v, want original error %v", err, reason)
		}
	}
}

func TestRestoreInterruptedLinkMove(t *testing.T) {
	st := newTestStore(t)
	dir := t.TempDir()
	m := Media{ID: "clip", Path: filepath.Join(dir, "clip.mp4")}
	if err := os.WriteFile(m.Path, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(m); err != nil {
		t.Fatal(err)
	}
	if err := trashMedia(&Config{Roots: []string{dir}}, st, m); err != nil {
		t.Fatal(err)
	}
	_, moved, ok := st.TrashRecord(m.ID)
	if !ok {
		t.Fatal("missing trash record")
	}
	id, err := fileIdentity(moved)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("INSERT INTO pending_restore(media_id,file_id) VALUES(?,?)", m.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(moved, m.Path); err != nil {
		t.Fatal(err)
	}
	if err := restoreMedia(st, m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(moved); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trash link not removed: %v", err)
	}
	if got, err := fileIdentity(m.Path); err != nil || got != id {
		t.Fatalf("wrong restored file: %q, %v", got, err)
	}
}
