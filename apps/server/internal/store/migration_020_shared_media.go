package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("020_shared_media.go", migrateSharedMedia, func(ctx context.Context, tx *sql.Tx) error {
		// Legacy migration tooling may downgrade an unshared, idle store only.
		var populated bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT path FROM track_media GROUP BY path HAVING COUNT(DISTINCT track_id)>1) OR EXISTS(SELECT 1 FROM media_files WHERE state='deleting') OR EXISTS(SELECT 1 FROM job_media JOIN media_files USING(path))`).Scan(&populated); err != nil {
			return err
		}
		if populated {
			return errors.New("shared media cannot be downgraded safely; restore a complete backup")
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER media_pending_update`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO pending_file_deletions(path,size_bytes,created_at) SELECT path,size_bytes,strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM media_files WHERE NOT (`+mediaReferencedSQL+`)`); err != nil {
			return err
		}
		for _, q := range []string{`DROP TRIGGER media_pending_register`, `DROP TRIGGER media_register_INSERT`, `DROP TRIGGER media_register_UPDATE`, `DROP TRIGGER media_guard_tracks_INSERT`, `DROP TRIGGER media_guard_tracks_UPDATE`, `DROP TRIGGER media_guard_upload_jobs_INSERT`, `DROP TRIGGER media_guard_upload_jobs_UPDATE`, `DROP VIEW track_media`, `DROP VIEW job_media`, `DROP TABLE media_files`, `DROP INDEX tracks_original_media`, `DROP INDEX tracks_playable_media`, `DROP INDEX tracks_cover_media`, `DROP INDEX jobs_source_media`, `DROP INDEX jobs_output_media`, `DROP INDEX jobs_cover_media`} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

func migrateSharedMedia(ctx context.Context, tx *sql.Tx) error {
	root, _ := ctx.Value(migrationRootKey{}).(string)
	s := &Store{root: root}
	if root != "" {
		for _, spec := range []struct {
			table   string
			columns []string
		}{{"tracks", []string{"original_path", "playable_path", "cover_path"}}, {"upload_jobs", []string{"source_path", "output_path", "cover_input_path"}}, {"pending_file_deletions", []string{"path"}}} {
			for _, column := range spec.columns {
				rows, err := tx.QueryContext(ctx, "SELECT rowid,"+column+" FROM "+spec.table)
				if err != nil {
					return err
				}
				type item struct {
					id   int64
					path string
				}
				var items []item
				for rows.Next() {
					var i item
					if err = rows.Scan(&i.id, &i.path); err != nil {
						rows.Close()
						return err
					}
					items = append(items, i)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				for _, i := range items {
					p, err := s.storedPath(i.path)
					if err != nil {
						return err
					}
					if p != i.path {
						if _, err = tx.ExecContext(ctx, "UPDATE "+spec.table+" SET "+column+"=? WHERE rowid=?", p, i.id); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	statements := []string{
		`CREATE TABLE media_files(id TEXT PRIMARY KEY NOT NULL DEFAULT (lower(hex(randomblob(16)))),path TEXT NOT NULL UNIQUE,size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),state TEXT NOT NULL DEFAULT 'ready' CHECK(state IN ('ready','deleting')),not_before TEXT NOT NULL DEFAULT '',last_error TEXT NOT NULL DEFAULT '')`,
		// Paths remain the sole reference source. Views cannot drift from tracks
		// or job state, including when a transaction rolls back or a task fails.
		`CREATE VIEW track_media AS SELECT id AS track_id,'original' AS role,original_path AS path FROM tracks WHERE original_path<>'' UNION ALL SELECT id,'playable',playable_path FROM tracks WHERE playable_path<>'' UNION ALL SELECT id,'cover',cover_path FROM tracks WHERE cover_path<>''`,
		`CREATE INDEX tracks_original_media ON tracks(original_path)`,
		`CREATE INDEX tracks_playable_media ON tracks(playable_path)`,
		`CREATE INDEX tracks_cover_media ON tracks(cover_path)`,
		`CREATE INDEX jobs_source_media ON upload_jobs(source_path,state)`,
		`CREATE INDEX jobs_output_media ON upload_jobs(output_path,state)`,
		`CREATE INDEX jobs_cover_media ON upload_jobs(cover_input_path,state)`,
	}
	for _, q := range statements {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE VIEW job_media AS
 SELECT id AS job_id,'source' AS role,source_path AS path FROM upload_jobs WHERE state IN ('receiving','queued','processing') AND source_path<>''
 UNION ALL SELECT id,'output',output_path FROM upload_jobs WHERE state IN ('receiving','queued','processing') AND output_path<>''
 UNION ALL SELECT id,'cover-input',cover_input_path FROM upload_jobs WHERE state IN ('receiving','queued','processing') AND cover_input_path<>''
 UNION ALL SELECT id,'candidate-original',json_extract(pending_candidate,'$.OriginalPath') FROM upload_jobs WHERE state='queued' AND pending_candidate<>''
 UNION ALL SELECT id,'candidate-playable',json_extract(pending_candidate,'$.PlayablePath') FROM upload_jobs WHERE state='queued' AND pending_candidate<>''
 UNION ALL SELECT id,'candidate-cover',json_extract(pending_candidate,'$.CoverPath') FROM upload_jobs WHERE state='queued' AND pending_candidate<>''`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT path FROM track_media UNION SELECT path FROM pending_file_deletions UNION SELECT source_path FROM upload_jobs WHERE kind IN ('repair','cover') AND state IN ('receiving','queued','processing') AND source_path<>''`)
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
		var size int64
		info, statErr := s.mediaInfo(resolved)
		if statErr == nil && info.Mode().IsRegular() {
			size = info.Size()
		} else if root != "" {
			var required bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM track_media WHERE path=?) OR EXISTS(SELECT 1 FROM job_media WHERE path=?)`, p, p).Scan(&required); err != nil {
				return err
			}
			if required || !os.IsNotExist(statErr) {
				return fmt.Errorf("register media %s: %w", p, errors.Join(statErr, errors.New("expected a regular media file")))
			}
		} else {
			if err = tx.QueryRowContext(ctx, `SELECT MAX(n) FROM (SELECT COALESCE(MAX(size_bytes),0) n FROM tracks WHERE original_path=? UNION ALL SELECT COALESCE(MAX(size_bytes),0) FROM pending_file_deletions WHERE path=?)`, p, p).Scan(&size); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO media_files(path,size_bytes) VALUES(?,?)`, p, size); err != nil {
			return err
		}
	}
	// All entry points, including future trusted maintenance tools, must obey
	// the deletion claim. SQLite serializes this check with reference writes.
	for _, table := range []string{"tracks", "upload_jobs"} {
		var guard, registration string
		if table == "tracks" {
			guard = `EXISTS(SELECT 1 FROM media_files WHERE state='deleting' AND path IN (NEW.original_path,NEW.playable_path,NEW.cover_path))`
			registration = `INSERT OR IGNORE INTO media_files(path,size_bytes) SELECT NEW.original_path,NEW.size_bytes WHERE NEW.original_path<>''; INSERT OR IGNORE INTO media_files(path,size_bytes) SELECT NEW.playable_path,0 WHERE NEW.playable_path<>''; INSERT OR IGNORE INTO media_files(path,size_bytes) SELECT NEW.cover_path,0 WHERE NEW.cover_path<>''; UPDATE media_files SET not_before='' WHERE path IN (NEW.original_path,NEW.playable_path,NEW.cover_path);`
		} else {
			guard = `NEW.state IN ('receiving','queued','processing') AND EXISTS(SELECT 1 FROM media_files WHERE (state='deleting' AND (path=NEW.source_path OR (NEW.pending_candidate<>'' AND path IN (json_extract(NEW.pending_candidate,'$.OriginalPath'),json_extract(NEW.pending_candidate,'$.PlayablePath'),json_extract(NEW.pending_candidate,'$.CoverPath'))))) OR path IN (NEW.output_path,NEW.cover_input_path))`
		}
		for _, event := range []string{"INSERT", "UPDATE"} {
			q := fmt.Sprintf(`CREATE TRIGGER media_guard_%s_%s BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'media file is being deleted') WHERE %s; END`, table, event, event, table, guard)
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return err
			}
			if registration != "" {
				q = fmt.Sprintf(`CREATE TRIGGER media_register_%s AFTER %s ON tracks BEGIN %s END`, event, event, registration)
				if _, err = tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
		}
	}
	_, err = tx.ExecContext(ctx, `CREATE TRIGGER media_pending_register AFTER INSERT ON pending_file_deletions BEGIN INSERT INTO media_files(path,size_bytes) VALUES(NEW.path,NEW.size_bytes) ON CONFLICT(path) DO UPDATE SET size_bytes=excluded.size_bytes; END`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE TRIGGER media_pending_update AFTER UPDATE ON pending_file_deletions BEGIN UPDATE media_files SET size_bytes=NEW.size_bytes WHERE path=NEW.path; END`)
	return err
}
