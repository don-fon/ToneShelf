package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const mediaUsedSQL = `(SELECT COALESCE(SUM(size_bytes),0) FROM media_files)`
const mediaReferencedSQL = `EXISTS(SELECT 1 FROM track_media WHERE path=media_files.path) OR EXISTS(SELECT 1 FROM job_media WHERE path=media_files.path)`

// Refresh the physical sizes before publishing a song. Rootless stores retain
// metadata-only support for embedders; configured servers require real files.
func (s *Store) refreshTrackMediaTx(ctx context.Context, tx *sql.Tx, id string) error {
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='media_files')`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.path FROM track_media m WHERE track_id=?`, id)
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		paths = append(paths, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range paths {
		resolved, err := s.resolvedPath(p)
		if err != nil {
			return err
		}
		info, err := s.mediaInfo(resolved)
		if err != nil || !info.Mode().IsRegular() {
			if s.root != "" {
				return fmt.Errorf("publish media %s: %w", p, errors.Join(err, errors.New("expected a regular media file")))
			}
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE media_files SET size_bytes=? WHERE path=? AND state='ready'`, info.Size(), p); err != nil {
			return err
		}
	}
	if s.root != "" {
		_, err = tx.ExecContext(ctx, `UPDATE tracks SET size_bytes=(SELECT COALESCE(SUM(size_bytes),0) FROM media_files WHERE path IN (SELECT path FROM track_media WHERE track_id=?)) WHERE id=?`, id, id)
	}
	if s.root == "" {
		var original string
		if err = tx.QueryRowContext(ctx, `SELECT original_path FROM tracks WHERE id=?`, id).Scan(&original); err != nil {
			return err
		}
		if _, statErr := os.Stat(original); os.IsNotExist(statErr) {
			_, err = tx.ExecContext(ctx, `UPDATE media_files SET size_bytes=MAX(0,(SELECT size_bytes FROM tracks WHERE id=?)-(SELECT COALESCE(SUM(size_bytes),0) FROM media_files WHERE path<>? AND path IN (SELECT path FROM track_media WHERE track_id=?))) WHERE path=?`, id, original, id, original)
		}
	}
	return err
}

// ClaimPendingFile is the only entry point for deleting published media. A
// durable claim blocks all new song/task references, including across restarts.
func (s *Store) ClaimPendingFile(ctx context.Context, path string) (bool, error) {
	p, err := s.storedPath(path)
	if err != nil {
		return false, err
	}
	r, err := s.db.ExecContext(ctx, `UPDATE media_files SET state='deleting' WHERE path=? AND not_before<=? AND NOT (`+mediaReferencedSQL+`)`, p, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

// RemoveCandidate only removes task-exclusive files. Registered media must go
// through ClaimPendingFile; this also protects failed tasks after publication.
func (s *Store) RemoveCandidate(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	p, err := s.storedPath(path)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Acquire SQLite's writer lock before checking the registry, so a second
	// process cannot publish this candidate between the check and unlink.
	if _, err = tx.ExecContext(ctx, `UPDATE media_files SET state=state WHERE 0`); err != nil {
		return err
	}
	var registered bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_files WHERE path=?)`, p).Scan(&registered); err != nil {
		return err
	}
	if registered {
		return errors.New("cannot remove a registered media file as a task candidate")
	}
	if _, err = s.mediaInfo(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return tx.Commit()
		}
		return err
	}
	err = os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return tx.Commit()
}

func mediaSizeTx(ctx context.Context, tx *sql.Tx, path string, size int64) error {
	if path == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE media_files SET size_bytes=? WHERE path=?`, size, path)
	return err
}

// Check each component under the trusted data root; a symlink must never turn
// a valid relative database path into an outside-root read or deletion.
func (s *Store) mediaInfo(path string) (fs.FileInfo, error) {
	if s.root == "" {
		return os.Stat(path)
	}
	p, err := s.storedPath(path)
	if err != nil {
		return nil, err
	}
	current := s.root
	var info fs.FileInfo
	for _, part := range strings.Split(p, "/") {
		current = filepath.Join(current, part)
		info, err = os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("media symlinks are not allowed")
		}
	}
	return info, nil
}

func (s *Store) RemoveClaimedMedia(ctx context.Context, path string) error {
	p, err := s.storedPath(path)
	if err != nil {
		return err
	}
	var claimed bool
	if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_files WHERE path=? AND state='deleting' AND NOT (`+mediaReferencedSQL+`))`, p).Scan(&claimed); err != nil {
		return err
	}
	if !claimed {
		return errors.New("media deletion requires a claim")
	}
	if _, err = s.mediaInfo(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
