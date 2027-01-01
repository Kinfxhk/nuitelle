package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Serialize with path remaps and other restores. The filesystem move cannot
// participate in SQLite's transaction, so persist its identity before moving.
func restoreMedia(st *Store, m Media) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	var orig, moved, pending string
	err := st.db.QueryRow(`SELECT t.orig_path,t.trash_path,COALESCE(p.file_id,'')
		FROM trash t LEFT JOIN pending_restore p ON p.media_id=t.media_id
		WHERE t.media_id=?`, m.ID).Scan(&orig, &moved, &pending)
	switch err {
	case nil:
		if err := restoreFile(st, m.ID, orig, moved, pending); err != nil {
			return err
		}
	case sql.ErrNoRows:
		// Soft trash and imported flags have no file to move.
	default:
		return err
	}

	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE media SET trashed=0 WHERE id=?`, m.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM trash WHERE media_id=?`, m.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	st.refreshFTSLocked(m.ID)
	return nil
}

func restoreFile(st *Store, id, orig, moved, pending string) error {
	identity, err := fileIdentity(moved)
	if errors.Is(err, os.ErrNotExist) && pending != "" {
		// A previous move may have succeeded before the DB commit failed.
		identity, err = fileIdentity(orig)
		if err != nil {
			return err
		}
		if identity != pending {
			return fmt.Errorf("restore destination contains a different file")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(orig), 0o700); err != nil {
		return err
	}
	if pending == "" {
		if _, err := st.db.Exec(`INSERT INTO pending_restore(media_id,file_id) VALUES(?,?)`, id, identity); err != nil {
			return err
		}
	} else if identity != pending {
		return fmt.Errorf("trashed file changed during restore")
	} else if dest, err := fileIdentity(orig); err == nil && dest == pending {
		// A link-based move may have stopped between link and unlink. Both
		// names match the recorded file. Require distinct directories too:
		// two spellings of the same path must never delete the only copy.
		trashDir, err := os.Stat(filepath.Dir(moved))
		if err != nil {
			return err
		}
		origDir, err := os.Stat(filepath.Dir(orig))
		if err != nil {
			return err
		}
		if !os.SameFile(trashDir, origDir) {
			return os.Remove(moved)
		}
	}
	return moveNoReplace(moved, orig)
}
