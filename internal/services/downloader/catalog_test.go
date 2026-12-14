package downloader

import (
	"context"
	"encoding/json"
	"strings"
	"net/http"
	"testing"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/models"
	"github.com/TheOutdoorProgrammer/crate/internal/services/arcod"
	pb "github.com/TheOutdoorProgrammer/crate/proto/provider"
)

type fakeCatalogResolver struct {
	calls int
	album *pb.AlbumDetail
}

func (f *fakeCatalogResolver) GetAlbum(ctx context.Context, providerName, id string) (*pb.AlbumDetail, error) {
	f.calls++
	return f.album, nil
}

// recordingArcod captures the MatchQuery the downloader builds.
type recordingArcod struct {
	fakeArcodProvider
	lastQuery arcod.MatchQuery
}

func (r *recordingArcod) FindBestTrackMatch(ctx context.Context, q arcod.MatchQuery) (*arcod.TrackItem, error) {
	r.lastQuery = q
	return nil, nil
}

func TestResolveCatalogIDs_LazyBackfillAndPersist(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	res := &fakeCatalogResolver{album: &pb.AlbumDetail{
		Id:       "al1",
		Metadata: map[string]string{"upc": "197188911638"},
		Tracks: []*pb.TrackInfo{
			{Id: "tr1", Metadata: map[string]string{"isrc": "jpu901900001"}},
			{Id: "other", Metadata: map[string]string{"isrc": "JPU901900002"}},
		},
	}}
	dl.SetCatalogResolver(res)

	track, err := q.GetTrackWithMeta(trackID)
	if err != nil {
		t.Fatal(err)
	}
	isrc, upc := dl.resolveCatalogIDs(context.Background(), track)
	if isrc != "JPU901900001" || upc != "197188911638" {
		t.Fatalf("got isrc=%q upc=%q", isrc, upc)
	}

	// Persisted: a fresh service (no in-memory state) reads them from the DB
	// without touching the provider.
	ids, err := q.GetTrackCatalogIDs(trackID)
	if err != nil {
		t.Fatal(err)
	}
	if ids.ISRC != "JPU901900001" || ids.UPC != "197188911638" {
		t.Fatalf("not persisted: %+v", ids)
	}
	res.calls = 0
	isrc, upc = dl.resolveCatalogIDs(context.Background(), track)
	if res.calls != 0 || isrc == "" || upc == "" {
		t.Fatalf("expected DB hit without provider call, calls=%d isrc=%q upc=%q", res.calls, isrc, upc)
	}
}

func TestResolveCatalogIDs_NoResolverOrLocalIsNoop(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	track, _ := q.GetTrackWithMeta(trackID)
	if isrc, upc := dl.resolveCatalogIDs(context.Background(), track); isrc != "" || upc != "" {
		t.Fatalf("expected empty ids without a resolver, got %q %q", isrc, upc)
	}
}

func TestResolveCatalogIDs_LookupThrottledPerAlbum(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	res := &fakeCatalogResolver{album: &pb.AlbumDetail{Id: "al1"}} // provider has no ids
	dl.SetCatalogResolver(res)
	track, _ := q.GetTrackWithMeta(trackID)
	dl.resolveCatalogIDs(context.Background(), track)
	dl.resolveCatalogIDs(context.Background(), track)
	if res.calls != 1 {
		t.Fatalf("expected a single provider lookup per album window, got %d", res.calls)
	}
}

func TestArcodMatchQueryCarriesCatalogIDs(t *testing.T) {
	fa := &recordingArcod{fakeArcodProvider: fakeArcodProvider{enabled: true}}
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	dl.SetArcod(fa)
	dl.SetCatalogResolver(&fakeCatalogResolver{album: &pb.AlbumDetail{
		Metadata: map[string]string{"upc": "4547366354904"},
		Tracks:   []*pb.TrackInfo{{Id: "tr1", Metadata: map[string]string{"isrc": "JPU901800227"}}},
	}})
	track, _ := q.GetTrackWithMeta(trackID)
	if _, err := dl.tryArcodDownload(context.Background(), dlItem(trackID), track); err != nil {
		t.Fatal(err)
	}
	if fa.lastQuery.ISRC != "JPU901800227" || fa.lastQuery.UPC != "4547366354904" {
		t.Fatalf("MatchQuery missing catalogue ids: %+v", fa.lastQuery)
	}
}

func dlItem(trackID int64) models.DownloadQueueItem {
	return models.DownloadQueueItem{ID: 1, TrackID: trackID, Status: models.DownloadStatusPending}
}

func TestTransientSlskdErrorDefersWithoutCountingAttempt(t *testing.T) {
	var searches int
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			searches++
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`The server connection must be connected and logged in to perform a search (currently: Disconnecting)`))
	}
	dl, q, trackID := newPriorityTestService(t, handler, nil)
	_ = q.SetSetting("download_source_priority", `["slskd","arcod"]`)
	_ = q.SetSetting("arcod_enabled", "false")
	extra := &models.Track{AlbumID: 1, Title: "Second", TrackNumber: 2, DiscNumber: 1, Provider: "test", ProviderID: "tr2", Status: models.TrackStatusWanted}
	if err := q.CreateTrack(extra); err != nil {
		t.Fatal(err)
	}
	_ = q.EnqueueDownload(trackID)
	_ = q.EnqueueDownload(extra.ID)

	items, _ := q.ListDownloads("pending")
	for _, it := range items {
		if err := dl.process(context.Background(), it); err != nil {
			t.Fatal(err)
		}
	}
	if searches != 1 {
		t.Errorf("expected the cooldown to stop a second slskd call, got %d", searches)
	}
	failed, _ := q.ListDownloads("failed")
	if len(failed) != 2 {
		t.Fatalf("expected 2 deferred downloads, got %d", len(failed))
	}
	for _, d := range failed {
		if d.Attempts != 0 {
			t.Errorf("download %d: transient error burned an attempt (attempts=%d)", d.ID, d.Attempts)
		}
		if d.NextRetryAt == nil {
			t.Fatalf("download %d has no retry time", d.ID)
		}
		at, _ := time.Parse(time.RFC3339, *d.NextRetryAt)
		if wait := time.Until(at); wait > slskdOutageRetry+time.Minute || wait <= 0 {
			t.Errorf("download %d: retry in %s, want about %s", d.ID, wait, slskdOutageRetry)
		}
	}
}

func TestTickDropsAutoQueuedWhenAutoQueueOff(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}, nil)
	_ = q.SetSetting("downloads_paused", "true") // isolate the purge from processing
	userTrack := &models.Track{AlbumID: 1, Title: "Mine", TrackNumber: 2, DiscNumber: 1, Provider: "test", ProviderID: "mine", Status: models.TrackStatusWanted}
	if err := q.CreateTrack(userTrack); err != nil {
		t.Fatal(err)
	}
	_ = q.ReenqueueDownload(trackID, db.QueueSourceScheduler)
	_ = q.EnqueueDownload(userTrack.ID)

	dl.tick(context.Background())

	left, _ := q.ListDownloads("")
	if len(left) != 1 || left[0].TrackID != userTrack.ID || left[0].Source != db.QueueSourceUser {
		t.Fatalf("expected only the user's download to remain, got %+v", left)
	}

	// With auto-queue on, scheduler entries are kept.
	_ = q.SetSetting("auto_queue_enabled", "true")
	_ = q.ReenqueueDownload(trackID, db.QueueSourceScheduler)
	dl.tick(context.Background())
	if all, _ := q.ListDownloads(""); len(all) != 2 {
		t.Fatalf("expected scheduler entry kept when auto-queue is on, got %d entries", len(all))
	}
}

func TestSlskdOutageEndsEarlyWhenLoggedInAgain(t *testing.T) {
	var searches int
	loggedIn := false
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/api/v0/server"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "Connected, LoggedIn", "isConnected": loggedIn, "isLoggedIn": loggedIn})
		case r.Method == "POST":
			searches++
			if !loggedIn {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("must be connected and logged in"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "s-1"})
		}
	}
	dl, q, trackID := newPriorityTestService(t, handler, nil)
	_ = q.SetSetting("download_source_priority", `["slskd","arcod"]`)
	_ = q.SetSetting("arcod_enabled", "false")
	_ = q.EnqueueDownload(trackID)
	items, _ := q.ListDownloads("pending")
	_ = dl.process(context.Background(), items[0])

	failed, _ := q.ListDownloads("failed")
	if len(failed) != 1 || failed[0].Error == nil || !strings.Contains(*failed[0].Error, "logged in") {
		t.Fatalf("expected deferred download carrying slskd's real error, got %+v", failed)
	}

	// slskd comes back: the next attempt probes, clears the pause and searches.
	loggedIn = true
	failed[0].Status = models.DownloadStatusPending
	if err := dl.process(context.Background(), failed[0]); err != nil {
		t.Fatal(err)
	}
	if searches != 2 {
		t.Fatalf("expected a fresh search once slskd reported logged in, got %d searches", searches)
	}
	if s, _ := q.ListDownloads("searching"); len(s) != 1 {
		t.Fatalf("expected download to be searching, got %d", len(s))
	}
}

func TestSlskdBusyRetriesSoonWithoutPause(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}
	dl, q, trackID := newPriorityTestService(t, handler, nil)
	dl.slskd.SetSearchPacing(0, time.Millisecond)
	_ = q.SetSetting("download_source_priority", `["slskd","arcod"]`)
	_ = q.SetSetting("arcod_enabled", "false")
	_ = q.EnqueueDownload(trackID)
	items, _ := q.ListDownloads("pending")
	_ = dl.process(context.Background(), items[0])
	if remaining, _ := dl.slskdCooldown(); remaining > 0 {
		t.Fatalf("busy slskd must not pause all searches (pause %s)", remaining)
	}
	failed, _ := q.ListDownloads("failed")
	at, _ := time.Parse(time.RFC3339, *failed[0].NextRetryAt)
	if wait := time.Until(at); wait > slskdBusyRetry+5*time.Second {
		t.Fatalf("busy retry in %s, want ~%s", wait, slskdBusyRetry)
	}
}
