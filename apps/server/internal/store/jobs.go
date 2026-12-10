package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"music-player/server/internal/currentuser"
)

var ErrQuotaExceeded = errors.New("存储空间不足")
var ErrUploadConflict = errors.New("存在同名歌曲，需要确认覆盖")

func (s *Store) DeleteCancelledJob(ctx context.Context, id string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM upload_jobs WHERE id=? AND owner_user_id=? AND state='failed' AND error='已取消' AND reserved_bytes=0`, id, currentuser.ID(ctx))
	return err
}

type UploadJob struct {
	CoverInputPath       string    `json:"-"`
	ID                   string    `json:"id"`
	Kind                 string    `json:"kind"`
	PlaylistID           string    `json:"playlistId,omitempty"`
	FileName             string    `json:"fileName"`
	RequestKey           string    `json:"requestKey,omitempty"`
	TargetTrackID        string    `json:"targetTrackId,omitempty"`
	TrackID              string    `json:"trackId,omitempty"`
	SourcePath           string    `json:"-"`
	OutputPath           string    `json:"-"`
	State                string    `json:"state"`
	ReservedBytes        int64     `json:"reservedBytes"`
	Error                string    `json:"error,omitempty"`
	CreatedAt            string    `json:"createdAt"`
	RequiresConfirmation bool      `json:"requiresConfirmation,omitempty"`
	ConflictTitle        string    `json:"conflictTitle,omitempty"`
	Candidate            *NewTrack `json:"-"`
}

// Includes all candidate files and reservations. A reservation is acquired
// before bytes reach disk, so concurrent writers cannot exceed the quota.
const usageSQL = mediaUsedSQL + `+(SELECT COALESCE(SUM(reserved_bytes),0) FROM upload_jobs)`

func (s *Store) CreateJob(ctx context.Context, job UploadJob) error {
	if err := s.paths(false, &job.SourcePath, &job.OutputPath, &job.CoverInputPath); err != nil {
		return err
	}
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	if job.TargetTrackID != "" {
		if _, err := s.Track(ctx, job.TargetTrackID); err != nil {
			return err
		}
	}
	if job.PlaylistID != "" {
		exists, err := s.PlaylistExists(ctx, job.PlaylistID)
		if err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
	}
	if job.Kind == "" {
		job.Kind = "upload"
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO upload_jobs(id,owner_user_id,file_name,request_key,target_track_id,source_path,output_path,state,created_at,updated_at,kind,playlist_id,cover_input_path) VALUES(?,?,?,?,?,?,?,'receiving',?,?,?,?,?)`, job.ID, currentuser.ID(ctx), job.FileName, job.RequestKey, job.TargetTrackID, job.SourcePath, job.OutputPath, nowText(), nowText(), job.Kind, job.PlaylistID, job.CoverInputPath)
	return err
}

func (s *Store) Jobs(ctx context.Context) ([]UploadJob, error) {
	if err := currentuser.Require(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,kind,file_name,request_key,target_track_id,track_id,source_path,output_path,state,reserved_bytes,error,created_at,pending_candidate,playlist_id,cover_input_path FROM upload_jobs WHERE owner_user_id=? ORDER BY created_at DESC,id`, currentuser.ID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UploadJob, 0)
	for rows.Next() {
		var job UploadJob
		var pending string
		if err = rows.Scan(&job.ID, &job.Kind, &job.FileName, &job.RequestKey, &job.TargetTrackID, &job.TrackID, &job.SourcePath, &job.OutputPath, &job.State, &job.ReservedBytes, &job.Error, &job.CreatedAt, &pending, &job.PlaylistID, &job.CoverInputPath); err != nil {
			return nil, err
		}
		if pending != "" && job.State == "queued" {
			job.Candidate = &NewTrack{}
			if err = json.Unmarshal([]byte(pending), job.Candidate); err != nil {
				return nil, err
			}
			job.RequiresConfirmation = job.Kind != "preflight" || job.TargetTrackID != ""
			job.ConflictTitle = job.Candidate.Title
		}
		if err = s.paths(true, &job.SourcePath, &job.OutputPath, &job.CoverInputPath); err != nil {
			return nil, err
		}
		if job.Candidate != nil {
			var candidate NewTrack
			candidate, err = s.newTrackPaths(*job.Candidate, true)
			if err != nil {
				return nil, err
			}
			job.Candidate = &candidate
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (s *Store) ReserveJob(ctx context.Context, id string, bytes, limit int64) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	if bytes < 0 {
		return errors.New("invalid reservation")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE upload_jobs SET reserved_bytes=reserved_bytes+?,updated_at=? WHERE id=? AND owner_user_id=? AND state IN ('receiving','queued','processing') AND (`+usageSQL+`)<=?-?`, bytes, nowText(), id, currentuser.ID(ctx), limit, bytes)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrQuotaExceeded
	}
	return nil
}

// Grant a batch before writing. Near the quota boundary grant only what is
// still available, provided it covers the next write; never reject a small
// valid file merely because a full preferred batch no longer fits.
func (s *Store) ReserveUploadBatch(ctx context.Context, id string, minimum, preferred, limit int64) (int64, error) {
	if err := currentuser.Require(ctx); err != nil {
		return 0, err
	}
	if minimum <= 0 || preferred < minimum {
		return 0, errors.New("invalid reservation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var used int64
	if err = tx.QueryRowContext(ctx, `SELECT `+usageSQL).Scan(&used); err != nil {
		return 0, err
	}
	available := limit - used
	if available < minimum {
		return 0, ErrQuotaExceeded
	}
	grant := min(preferred, available)
	result, err := tx.ExecContext(ctx, `UPDATE upload_jobs SET reserved_bytes=reserved_bytes+?,updated_at=? WHERE id=? AND owner_user_id=? AND state='receiving'`, grant, nowText(), id, currentuser.ID(ctx))
	if err = requireOne(result, err); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return grant, nil
}

// File reception is durable before this transition. Release unused headroom
// and expose the job to workers in the same transaction.
func (s *Store) QueueUpload(ctx context.Context, id string, size int64) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	if size < 0 {
		return errors.New("invalid upload size")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE upload_jobs SET state='queued',reserved_bytes=?,updated_at=? WHERE id=? AND owner_user_id=? AND state='receiving' AND reserved_bytes>=?`, size, nowText(), id, currentuser.ID(ctx), size)
	return requireOne(result, err)
}

func (s *Store) SetJobState(ctx context.Context, id, from, to, failure string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE upload_jobs SET state=?,error=?,updated_at=? WHERE id=? AND owner_user_id=? AND state=?`, to, failure, nowText(), id, currentuser.ID(ctx), from)
	return requireOne(result, err)
}

// Only call after physically removing the corresponding candidate bytes.
func (s *Store) SetJobReservation(ctx context.Context, id string, bytes int64) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE upload_jobs SET reserved_bytes=?,updated_at=? WHERE id=? AND owner_user_id=?`, bytes, nowText(), id, currentuser.ID(ctx))
	return requireOne(result, err)
}

func (s *Store) ReservedBytes(ctx context.Context) (int64, error) {
	var bytes int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(reserved_bytes),0) FROM upload_jobs`).Scan(&bytes)
	return bytes, err
}

func (s *Store) Quota(ctx context.Context) (used, reserved int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT `+mediaUsedSQL+`,(SELECT COALESCE(SUM(reserved_bytes),0) FROM upload_jobs)`).Scan(&used, &reserved)
	return
}

func (s *Store) KnownMediaPaths(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM media_files UNION SELECT path FROM job_media UNION SELECT output_path||'.download' FROM upload_jobs WHERE output_path<>'' AND state IN ('receiving','queued','processing') UNION SELECT output_path||'.stream' FROM upload_jobs WHERE output_path<>'' AND state IN ('receiving','queued','processing') UNION SELECT output_path||'.cover.jpg' FROM upload_jobs WHERE output_path<>'' AND state IN ('receiving','queued','processing') UNION SELECT json_extract(pending_candidate,'$.CoverPath') FROM upload_jobs WHERE pending_candidate<>'' AND state='queued'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := make(map[string]bool)
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		path, err = s.resolvedPath(path)
		if err != nil {
			return nil, err
		}
		known[path] = true
	}
	return known, rows.Err()
}

func (s *Store) QueueOrphan(ctx context.Context, path string, bytes int64) error {
	resolved, err := s.resolvedPath(path)
	if err != nil {
		return err
	}
	notBefore := ""
	if info, err := s.mediaInfo(resolved); err == nil {
		notBefore = info.ModTime().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	}
	var pathErr error
	path, pathErr = s.storedPath(path)
	if pathErr != nil {
		return pathErr
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO pending_file_deletions(path,size_bytes,created_at) VALUES(?,?,?)`, path, bytes, nowText()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE media_files SET not_before=MAX(not_before,?) WHERE path=? AND state='ready'`, notBefore, path); err != nil {
		return err
	}
	return tx.Commit()
}

// Activating files and exchanging reservations for committed usage must be one
// transaction. A crash before commit leaves a recoverable processing job.
func (s *Store) CompleteJob(ctx context.Context, job UploadJob, track NewTrack, oldFiles []PendingFile) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	return s.completeJob(ctx, job, track, oldFiles, "processing")
}

func (s *Store) ConfirmUpload(ctx context.Context, job UploadJob, oldFiles []PendingFile) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	if !job.RequiresConfirmation || job.Candidate == nil {
		return Track{}, errors.New("任务无需确认")
	}
	return s.completeJob(ctx, job, *job.Candidate, oldFiles, "queued")
}

func (s *Store) completeJob(ctx context.Context, job UploadJob, track NewTrack, oldFiles []PendingFile, expected string) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Track{}, err
	}
	defer tx.Rollback()
	defaultPlaylistID, playlistErr := defaultPlaylistTx(ctx, tx)
	if playlistErr != nil {
		return Track{}, playlistErr
	}
	var state string
	var playlistID string
	var reserved int64
	if err = tx.QueryRowContext(ctx, `SELECT state,reserved_bytes,playlist_id FROM upload_jobs WHERE id=? AND owner_user_id=?`, job.ID, currentuser.ID(ctx)).Scan(&state, &reserved, &playlistID); err != nil {
		return Track{}, err
	}
	if state != expected || track.SizeBytes > reserved {
		return Track{}, errors.New("invalid job completion")
	}
	if expected == "queued" {
		var pending, targetTitle string
		if err = tx.QueryRowContext(ctx, `SELECT pending_candidate FROM upload_jobs WHERE id=? AND owner_user_id=?`, job.ID, currentuser.ID(ctx)).Scan(&pending); err != nil {
			return Track{}, err
		}
		if pending == "" {
			return Track{}, errors.New("任务无需确认")
		}
		if err = tx.QueryRowContext(ctx, `SELECT title FROM tracks WHERE id=? AND owner_user_id=? AND deleted_at IS NULL`, job.TargetTrackID, currentuser.ID(ctx)).Scan(&targetTitle); err != nil {
			return Track{}, err
		}
		if !strings.EqualFold(strings.TrimSpace(targetTitle), strings.TrimSpace(track.Title)) {
			return Track{}, errors.New("原歌曲名称已改变，请取消后重新上传")
		}
	}
	id := track.ID
	if job.TargetTrackID == "" {
		duplicate, queryErr := duplicateTitle(ctx, tx, track.Title)
		if queryErr != nil {
			return Track{}, queryErr
		}
		if duplicate != "" {
			storedCandidate, pathErr := s.newTrackPaths(track, false)
			if pathErr != nil {
				return Track{}, pathErr
			}
			candidate, marshalErr := json.Marshal(storedCandidate)
			if marshalErr != nil {
				return Track{}, marshalErr
			}
			_, err = tx.ExecContext(ctx, `UPDATE upload_jobs SET state='queued',target_track_id=?,pending_candidate=?,reserved_bytes=?,updated_at=? WHERE id=? AND owner_user_id=?`, duplicate, string(candidate), track.SizeBytes, nowText(), job.ID, currentuser.ID(ctx))
			if err != nil {
				return Track{}, err
			}
			if err = tx.Commit(); err != nil {
				return Track{}, err
			}
			return Track{}, ErrUploadConflict
		}
		err = s.insertTrackTx(ctx, tx, track)
		if err == nil && playlistID != "" && playlistID != defaultPlaylistID {
			var exists bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM playlists WHERE id=? AND owner_user_id=?)`, playlistID, currentuser.ID(ctx)).Scan(&exists)
			if err == nil && exists {
				err = addTrackTx(ctx, tx, playlistID, track.ID, job.ID+"-upload-playlist")
			}
		}
	} else {
		id = job.TargetTrackID
		err = s.replaceTrackTx(ctx, tx, id, track, oldFiles)
	}
	if err != nil {
		return Track{}, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE upload_jobs SET state='succeeded',track_id=?,reserved_bytes=0,pending_candidate='',error='',updated_at=? WHERE id=? AND owner_user_id=? AND state=?`, id, nowText(), job.ID, currentuser.ID(ctx), expected)
	if err = requireOne(result, err); err != nil {
		return Track{}, err
	}
	if err = tx.Commit(); err != nil {
		return Track{}, err
	}
	return s.Track(ctx, id)
}
