package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"music-player/server/internal/store"
)

func TestTrackVolumeGainAPI(t *testing.T) {
	ctx := testContext()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "gain.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.InsertTrack(ctx, store.NewTrack{ID: "song", Title: "song", OriginalPath: "a", PlayablePath: "a", DurationSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	api := &API{Store: s, ResolveUser: testUserResolver}
	for _, test := range []struct {
		volume float64
		status int
	}{{.8, 200}, {1.5, 200}, {2, 200}, {2.01, 400}, {-1, 400}} {
		body, _ := json.Marshal(map[string]any{"volumeRatio": test.volume, "baseRandomWeight": 1, "playbackStartSeconds": 0, "lyrics": ""})
		out := httptest.NewRecorder()
		api.Handler().ServeHTTP(out, httptest.NewRequest("PATCH", "/api/tracks/song", strings.NewReader(string(body))))
		if out.Code != test.status {
			t.Fatalf("volume=%g status=%d body=%s", test.volume, out.Code, out.Body)
		}
	}
	got, err := s.Track(ctx, "song")
	if err != nil || got.VolumeRatio != 2 {
		t.Fatalf("invalid update changed volume: %+v %v", got, err)
	}
}
