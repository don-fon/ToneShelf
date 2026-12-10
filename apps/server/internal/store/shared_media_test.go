package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"music-player/server/internal/currentuser"
)

func sharedFixture(t *testing.T) (*Store, string, string) {
	t.Helper()
	root := t.TempDir()
	db := filepath.Join(root, "music.db")
	s, err := Open(testContext(), db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, root, db
}
func sharedFile(t *testing.T, root, name string, size int64) string {
	t.Helper()
	p := filepath.Join(root, "media", name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, size), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}
func expectUsage(t *testing.T, s *Store, used, reserved int64) {
	t.Helper()
	u, r, err := s.Quota(context.Background())
	if err != nil || u != used || r != reserved {
		t.Fatalf("quota=%d+%d expected=%d+%d: %v", u, r, used, reserved, err)
	}
}
func purgeShared(t *testing.T, s *Store, ctx context.Context, id string) {
	t.Helper()
	if err := s.SoftDeleteTrack(ctx, id, time.Now().Add(-73*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTrack(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
}
func cleanShared(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	files, err := s.PendingFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		ok, err := s.ClaimPendingFile(ctx, f.Path)
		if err != nil || !ok {
			t.Fatalf("claim %+v %v", f, err)
		}
		if err = s.RemoveClaimedMedia(ctx, f.Path); err != nil {
			t.Fatal(err)
		}
		if err = s.CompletePendingFile(ctx, f.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSharedMediaCrossAccountReplacementTrashAndRestart(t *testing.T) {
	s, root, db := sharedFixture(t)
	ctx := testContext()
	other := currentuser.WithID(ctx, "other")
	if err := s.EnsureUser(ctx, "other", "Other", "other-list"); err != nil {
		t.Fatal(err)
	}
	original := sharedFile(t, root, "originals/source.flac", 10)
	playable := sharedFile(t, root, "playable/source.mp3", 20)
	cover := sharedFile(t, root, "playable/cover.jpg", 3)
	n := NewTrack{ID: "a", Title: "A", OriginalPath: original, PlayablePath: playable, CoverPath: cover, SizeBytes: 999, DurationSeconds: 10}
	if _, err := s.InsertTrack(ctx, n); err != nil {
		t.Fatal(err)
	}
	n.ID = "b"
	n.Title = "B"
	if _, err := s.InsertTrack(other, n); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, s, 33, 0)
	if err := s.CompletePendingFile(ctx, original); err == nil {
		t.Fatal("referenced file registry removed")
	}
	if _, err := s.Track(ctx, "b"); err == nil {
		t.Fatal("foreign song readable")
	}
	if _, err := s.UpdateTrack(other, "b", 3, 1, nil, .4, "different lyrics"); err != nil {
		t.Fatal(err)
	}
	a, err := s.Track(ctx, "a")
	if err != nil || a.BaseRandomWeight != 1 || a.Lyrics != "" || a.SizeBytes != 33 {
		t.Fatalf("shared metadata leaked: %+v %v", a, err)
	}
	next := sharedFile(t, root, "originals/new.mp3", 5)
	if _, err = s.ReplaceTrack(ctx, "a", NewTrack{OriginalPath: next, PlayablePath: next, SizeBytes: 5, DurationSeconds: 10}, []PendingFile{{Path: original, SizeBytes: 10}, {Path: playable, SizeBytes: 20}, {Path: cover, SizeBytes: 3}}); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, s, 38, 0)
	cleanShared(t, s)
	if _, err = os.Stat(original); err != nil {
		t.Fatal("other account's audio deleted", err)
	}
	if err = s.SoftDeleteTrack(other, "b", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err = s.PurgeTrack(other, "b", time.Now()); err == nil {
		t.Fatal("trash retention bypassed")
	}
	cleanShared(t, s)
	expectUsage(t, s, 38, 0)
	if _, err = s.RestoreTrack(other, "b", "restore-b"); err != nil {
		t.Fatal(err)
	}
	purgeShared(t, s, other, "b")
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	cleanShared(t, reopened)
	expectUsage(t, reopened, 8, 0)
	if _, err = os.Stat(cover); err != nil {
		t.Fatal("retained artwork deleted", err)
	}
	purgeShared(t, reopened, ctx, "a")
	cleanShared(t, reopened)
	expectUsage(t, reopened, 0, 0)
}

func TestSharedMediaJobPinDeletionClaimAndCrashRecovery(t *testing.T) {
	s, root, db := sharedFixture(t)
	ctx := testContext()
	p := sharedFile(t, root, "originals/shared.mp3", 9)
	n := NewTrack{ID: "a", OriginalPath: p, PlayablePath: p, SizeBytes: 9, DurationSeconds: 10}
	track, err := s.InsertTrack(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE tracks SET cover_scan_version=0 WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if err = s.ScheduleCover(ctx, track, "reader", filepath.Join(root, "media", "playable", "reader.jpg")); err != nil {
		t.Fatal(err)
	}
	// A running reader must keep the file even after its song is purged.
	purgeShared(t, s, ctx, "a")
	if ok, err := s.ClaimPendingFile(ctx, p); err != nil || ok {
		t.Fatalf("active job pin lost: %v %v", ok, err)
	}
	if err = s.SetJobState(ctx, "reader", "queued", "failed", "cancelled"); err != nil {
		t.Fatal(err)
	}
	if err = s.RemoveClaimedMedia(ctx, p); err == nil {
		t.Fatal("unclaimed deletion accepted")
	}
	if ok, err := s.ClaimPendingFile(ctx, p); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	n.ID = "late"
	if _, err = s.InsertTrack(ctx, n); err == nil {
		t.Fatal("reference to deleting file accepted")
	}
	if err = s.CreateJob(ctx, UploadJob{ID: "late-reader", Kind: "cover", SourcePath: p, OutputPath: filepath.Join(root, "media", "playable", "late.jpg")}); err == nil {
		t.Fatal("reader attached after claim")
	}
	if err = s.RemoveCandidate(ctx, p); err == nil {
		t.Fatal("published file treated as candidate")
	}
	// Simulate a stop after unlink but before completing database cleanup.
	if err = s.RemoveClaimedMedia(ctx, p); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, s, 9, 0)
	s.Close()
	reopened, err := Open(ctx, db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	cleanShared(t, reopened)
	expectUsage(t, reopened, 0, 0)
}

func TestSharedMediaPublicationFailureRollsBackRegistryAndReservation(t *testing.T) {
	s, root, _ := sharedFixture(t)
	ctx := testContext()
	p := sharedFile(t, root, "staging/job.mp3", 7)
	job := UploadJob{ID: "job", SourcePath: p, OutputPath: filepath.Join(root, "media", "playable", "job.mp3")}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveJob(ctx, job.ID, 20, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.SetJobState(ctx, job.ID, "receiving", "processing", ""); err != nil {
		t.Fatal(err)
	}
	n := NewTrack{ID: "job", Title: "song", OriginalPath: p, PlayablePath: job.OutputPath, SizeBytes: 7, DurationSeconds: 10}
	if _, err := s.CompleteJob(ctx, job, n, nil); err == nil {
		t.Fatal("missing output published")
	}
	expectUsage(t, s, 0, 20)
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM media_files`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled back registry=%d %v", count, err)
	}
	n.PlayablePath = p
	if _, err := s.CompleteJob(ctx, job, n, nil); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, s, 7, 0)
	if err := s.CreateJob(ctx, UploadJob{ID: "overwrite", SourcePath: "media/staging/other", OutputPath: p}); err == nil {
		t.Fatal("task allowed to overwrite published file")
	}
}

func TestSharedMediaMigrationMeasuresSharedPathsAndPreservesRows(t *testing.T) {
	s, root, db := sharedFixture(t)
	ctx := testContext()
	if err := goose.DownTo(s.db, ".", 19); err != nil {
		t.Fatal(err)
	}
	p := sharedFile(t, root, "originals/migrate.mp3", 11)
	for _, id := range []string{"a", "b"} {
		if _, err := s.InsertTrack(ctx, NewTrack{ID: id, Title: id, OriginalPath: p, PlayablePath: p, SizeBytes: 999, DurationSeconds: 10}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SoftDeleteTrack(ctx, "b", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO pending_file_deletions(path,size_bytes,created_at) VALUES('media/originals/migrate.mp3',999,'now')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	next, err := Open(ctx, db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	expectUsage(t, next, 11, 0)
	if a, err := next.Track(ctx, "a"); err != nil || a.Title != "a" || a.AudioVersion != 1 {
		t.Fatalf("migrated track %+v %v", a, err)
	}
	if trash, err := next.Trash(ctx); err != nil || len(trash) != 1 {
		t.Fatalf("trash %+v %v", trash, err)
	}
	if pending, err := next.PendingFiles(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("referenced pending file exposed %+v %v", pending, err)
	}
	if err = goose.DownTo(next.db, ".", 19); err == nil {
		t.Fatal("shared data downgraded to unsafe binary")
	}
}

func TestSharedMediaMigrationMissingFileRollsBackAndRetries(t *testing.T) {
	s, root, db := sharedFixture(t)
	ctx := testContext()
	if err := goose.DownTo(s.db, ".", 19); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertTrack(ctx, NewTrack{ID: "missing", OriginalPath: "media/originals/missing.mp3", PlayablePath: "media/originals/missing.mp3", SizeBytes: 1, DurationSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if next, err := Open(ctx, db, WithDataRoot(root)); err == nil {
		next.Close()
		t.Fatal("missing file silently migrated")
	}
	raw, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	var version, count int
	if err = raw.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied=1`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err = raw.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name='media_files'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if version != 19 || count != 0 {
		t.Fatalf("partial migration: version=%d registry=%d", version, count)
	}
	sharedFile(t, root, "originals/missing.mp3", 1)
	next, err := Open(ctx, db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	expectUsage(t, next, 1, 0)
}

func TestSharedMediaReferenceRacesDeletionAcrossConnections(t *testing.T) {
	s, root, db := sharedFixture(t)
	ctx := testContext()
	other, err := Open(ctx, db, WithDataRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for i := 0; i < 8; i++ {
		p := sharedFile(t, root, fmt.Sprintf("originals/race-%d.mp3", i), 1)
		n := NewTrack{ID: fmt.Sprintf("source-%d", i), OriginalPath: p, PlayablePath: p, SizeBytes: 1, DurationSeconds: 10}
		if _, err = s.InsertTrack(ctx, n); err != nil {
			t.Fatal(err)
		}
		purgeShared(t, s, ctx, n.ID)
		n.ID = fmt.Sprintf("target-%d", i)
		start := make(chan struct{})
		inserted := make(chan error, 1)
		go func() { <-start; _, e := other.InsertTrack(ctx, n); inserted <- e }()
		close(start)
		claimed, err := s.ClaimPendingFile(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		insertErr := <-inserted
		if claimed {
			if insertErr == nil {
				t.Fatal("claim and reference both succeeded")
			}
			if err = s.RemoveClaimedMedia(ctx, p); err != nil {
				t.Fatal(err)
			}
			if err = s.CompletePendingFile(ctx, p); err != nil {
				t.Fatal(err)
			}
		} else {
			if insertErr != nil {
				t.Fatalf("neither claim nor reference succeeded: %v", insertErr)
			}
			if _, err = os.Stat(p); err != nil {
				t.Fatal(err)
			}
			purgeShared(t, other, ctx, n.ID)
			cleanShared(t, s)
		}
	}
	expectUsage(t, s, 0, 0)
}

func TestSharedMediaOrphanGraceCountsBytesAndProtectsNewReferences(t *testing.T) {
	s, root, _ := sharedFixture(t)
	ctx := testContext()
	p := sharedFile(t, root, "originals/orphan.mp3", 4)
	if err := s.QueueOrphan(ctx, p, 4); err != nil {
		t.Fatal(err)
	}
	expectUsage(t, s, 4, 0)
	if ok, err := s.ClaimPendingFile(ctx, p); err != nil || ok {
		t.Fatalf("fresh orphan claimed: %v %v", ok, err)
	}
	if _, err := s.InsertTrack(ctx, NewTrack{ID: "adopt", OriginalPath: p, PlayablePath: p, SizeBytes: 4, DurationSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	cleanShared(t, s)
	if _, err := os.Stat(p); err != nil {
		t.Fatal("adopted orphan deleted", err)
	}
	purgeShared(t, s, ctx, "adopt")
	cleanShared(t, s)
	expectUsage(t, s, 0, 0)
}
