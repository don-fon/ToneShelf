package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
	"music-player/server/internal/currentuser"
)

const (
	DefaultUserID     = "default-user"
	DefaultPlaylistID = "default-playlist"
)

var ErrConfirmationRequired = errors.New("confirmation required")

type Store struct {
	db   *sql.DB
	root string
}

type Track struct {
	Note                 string   `json:"note"`
	TagIDs               []string `json:"tagIds"`
	CoverVersion         int64    `json:"-"`
	CoverURL             string   `json:"coverUrl,omitempty"`
	CoverPath            string   `json:"-"`
	ID                   string   `json:"id"`
	Title                string   `json:"title"`
	Artist               string   `json:"artist"`
	Album                string   `json:"album"`
	ContentType          string   `json:"contentType"`
	SizeBytes            int64    `json:"sizeBytes"`
	DurationSeconds      float64  `json:"durationSeconds"`
	BaseRandomWeight     float64  `json:"baseRandomWeight"`
	PlaybackStartSeconds float64  `json:"playbackStartSeconds"`
	PlaybackEndSeconds   *float64 `json:"playbackEndSeconds"`
	VolumeRatio          float64  `json:"volumeRatio"`
	Lyrics               string   `json:"lyrics"`
	LyricsLayout         string   `json:"lyricsLayout"`
	LyricsPrimaryLine    string   `json:"lyricsPrimaryLine"`
	OriginalAudioURL     string   `json:"originalAudioUrl"`
	OriginalContentType  string   `json:"originalContentType"`
	PlaybackIndexVersion int      `json:"-"`
	DurationProbeVersion int      `json:"-"`
	AudioURL             string   `json:"audioUrl"`
	OriginalPath         string   `json:"-"`
	PlayablePath         string   `json:"-"`
	FileName             string   `json:"fileName"`
	UploadedAt           string   `json:"uploadedAt"`
	AudioVersion         int64    `json:"audioVersion"`
	DeletedAt            *string  `json:"deletedAt,omitempty"`
	PurgeEligibleAt      *string  `json:"purgeEligibleAt,omitempty"`
	PurgeError           string   `json:"purgeError,omitempty"`
}

type Playlist struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	IsDefault bool    `json:"isDefault"`
	Tracks    []Track `json:"tracks"`
}

type NewTrack struct {
	CoverPath                                                                                        string
	ID, Title, Artist, Album, OriginalPath, PlayablePath, ContentType, FileName, OriginalContentType string
	SizeBytes                                                                                        int64
	DurationSeconds                                                                                  float64
	PlaybackIndexVersion                                                                             int
	DurationProbeVersion                                                                             int
}

type RemoveResult struct {
	TrackDeleted bool `json:"trackDeleted"`
}

type PendingFile struct {
	Path, LastError string
	SizeBytes       int64
}

func Open(ctx context.Context, path string, options ...Option) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{"PRAGMA foreign_keys=ON", "PRAGMA journal_mode=WAL", "PRAGMA busy_timeout=5000"} {
		if _, err = db.ExecContext(ctx, pragma); err != nil {
			db.Close()
			return nil, err
		}
	}
	s := &Store{db: db}
	for _, option := range options {
		if err = option(s); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err = s.migrate(context.WithValue(ctx, migrationRootKey{}, s.root)); err != nil {
		db.Close()
		return nil, err
	}
	if err = s.seed(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	goose.SetBaseFS(sub)
	if err = goose.SetDialect("sqlite3"); err != nil {
		return err
	}
	return goose.UpContext(ctx, s.db, ".")
}

func (s *Store) seed(ctx context.Context) error {
	return s.EnsureUser(ctx, DefaultUserID, "默认用户", DefaultPlaylistID)
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) PlaylistExists(ctx context.Context, id string) (bool, error) {
	if err := currentuser.Require(ctx); err != nil {
		return false, err
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM playlists WHERE id=? AND owner_user_id=?)`, id, currentuser.ID(ctx)).Scan(&exists)
	return exists, err
}

func (s *Store) Playlists(ctx context.Context) ([]Playlist, error) {
	if err := currentuser.Require(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,is_default FROM playlists WHERE owner_user_id=? ORDER BY is_default DESC, created_at`, currentuser.ID(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]Playlist, 0)
	for rows.Next() {
		var p Playlist
		if err = rows.Scan(&p.ID, &p.Name, &p.IsDefault); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	// SQLite intentionally uses one connection. Close this result set before
	// issuing the per-playlist queries so the connection is available again.
	if err = rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Tracks, err = s.tracksForPlaylist(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) tracksForPlaylist(ctx context.Context, playlistID string) ([]Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return nil, err
	}
	return s.queryTracks(ctx, `SELECT t.id,t.title,t.artist,t.album,t.content_type,t.size_bytes,t.duration_seconds,t.base_random_weight,t.playback_start_seconds,t.playback_end_seconds,t.volume_ratio,t.lyrics,t.lyrics_layout,t.lyrics_primary_line,t.original_path,t.playable_path,t.audio_version,t.original_content_type,t.playback_index_version,t.duration_probe_version,t.file_name,t.created_at,t.cover_path,t.cover_version,t.note
		FROM playlist_items pi JOIN tracks t ON t.id=pi.track_id JOIN playlists p ON p.id=pi.playlist_id
		WHERE pi.playlist_id=? AND t.deleted_at IS NULL AND t.owner_user_id=? AND p.owner_user_id=? ORDER BY pi.position`, playlistID, currentuser.ID(ctx), currentuser.ID(ctx))
}

func (s *Store) queryTracks(ctx context.Context, query string, args ...any) ([]Track, error) {
	return s.queryTracksWith(ctx, s.db, query, args...)
}

type trackQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) queryTracksWith(ctx context.Context, source trackQueryer, query string, args ...any) ([]Track, error) {
	rows, err := source.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Track, 0)
	for rows.Next() {
		var t Track
		var end sql.NullFloat64
		if err = rows.Scan(&t.ID, &t.Title, &t.Artist, &t.Album, &t.ContentType, &t.SizeBytes, &t.DurationSeconds, &t.BaseRandomWeight, &t.PlaybackStartSeconds, &end, &t.VolumeRatio, &t.Lyrics, &t.LyricsLayout, &t.LyricsPrimaryLine, &t.OriginalPath, &t.PlayablePath, &t.AudioVersion, &t.OriginalContentType, &t.PlaybackIndexVersion, &t.DurationProbeVersion, &t.FileName, &t.UploadedAt, &t.CoverPath, &t.CoverVersion, &t.Note); err != nil {
			return nil, err
		}
		if end.Valid {
			t.PlaybackEndSeconds = &end.Float64
		}
		if t.CoverPath != "" {
			t.CoverURL = fmt.Sprintf("/api/tracks/%s/cover?v=%d&c=%d", t.ID, t.AudioVersion, t.CoverVersion)
		}
		t.AudioURL = fmt.Sprintf("/api/tracks/%s/audio?v=%d", t.ID, t.AudioVersion)
		if t.OriginalContentType != "audio/aac" {
			t.OriginalAudioURL = fmt.Sprintf("/api/tracks/%s/audio?source=original&v=%d", t.ID, t.AudioVersion)
		}
		t, err = s.resolveTrack(t)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Track(ctx context.Context, id string) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	var t Track
	var end sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `SELECT id,title,artist,album,content_type,size_bytes,duration_seconds,base_random_weight,playback_start_seconds,playback_end_seconds,volume_ratio,lyrics,lyrics_layout,lyrics_primary_line,original_path,playable_path,audio_version,original_content_type,playback_index_version,duration_probe_version,file_name,created_at,cover_path,cover_version,note FROM tracks WHERE id=? AND owner_user_id=? AND deleted_at IS NULL`, id, currentuser.ID(ctx)).Scan(&t.ID, &t.Title, &t.Artist, &t.Album, &t.ContentType, &t.SizeBytes, &t.DurationSeconds, &t.BaseRandomWeight, &t.PlaybackStartSeconds, &end, &t.VolumeRatio, &t.Lyrics, &t.LyricsLayout, &t.LyricsPrimaryLine, &t.OriginalPath, &t.PlayablePath, &t.AudioVersion, &t.OriginalContentType, &t.PlaybackIndexVersion, &t.DurationProbeVersion, &t.FileName, &t.UploadedAt, &t.CoverPath, &t.CoverVersion, &t.Note)
	if end.Valid {
		t.PlaybackEndSeconds = &end.Float64
	}
	if t.CoverPath != "" {
		t.CoverURL = fmt.Sprintf("/api/tracks/%s/cover?v=%d&c=%d", t.ID, t.AudioVersion, t.CoverVersion)
	}
	t.AudioURL = fmt.Sprintf("/api/tracks/%s/audio?v=%d", t.ID, t.AudioVersion)
	if t.OriginalContentType != "audio/aac" {
		t.OriginalAudioURL = fmt.Sprintf("/api/tracks/%s/audio?source=original&v=%d", t.ID, t.AudioVersion)
	}
	if err != nil {
		return t, err
	}
	rows, tagErr := s.db.QueryContext(ctx, `SELECT tag_id FROM track_tags tt JOIN tags tag ON tag.id=tt.tag_id WHERE tt.track_id=? AND tag.owner_user_id=? ORDER BY tag_id`, id, currentuser.ID(ctx))
	if tagErr != nil {
		return t, tagErr
	}
	t.TagIDs = []string{}
	for rows.Next() {
		var tag string
		if tagErr = rows.Scan(&tag); tagErr != nil {
			rows.Close()
			return t, tagErr
		}
		t.TagIDs = append(t.TagIDs, tag)
	}
	tagErr = rows.Err()
	rows.Close()
	if tagErr != nil {
		return t, tagErr
	}
	return s.resolveTrack(t)
}

func (s *Store) InsertTrack(ctx context.Context, n NewTrack) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Track{}, err
	}
	defer tx.Rollback()
	if err = s.insertTrackTx(ctx, tx, n); err != nil {
		return Track{}, err
	}
	if err = tx.Commit(); err != nil {
		return Track{}, err
	}
	return s.Track(ctx, n.ID)
}

func (s *Store) insertTrackTx(ctx context.Context, tx *sql.Tx, n NewTrack) error {
	var pathErr error
	n, pathErr = s.newTrackPaths(n, false)
	if pathErr != nil {
		return pathErr
	}
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	now := nowText()
	defaultPlaylistID, err := defaultPlaylistTx(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO tracks(id,owner_user_id,title,artist,album,original_path,playable_path,content_type,size_bytes,duration_seconds,file_name,created_at,updated_at,original_content_type,playback_index_version,duration_probe_version,cover_path,cover_scan_version) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)`, n.ID, currentuser.ID(ctx), n.Title, n.Artist, n.Album, n.OriginalPath, n.PlayablePath, n.ContentType, n.SizeBytes, n.DurationSeconds, n.FileName, now, now, n.OriginalContentType, n.PlaybackIndexVersion, n.DurationProbeVersion, n.CoverPath)
	if err != nil {
		return err
	}
	var pos int
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM playlist_items WHERE playlist_id=?`, defaultPlaylistID).Scan(&pos); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO playlist_items(id,playlist_id,track_id,position,created_at) VALUES(?,?,?,?,?)`, n.ID+"-default", defaultPlaylistID, n.ID, pos, now); err != nil {
		return err
	}
	return s.refreshTrackMediaTx(ctx, tx, n.ID)
}

func (s *Store) UpdateTrack(ctx context.Context, id string, weight, start float64, end *float64, volume float64, lyrics string, optional ...*string) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	if weight <= 0 || start < 0 || volume < 0 || volume > 2 || math.IsNaN(volume) || math.IsInf(volume, 0) {
		return Track{}, errors.New("invalid track settings")
	}
	var title, artist *string
	if len(optional) > 0 {
		title = optional[0]
	}
	if len(optional) > 1 {
		artist = optional[1]
	}
	var note *string
	if len(optional) > 5 {
		note = optional[5]
	}
	var layout, primary *string
	if len(optional) > 2 {
		layout = optional[2]
	}
	if len(optional) > 3 {
		primary = optional[3]
	}
	if layout != nil && *layout != "timestamp" && *layout != "separate" {
		return Track{}, errors.New("invalid lyrics layout")
	}
	if primary != nil && *primary != "first" && *primary != "last" {
		return Track{}, errors.New("invalid lyrics primary line")
	}
	if title != nil {
		trimmed := strings.TrimSpace(*title)
		if trimmed == "" {
			return Track{}, errors.New("title is required")
		}
		title = &trimmed
	}
	if artist != nil {
		trimmed := strings.TrimSpace(*artist)
		artist = &trimmed
	}
	t, err := s.Track(ctx, id)
	if err != nil {
		return Track{}, err
	}
	if title != nil && *title == t.Title {
		title = nil
	}
	if artist != nil && *artist == t.Artist {
		artist = nil
	}
	endValue := any(nil)
	if end != nil {
		if *end <= start || *end > t.DurationSeconds {
			return Track{}, errors.New("invalid playback range")
		}
		endValue = *end
	} else if start >= t.DurationSeconds {
		return Track{}, errors.New("invalid playback range")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Track{}, err
	}
	defer tx.Rollback()
	if len(optional) > 4 && optional[4] != nil {
		var tags []string
		if err = json.Unmarshal([]byte(*optional[4]), &tags); err != nil {
			return Track{}, err
		}
		if err = validateTagsTx(ctx, tx, tags, false); err != nil {
			return Track{}, err
		}
		if err = replaceTrackTagsTx(ctx, tx, id, tags); err != nil {
			return Track{}, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE tracks SET note=COALESCE(?,note),title=COALESCE(?,title),artist=COALESCE(?,artist),custom_title=CASE WHEN ? IS NULL THEN custom_title ELSE 1 END,custom_artist=CASE WHEN ? IS NULL THEN custom_artist ELSE 1 END,base_random_weight=?,playback_start_seconds=?,playback_end_seconds=?,volume_ratio=?,lyrics=?,lyrics_layout=COALESCE(?,lyrics_layout),lyrics_primary_line=COALESCE(?,lyrics_primary_line),updated_at=? WHERE id=? AND owner_user_id=?`, note, title, artist, title, artist, weight, start, endValue, volume, ensureLyricsOffset(lyrics), layout, primary, time.Now().UTC().Format(time.RFC3339Nano), id, currentuser.ID(ctx))
	if err != nil {
		return Track{}, err
	}
	if err = tx.Commit(); err != nil {
		return Track{}, err
	}
	return s.Track(ctx, id)
}

func (s *Store) CreatePlaylist(ctx context.Context, id, name string) (Playlist, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Playlist{}, err
	}
	if name == "" {
		return Playlist{}, errors.New("name is required")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `INSERT INTO playlists(id,owner_user_id,name,is_default,created_at,updated_at) VALUES(?,?,?,?,?,?)`, id, currentuser.ID(ctx), name, 0, now, now)
	return Playlist{ID: id, Name: name, Tracks: []Track{}}, err
}

func (s *Store) AddTrack(ctx context.Context, playlistID, trackID, itemID string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	var pos int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM playlist_items WHERE playlist_id=?`, playlistID).Scan(&pos); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO playlist_items(id,playlist_id,track_id,position,created_at) SELECT ?,p.id,t.id,?,? FROM playlists p,tracks t WHERE p.id=? AND p.owner_user_id=? AND t.id=? AND t.owner_user_id=? AND t.deleted_at IS NULL`, itemID, pos, time.Now().UTC().Format(time.RFC3339Nano), playlistID, currentuser.ID(ctx), trackID, currentuser.ID(ctx))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) RenamePlaylist(ctx context.Context, id, name string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("name is required")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE playlists SET name=?,updated_at=? WHERE id=? AND owner_user_id=? AND is_default=0`, name, nowText(), id, currentuser.ID(ctx))
	return requireOne(result, err)
}

func (s *Store) DeletePlaylist(ctx context.Context, id string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defaultPlaylistID, playlistErr := defaultPlaylistTx(ctx, tx)
	if playlistErr != nil {
		return playlistErr
	}
	rows, err := tx.QueryContext(ctx, `SELECT pi.track_id FROM playlist_items pi JOIN tracks t ON t.id=pi.track_id WHERE pi.playlist_id=? AND t.owner_user_id=? AND t.deleted_at IS NULL`, id, currentuser.ID(ctx))
	if err != nil {
		return err
	}
	var trackIDs []string
	for rows.Next() {
		var trackID string
		if err = rows.Scan(&trackID); err != nil {
			rows.Close()
			return err
		}
		trackIDs = append(trackIDs, trackID)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM playlists WHERE id=? AND owner_user_id=? AND is_default=0`, id, currentuser.ID(ctx))
	if err = requireOne(result, err); err != nil {
		return err
	}
	for _, trackID := range trackIDs {
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playlist_items pi JOIN playlists p ON p.id=pi.playlist_id WHERE pi.track_id=? AND p.owner_user_id=?`, trackID, currentuser.ID(ctx)).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if err = addTrackTx(ctx, tx, defaultPlaylistID, trackID, trackID+"-restored-"+time.Now().Format("150405.000000000")); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) RemoveTrackFromPlaylist(ctx context.Context, playlistID, trackID string, confirmDelete bool, now time.Time) (RemoveResult, error) {
	if err := currentuser.Require(ctx); err != nil {
		return RemoveResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RemoveResult{}, err
	}
	defer tx.Rollback()
	defaultPlaylistID, playlistErr := defaultPlaylistTx(ctx, tx)
	if playlistErr != nil {
		return RemoveResult{}, playlistErr
	}
	var isDefault bool
	if err = tx.QueryRowContext(ctx, `SELECT is_default FROM playlists WHERE id=? AND owner_user_id=?`, playlistID, currentuser.ID(ctx)).Scan(&isDefault); err != nil {
		return RemoveResult{}, err
	}
	var memberships int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playlist_items pi JOIN playlists p ON p.id=pi.playlist_id WHERE pi.track_id=? AND p.owner_user_id=?`, trackID, currentuser.ID(ctx)).Scan(&memberships); err != nil {
		return RemoveResult{}, err
	}
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playlist_items pi JOIN tracks t ON t.id=pi.track_id WHERE pi.playlist_id=? AND pi.track_id=? AND t.owner_user_id=? AND t.deleted_at IS NULL`, playlistID, trackID, currentuser.ID(ctx)).Scan(&exists); err != nil || exists != 1 {
		if err == nil {
			err = sql.ErrNoRows
		}
		return RemoveResult{}, err
	}
	if isDefault && memberships == 1 {
		if !confirmDelete {
			return RemoveResult{}, ErrConfirmationRequired
		}
		if err = softDeleteTrackTx(ctx, tx, trackID, now); err != nil {
			return RemoveResult{}, err
		}
		if err = tx.Commit(); err != nil {
			return RemoveResult{}, err
		}
		return RemoveResult{TrackDeleted: true}, nil
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM playlist_items WHERE playlist_id=? AND track_id=?`, playlistID, trackID); err != nil {
		return RemoveResult{}, err
	}
	if memberships == 1 {
		if err = addTrackTx(ctx, tx, defaultPlaylistID, trackID, trackID+"-fallback-"+time.Now().Format("150405.000000000")); err != nil {
			return RemoveResult{}, err
		}
	}
	if err = compactPlaylistTx(ctx, tx, playlistID); err != nil {
		return RemoveResult{}, err
	}
	return RemoveResult{}, tx.Commit()
}

func (s *Store) SoftDeleteTrack(ctx context.Context, id string, now time.Time) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = softDeleteTrackTx(ctx, tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Trash(ctx context.Context) ([]Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,title,artist,album,content_type,size_bytes,duration_seconds,base_random_weight,playback_start_seconds,playback_end_seconds,volume_ratio,lyrics,lyrics_layout,lyrics_primary_line,original_path,playable_path,audio_version,original_content_type,playback_index_version,duration_probe_version,file_name,created_at,deleted_at,purge_eligible_at,purge_error,cover_path,cover_version,note FROM tracks WHERE owner_user_id=? AND deleted_at IS NOT NULL ORDER BY deleted_at DESC`, currentuser.ID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Track, 0)
	for rows.Next() {
		track, scanErr := s.scanTrashTrack(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, track)
	}
	return out, rows.Err()
}

func (s *Store) RestoreTrack(ctx context.Context, id, itemID string) (Track, error) {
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
	result, err := tx.ExecContext(ctx, `UPDATE tracks SET deleted_at=NULL,purge_eligible_at=NULL,purge_error='',updated_at=? WHERE id=? AND owner_user_id=? AND deleted_at IS NOT NULL`, nowText(), id, currentuser.ID(ctx))
	if err = requireOne(result, err); err != nil {
		return Track{}, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playlist_items pi JOIN playlists p ON p.id=pi.playlist_id WHERE pi.track_id=? AND p.owner_user_id=?`, id, currentuser.ID(ctx)).Scan(&count); err != nil {
		return Track{}, err
	}
	if count == 0 {
		if err = addTrackTx(ctx, tx, defaultPlaylistID, id, itemID); err != nil {
			return Track{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Track{}, err
	}
	return s.Track(ctx, id)
}

func (s *Store) ReplaceTrack(ctx context.Context, id string, replacement NewTrack, oldFiles []PendingFile) (Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return Track{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Track{}, err
	}
	defer tx.Rollback()
	if err = s.replaceTrackTx(ctx, tx, id, replacement, oldFiles); err != nil {
		return Track{}, err
	}
	if err = tx.Commit(); err != nil {
		return Track{}, err
	}
	return s.Track(ctx, id)
}

func (s *Store) replaceTrackTx(ctx context.Context, tx *sql.Tx, id string, replacement NewTrack, oldFiles []PendingFile) error {
	var pathErr error
	replacement, pathErr = s.newTrackPaths(replacement, false)
	if pathErr != nil {
		return pathErr
	}
	oldFiles, pathErr = s.filePaths(oldFiles)
	if pathErr != nil {
		return pathErr
	}
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	var err error
	var oldOriginal, oldPlayable, oldCover string
	var start float64
	var end sql.NullFloat64
	if err = tx.QueryRowContext(ctx, `SELECT original_path,playable_path,cover_path,playback_start_seconds,playback_end_seconds FROM tracks WHERE id=? AND owner_user_id=? AND deleted_at IS NULL`, id, currentuser.ID(ctx)).Scan(&oldOriginal, &oldPlayable, &oldCover, &start, &end); err != nil {
		return err
	}
	if len(oldFiles) > 0 {
		matches := make(map[string]bool)
		for _, file := range oldFiles {
			matches[file.Path] = true
		}
		if !matches[oldOriginal] || !matches[oldPlayable] || (oldCover != "" && !matches[oldCover]) {
			return errors.New("音频已被另一任务替换，请重新上传")
		}
	}
	if oldCover != "" && replacement.CoverPath != oldCover {
		// Preserve the current artwork; any newly extracted cover is a discarded candidate.
		coverSize := int64(-1)
		for _, file := range oldFiles {
			if file.Path == oldCover {
				coverSize = file.SizeBytes
				break
			}
		}
		if coverSize < 0 {
			coverPath, err := s.resolvedPath(oldCover)
			if err != nil {
				return err
			}
			coverInfo, err := os.Stat(coverPath)
			if err != nil {
				return err
			}
			coverSize = coverInfo.Size()
		}
		replacement.SizeBytes += coverSize
		if replacement.CoverPath != "" {
			candidatePath, err := s.resolvedPath(replacement.CoverPath)
			if err != nil {
				return err
			}
			candidateInfo, err := os.Stat(candidatePath)
			if err != nil {
				return err
			}
			replacement.SizeBytes -= candidateInfo.Size()
			if _, err = tx.ExecContext(ctx, `INSERT INTO pending_file_deletions(path,size_bytes,created_at) VALUES(?,?,?) ON CONFLICT(path) DO UPDATE SET size_bytes=excluded.size_bytes,last_error=''`, replacement.CoverPath, candidateInfo.Size(), nowText()); err != nil {
				return err
			}
		}
		replacement.CoverPath = oldCover
	}
	endValue := any(nil)
	if start >= replacement.DurationSeconds {
		start = 0
	} else if end.Valid && end.Float64 <= replacement.DurationSeconds {
		endValue = end.Float64
	}
	for _, file := range oldFiles {
		if file.Path == "" || file.Path == replacement.OriginalPath || file.Path == replacement.PlayablePath || file.Path == replacement.CoverPath {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO pending_file_deletions(path,size_bytes,created_at) VALUES(?,?,?) ON CONFLICT(path) DO UPDATE SET size_bytes=excluded.size_bytes,last_error=''`, file.Path, file.SizeBytes, nowText()); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE tracks SET cover_path=?,cover_scan_version=1,cover_version=cover_version+1,artist=CASE WHEN custom_artist=1 THEN artist ELSE ? END,album=?,file_name=?,original_content_type=?,playback_index_version=?,duration_probe_version=?,original_path=?,playable_path=?,content_type=?,size_bytes=?,duration_seconds=?,playback_start_seconds=?,playback_end_seconds=?,audio_version=audio_version+1,updated_at=? WHERE id=? AND owner_user_id=? AND original_path=? AND playable_path=?`, replacement.CoverPath, replacement.Artist, replacement.Album, replacement.FileName, replacement.OriginalContentType, replacement.PlaybackIndexVersion, replacement.DurationProbeVersion, replacement.OriginalPath, replacement.PlayablePath, replacement.ContentType, replacement.SizeBytes, replacement.DurationSeconds, start, endValue, nowText(), id, currentuser.ID(ctx), oldOriginal, oldPlayable)
	if err = requireOne(result, err); err != nil {
		return err
	}
	return s.refreshTrackMediaTx(ctx, tx, id)
}

func (s *Store) PendingFiles(ctx context.Context) ([]PendingFile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path,size_bytes,last_error FROM media_files WHERE not_before<=? AND NOT (`+mediaReferencedSQL+`) ORDER BY path`, nowText())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingFile
	for rows.Next() {
		var file PendingFile
		if err = rows.Scan(&file.Path, &file.SizeBytes, &file.LastError); err != nil {
			return nil, err
		}
		file.Path, err = s.resolvedPath(file.Path)
		if err != nil {
			return nil, err
		}
		out = append(out, file)
	}
	return out, rows.Err()
}

func (s *Store) CompletePendingFile(ctx context.Context, path string) error {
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
	var unsafe bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_files WHERE path=? AND (state<>'deleting' OR (`+mediaReferencedSQL+`)))`, path).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return errors.New("cannot complete unclaimed or referenced media deletion")
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM pending_file_deletions WHERE path=?`, path); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM media_files WHERE path=? AND NOT (`+mediaReferencedSQL+`)`, path); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) FailPendingFile(ctx context.Context, path string, failure error) error {
	var pathErr error
	path, pathErr = s.storedPath(path)
	if pathErr != nil {
		return pathErr
	}
	_, err := s.db.ExecContext(ctx, `UPDATE media_files SET last_error=? WHERE path=?`, failure.Error(), path)
	return err
}

func (s *Store) PurgeCandidates(ctx context.Context, now time.Time) ([]Track, error) {
	if err := currentuser.Require(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,title,artist,album,content_type,size_bytes,duration_seconds,base_random_weight,playback_start_seconds,playback_end_seconds,volume_ratio,lyrics,lyrics_layout,lyrics_primary_line,original_path,playable_path,audio_version,original_content_type,playback_index_version,duration_probe_version,file_name,created_at,deleted_at,purge_eligible_at,purge_error,cover_path,cover_version,note FROM tracks WHERE owner_user_id=? AND deleted_at IS NOT NULL AND purge_eligible_at<=? ORDER BY purge_eligible_at`, currentuser.ID(ctx), now.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Track
	for rows.Next() {
		track, scanErr := s.scanTrashTrack(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, track)
	}
	return out, rows.Err()
}

func (s *Store) PurgeTrack(ctx context.Context, id string, now time.Time) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM tracks WHERE id=? AND owner_user_id=? AND deleted_at IS NOT NULL AND purge_eligible_at<=?`, id, currentuser.ID(ctx), now.UTC().Format(time.RFC3339Nano))
	return requireOne(result, err)
}

func (s *Store) RecordPurgeError(ctx context.Context, id string, failure error) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE tracks SET purge_error=? WHERE id=? AND owner_user_id=?`, failure.Error(), id, currentuser.ID(ctx))
	return requireOne(result, err)
}

func (s *Store) Usage(ctx context.Context) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT `+usageSQL).Scan(&n)
	return n.Int64, err
}

func softDeleteTrackTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	deleted := now.UTC()
	result, err := tx.ExecContext(ctx, `UPDATE tracks SET deleted_at=?,purge_eligible_at=?,purge_error='',updated_at=? WHERE id=? AND owner_user_id=? AND deleted_at IS NULL`, deleted.Format(time.RFC3339Nano), deleted.Add(72*time.Hour).Format(time.RFC3339Nano), deleted.Format(time.RFC3339Nano), id, currentuser.ID(ctx))
	return requireOne(result, err)
}

func addTrackTx(ctx context.Context, tx *sql.Tx, playlistID, trackID, itemID string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	var position int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM playlist_items WHERE playlist_id=?`, playlistID).Scan(&position); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO playlist_items(id,playlist_id,track_id,position,created_at) SELECT ?,p.id,t.id,?,? FROM playlists p,tracks t WHERE p.id=? AND p.owner_user_id=? AND t.id=? AND t.owner_user_id=? AND t.deleted_at IS NULL`, itemID, position, nowText(), playlistID, currentuser.ID(ctx), trackID, currentuser.ID(ctx))
	return requireOne(result, err)
}

func compactPlaylistTx(ctx context.Context, tx *sql.Tx, playlistID string) error {
	if err := currentuser.Require(ctx); err != nil {
		return err
	}
	var owned string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM playlists WHERE id=? AND owner_user_id=?`, playlistID, currentuser.ID(ctx)).Scan(&owned); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM playlist_items WHERE playlist_id=? ORDER BY position`, playlistID)
	if err != nil {
		return err
	}
	var itemIDs []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		itemIDs = append(itemIDs, id)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for position, id := range itemIDs {
		if _, err = tx.ExecContext(ctx, `UPDATE playlist_items SET position=? WHERE id=?`, position, id); err != nil {
			return err
		}
	}
	return nil
}

type scanner interface{ Scan(...any) error }

func (s *Store) scanTrashTrack(row scanner) (Track, error) {
	var track Track
	var end sql.NullFloat64
	var deleted, eligible sql.NullString
	err := row.Scan(&track.ID, &track.Title, &track.Artist, &track.Album, &track.ContentType, &track.SizeBytes, &track.DurationSeconds, &track.BaseRandomWeight, &track.PlaybackStartSeconds, &end, &track.VolumeRatio, &track.Lyrics, &track.LyricsLayout, &track.LyricsPrimaryLine, &track.OriginalPath, &track.PlayablePath, &track.AudioVersion, &track.OriginalContentType, &track.PlaybackIndexVersion, &track.DurationProbeVersion, &track.FileName, &track.UploadedAt, &deleted, &eligible, &track.PurgeError, &track.CoverPath, &track.CoverVersion, &track.Note)
	if end.Valid {
		track.PlaybackEndSeconds = &end.Float64
	}
	if deleted.Valid {
		track.DeletedAt = &deleted.String
	}
	if eligible.Valid {
		track.PurgeEligibleAt = &eligible.String
	}
	if err != nil {
		return track, err
	}
	return s.resolveTrack(track)
}

func requireOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func nowText() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Store) String() string { return fmt.Sprintf("Store(%p)", s.db) }
