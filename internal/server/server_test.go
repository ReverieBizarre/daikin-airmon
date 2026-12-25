package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"airmon/internal/config"
	"airmon/internal/device"
	"airmon/internal/storage"
	"airmon/internal/syncer"
)

type stubLive struct{}

func (stubLive) Latest() (*device.DeviceSnapshot, bool, int64, string) {
	return nil, true, time.Now().Unix(), ""
}

func TestSeriesStitchesMinutesBeforeRaw(t *testing.T) {
	dir := t.TempDir()
	cfgMgr, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewStore(cfgMgr.ResolvedDataDir(), time.Local)
	if err != nil {
		t.Fatal(err)
	}
	sy := syncer.New(cfgMgr, store)
	srv := New(cfgMgr, store, sy, stubLive{}, time.Local)

	now := time.Now().Unix()
	oldMinTS := ((now - 3600) / 60) * 60
	// Seed an older 1-minute .airbin record 60 minutes ago (no .rawbin for that time)
	if _, _, err := store.ImportRecords([]storage.MinuteRecord{
		{
			TS:      oldMinTS,
			Samples: 6,
			Flags:   storage.FlagCO2 | storage.FlagTemp,
			Temp:    storage.MetricStat{Avg: 20.0, Min: 20.0, Max: 20.0, Valid: true},
			CO2:     storage.MetricStat{Avg: 450, Min: 445, Max: 455, Valid: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed recent 5s raw records
	for i := 0; i < 3; i++ {
		store.AddRawSample(&device.DeviceSnapshot{
			Timestamp:   now - 20 + int64(i*5),
			Temperature: device.MetricValue{Value: 21.0, Valid: true},
			CO2:         device.MetricValue{Value: 500 + float64(i*5), Valid: true},
		}, false)
	}

	for _, rng := range []string{"2h", "24h"} {
		req := httptest.NewRequest(http.MethodGet, "/api/series?range="+rng, nil)
		rec := httptest.NewRecorder()
		srv.handleSeries(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d", rng, rec.Code)
		}
		var body struct {
			Points []seriesPoint `json:"points"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Points) != 4 {
			t.Fatalf("%s expected 4 stitched points (1 old min + 3 recent raw), got %d", rng, len(body.Points))
		}
		if body.Points[0].TS != oldMinTS {
			t.Fatalf("%s expected first point TS=%d, got %d", rng, oldMinTS, body.Points[0].TS)
		}
	}
}

func TestEdgeProxiesLongHistoryToHub(t *testing.T) {
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AirMon-Proxied") != "1" {
			t.Errorf("missing X-AirMon-Proxied header")
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"range":      r.URL.Query().Get("range"),
			"resolution": "1m",
			"points": []map[string]any{
				{"ts": 1700000000},
				{"ts": 1700000060},
			},
		})
	}))
	defer hubSrv.Close()

	dir := t.TempDir()
	cfgMgr, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = cfgMgr.Update(func(c *config.Config) error {
		c.Sync.Role = "edge"
		return nil
	})
	store, err := storage.NewStore(cfgMgr.ResolvedDataDir(), time.Local)
	if err != nil {
		t.Fatal(err)
	}
	sy := syncer.New(cfgMgr, store)
	sy.HandleHeartbeat(30, nil, nil)
	sy.SetHubURL(hubSrv.URL)
	srv := New(cfgMgr, store, sy, stubLive{}, time.Local)

	// 7d request must transparently proxy to Hub
	req := httptest.NewRequest(http.MethodGet, "/api/series?range=7d", nil)
	rec := httptest.NewRecorder()
	srv.handleSeries(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("7d proxy HTTP %d", rec.Code)
	}
	if rec.Header().Get("X-AirMon-Source") != "hub-proxy" {
		t.Fatalf("expected X-AirMon-Source=hub-proxy, got %q", rec.Header().Get("X-AirMon-Source"))
	}
	var body struct {
		Points []seriesPoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Points) != 2 {
		t.Fatalf("expected 2 proxied points, got %d", len(body.Points))
	}

	// 2h request must stay local (no proxy header)
	req2 := httptest.NewRequest(http.MethodGet, "/api/series?range=2h", nil)
	rec2 := httptest.NewRecorder()
	srv.handleSeries(rec2, req2)
	if rec2.Header().Get("X-AirMon-Source") == "hub-proxy" {
		t.Fatalf("expected 2h query to stay local on edge")
	}

	// After Hub goodbye, 7d falls back cleanly to local edge store
	sy.HandleGoodbye()
	req3 := httptest.NewRequest(http.MethodGet, "/api/series?range=7d", nil)
	rec3 := httptest.NewRecorder()
	srv.handleSeries(rec3, req3)
	if rec3.Code != http.StatusOK || rec3.Header().Get("X-AirMon-Source") == "hub-proxy" {
		t.Fatalf("expected fallback to local after goodbye, status=%d source=%q", rec3.Code, rec3.Header().Get("X-AirMon-Source"))
	}
}
