package scheduler

import (
	"testing"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/models"
)

func newAutoQueueEnv(t *testing.T) (*Service, *db.Queries, int64) {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.NewQueries(database)
	a := &models.Artist{Name: "A", Provider: "test", ProviderID: "a", Status: models.ArtistStatusWatched}
	if err := q.CreateArtist(a); err != nil {
		t.Fatal(err)
	}
	al := &models.Album{ArtistID: a.ID, Title: "Al", Provider: "test", ProviderID: "al", RecordType: "album", Status: models.AlbumStatusWatched}
	if err := q.CreateAlbum(al); err != nil {
		t.Fatal(err)
	}
	tr := &models.Track{AlbumID: al.ID, Title: "T", TrackNumber: 1, DiscNumber: 1, Provider: "test", ProviderID: "t", Status: models.TrackStatusWanted}
	if err := q.CreateTrack(tr); err != nil {
		t.Fatal(err)
	}
	_ = q.SetSetting("requeue_cooldown_hours", "0")
	return NewService(q, nil, nil, t.TempDir(), time.Hour), q, tr.ID
}

func TestQueueWantedTracks_OffByDefault(t *testing.T) {
	svc, q, _ := newAutoQueueEnv(t)
	if q.AutoQueueEnabled() {
		t.Fatal("auto-queue must default to off")
	}
	svc.queueWantedTracks()
	if d, _ := q.ListDownloads(""); len(d) != 0 {
		t.Fatalf("scheduler queued %d track(s) with auto-queue off", len(d))
	}
}

func TestQueueWantedTracks_WhenEnabled(t *testing.T) {
	svc, q, _ := newAutoQueueEnv(t)
	_ = q.SetSetting("auto_queue_enabled", "true")
	svc.queueWantedTracks()
	d, _ := q.ListDownloads("")
	if len(d) != 1 || d[0].Source != db.QueueSourceScheduler {
		t.Fatalf("expected one scheduler-sourced download, got %+v", d)
	}
}

func TestScanForUpgrades_OffDoesNotTouchOwnedTracks(t *testing.T) {
	svc, q, trackID := newAutoQueueEnv(t)
	_ = q.UpdateTrackFilePath(trackID, "A/Al/01 - T.mp3")
	_ = q.UpdateTrackQuality(trackID, "mp3", 128)
	_ = q.SetSetting("quality_tiers", `[{"format":"flac","label":"FLAC"}]`)
	svc.scanForUpgrades()
	if d, _ := q.ListDownloads(""); len(d) != 0 {
		t.Fatalf("upgrade scan queued %d track(s) with auto-queue off", len(d))
	}
	tr, _ := q.GetTrack(trackID)
	if tr.Status != models.TrackStatusOwned {
		t.Fatalf("owned track flipped to %q with auto-queue off", tr.Status)
	}
}
