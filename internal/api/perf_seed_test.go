package api_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/activity"
	"github.com/TheOutdoorProgrammer/crate/internal/api"
	"github.com/TheOutdoorProgrammer/crate/internal/cache"
	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/provider"
	"github.com/TheOutdoorProgrammer/crate/internal/services/downloader"
	"github.com/TheOutdoorProgrammer/crate/internal/services/slskd"
)

// TestPerfEndpoints is an opt-in latency probe (CRATE_PERF=1) over a large
// seeded library. It is not a pass/fail test; it prints timings.
func TestPerfEndpoints(t *testing.T) {
	if os.Getenv("CRATE_PERF") == "" {
		t.Skip("set CRATE_PERF=1")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "crate.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	raw, _ := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)")
	defer raw.Close()
	tx, _ := raw.Begin()
	const nArtists, nAlbums, nTracks = 400, 12, 12
	tid := 0
	for a := 1; a <= nArtists; a++ {
		tx.Exec(`INSERT INTO artists (id,name,provider,provider_id,status) VALUES (?,?,?,?, 'watched')`, a, fmt.Sprintf("Artist %d", a), "test", fmt.Sprintf("a%d", a))
		for b := 1; b <= nAlbums; b++ {
			alID := (a-1)*nAlbums + b
			tx.Exec(`INSERT INTO albums (id,artist_id,title,year,provider,provider_id,cover_url) VALUES (?,?,?,?,?,?,?)`, alID, a, fmt.Sprintf("Album %d", alID), 2000+b, "test", fmt.Sprintf("al%d", alID), "http://x/y.jpg")
			for c := 1; c <= nTracks; c++ {
				tid++
				st := "wanted"
				if tid%3 == 0 {
					st = "owned"
				}
				tx.Exec(`INSERT INTO tracks (id,album_id,title,track_number,provider,provider_id,status) VALUES (?,?,?,?,?,?,?)`, tid, alID, fmt.Sprintf("Track %d", tid), c, "test", fmt.Sprintf("t%d", tid), st)
			}
		}
	}
	for i := 1; i <= 6000; i++ {
		st := "complete"
		if i%10 == 0 {
			st = "failed"
		}
		if i > 5950 {
			st = "pending"
		}
		tx.Exec(`INSERT INTO download_queue (track_id,status,source,error,created_at) VALUES (?,?,?,?,?)`, i*3, st, "user", "some error text here", time.Now().Add(-time.Duration(i)*time.Minute).UTC().Format(time.RFC3339))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	c, _ := cache.Open(":memory:")
	actLog, _ := activity.NewLog(":memory:")
	for i := 0; i < 5000; i++ {
		actLog.Record("download_complete", "track", int64(i), "details")
	}
	grpcAddr := startFakeProvider(t)
	fs := newFakeSlskd()
	defer fs.Close()
	q := db.NewQueries(database)
	pm := provider.NewManager(c, q)
	pm.RegisterProvider(context.Background(), "test", grpcAddr)
	q.SetSetting("provider_primary", "test")
	dl := downloader.NewService(q, slskd.NewClient(fs.URL, "k"), &noopOrganizer{}, actLog)
	srv := api.NewServer(q, pm, c, dl, actLog, nil, "/music", "test")
	env := &testEnv{server: srv, queries: q}

	for _, p := range []string{
		"/api/status", "/api/artists", "/api/artists/7", "/api/albums/50",
		"/api/downloads", "/api/downloads?status=pending", "/api/downloads/progress",
		"/api/activity?limit=12&offset=0", "/api/providers", "/api/settings",
	} {
		env.do("GET", p, "")
		start := time.Now()
		var size int
		const n = 20
		for i := 0; i < n; i++ {
			w := env.do("GET", p, "")
			size = w.Body.Len()
		}
		t.Logf("%-40s %8.2fms  %7d bytes", p, float64(time.Since(start).Microseconds())/1000/n, size)
	}
}
