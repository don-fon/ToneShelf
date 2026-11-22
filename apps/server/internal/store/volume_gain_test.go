package store

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

func TestVolumeGainMigrationPreservesRelationsAndRestarts(t *testing.T) {
	ctx := testContext()
	path := filepath.Join(t.TempDir(), "gain.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = goose.DownTo(s.db, ".", 18); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"song", "trash"} {
		if _, err = s.InsertTrack(ctx, NewTrack{ID: id, Title: id, OriginalPath: id, PlayablePath: id, DurationSeconds: 10, SizeBytes: 1}); err != nil {
			t.Fatal(err)
		}
	}
	note := "unchanged note"
	if _, err = s.UpdateTrack(ctx, "song", 2, 0, nil, .8, "lyrics", nil, nil, nil, nil, nil, &note); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreatePlaylist(ctx, "legacy", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err = s.AddTrack(ctx, "legacy", "song", "legacy-item"); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveTag(ctx, "tag", "日语", true); err != nil {
		t.Fatal(err)
	}
	if err = s.SetTrackTags(ctx, []string{"song", "trash"}, []string{"tag"}, "add"); err != nil {
		t.Fatal(err)
	}
	if err = s.SoftDeleteTrack(ctx, "trash", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `CREATE TABLE gain_audit(id TEXT); CREATE TRIGGER gain_track_update AFTER UPDATE ON tracks BEGIN INSERT INTO gain_audit VALUES (new.id); END;`); err != nil {
		t.Fatal(err)
	}
	// Simulate a stop after the schema transaction but before goose's version write.
	if err = migrateVolumeLimit(ctx, s.db, 2); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.Track(ctx, "song")
	if err != nil || old.VolumeRatio != .8 || old.Note != note || old.BaseRandomWeight != 2 || len(old.TagIDs) != 1 {
		t.Fatalf("migration lost state: %+v %v", old, err)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM playlist_items WHERE playlist_id='legacy'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("membership lost: %d %v", count, err)
	}
	trash, err := s.Trash(ctx)
	if err != nil || len(trash) != 1 {
		t.Fatalf("trash lost: %+v %v", trash, err)
	}
	for _, volume := range []float64{0, .8, 1, 1.5, 2} {
		got, err := s.UpdateTrack(ctx, "song", 2, 0, nil, volume, "lyrics")
		if err != nil || got.VolumeRatio != volume {
			t.Fatalf("gain %g: %+v %v", volume, got, err)
		}
	}
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM gain_audit`).Scan(&count); err != nil || count != 5 {
		t.Fatalf("trigger lost: %d %v", count, err)
	}
	for _, volume := range []float64{-.1, 2.01, math.Inf(1), math.NaN()} {
		if _, err = s.UpdateTrack(ctx, "song", 2, 0, nil, volume, "lyrics"); err == nil {
			t.Fatalf("invalid gain accepted: %g", volume)
		}
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE tracks SET volume_ratio=2.1 WHERE id='song'`); err == nil {
		t.Fatal("database constraint missing")
	}
	if err = goose.DownTo(s.db, ".", 18); err == nil {
		t.Fatal("unsafe downgrade accepted amplified settings")
	}
	var enabled int
	if err = s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil || enabled != 1 {
		t.Fatal("foreign key enforcement not restored", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Track(ctx, "song")
	if err != nil || got.VolumeRatio != 2 {
		t.Fatalf("restart lost gain: %+v %v", got, err)
	}
	if _, err = s.ReplaceTrack(ctx, "song", NewTrack{OriginalPath: "new", PlayablePath: "new", DurationSeconds: 10, SizeBytes: 1}, nil); err != nil {
		t.Fatal(err)
	}
	got, err = s.Track(ctx, "song")
	if err != nil || got.VolumeRatio != 2 {
		t.Fatalf("replacement lost gain: %+v %v", got, err)
	}
}

func TestVolumeGainMigrationFailureRollsBackAndCanRetry(t *testing.T) {
	s := openTestStore(t)
	ctx := testContext()
	if err := goose.DownTo(s.db, ".", 18); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF; INSERT INTO track_tags(track_id,tag_id) VALUES('missing','missing'); PRAGMA foreign_keys=ON;`); err != nil {
		t.Fatal(err)
	}
	if err := migrateVolumeLimit(ctx, s.db, 2); err == nil {
		t.Fatal("corrupt foreign key accepted")
	}
	var ddl string
	if err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE name='tracks'`).Scan(&ddl); err != nil || !strings.Contains(ddl, "volume_ratio <= 1") {
		t.Fatal("failed migration committed schema", err)
	}
	var enabled int
	s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled)
	if enabled != 1 {
		t.Fatal("foreign keys disabled after rollback")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM track_tags WHERE track_id='missing'`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal("failed migration could not retry", err)
	}
}
