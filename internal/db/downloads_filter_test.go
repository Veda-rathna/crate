package db_test

import (
	"fmt"
	"testing"

	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/models"
)

// seedAlbumTracks creates one album with n wanted tracks under a new artist.
func seedAlbumTracks(t *testing.T, q *db.Queries, key string, n int) (int64, []int64) {
	t.Helper()
	artist := &models.Artist{Name: "Artist " + key, Provider: "test", ProviderID: "a-" + key, Status: models.ArtistStatusWatched}
	if err := q.CreateArtist(artist); err != nil {
		t.Fatal(err)
	}
	album := &models.Album{ArtistID: artist.ID, Title: "Album " + key, Provider: "test", ProviderID: "al-" + key, RecordType: "album", Status: models.AlbumStatusWatched}
	if err := q.CreateAlbum(album); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := 0; i < n; i++ {
		tr := &models.Track{AlbumID: album.ID, Title: fmt.Sprintf("T%d", i), TrackNumber: i + 1, DiscNumber: 1, Provider: "test", ProviderID: fmt.Sprintf("t-%s-%d", key, i), Status: models.TrackStatusWanted}
		if err := q.CreateTrack(tr); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, tr.ID)
	}
	return album.ID, ids
}

func TestListDownloadsFilteredCapsCompletedHistory(t *testing.T) {
	q := newTestQueries(t)
	_, ids := seedAlbumTracks(t, q, "x", 8)
	for _, id := range ids {
		if err := q.EnqueueDownload(id); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := q.ListDownloads("")
	// First 6 complete, the last 2 stay pending.
	for _, d := range all[:6] {
		if err := q.UpdateDownloadStatus(d.ID, models.DownloadStatusComplete, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	got, err := q.ListDownloadsFiltered(db.DownloadFilter{CompleteLimit: 3})
	if err != nil {
		t.Fatal(err)
	}
	var pending, complete int
	for _, d := range got {
		switch d.Status {
		case models.DownloadStatusPending:
			pending++
		case models.DownloadStatusComplete:
			complete++
		}
	}
	if pending != 2 || complete != 3 {
		t.Fatalf("want 2 pending + 3 complete, got %d pending + %d complete", pending, complete)
	}

	unlimited, _ := q.ListDownloadsWithTrack("")
	if len(unlimited) != 8 {
		t.Fatalf("ListDownloadsWithTrack must stay unlimited, got %d", len(unlimited))
	}
}

func TestListDownloadsFilteredByAlbumSetsAlbumID(t *testing.T) {
	q := newTestQueries(t)
	albumA, idsA := seedAlbumTracks(t, q, "a", 2)
	_, idsB := seedAlbumTracks(t, q, "b", 3)
	for _, id := range append(idsA, idsB...) {
		if err := q.EnqueueDownload(id); err != nil {
			t.Fatal(err)
		}
	}

	got, err := q.ListDownloadsFiltered(db.DownloadFilter{AlbumID: albumA, CompleteLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want album A's 2 entries, got %d", len(got))
	}
	for _, d := range got {
		if d.Track == nil || d.Track.AlbumID != albumA {
			t.Fatalf("entry %d: track album_id not populated (got %+v)", d.ID, d.Track)
		}
	}
}
