package syncer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"airmon/internal/config"
	"airmon/internal/device"
	"airmon/internal/storage"
)

func setupNode(t *testing.T, role string) (*config.Manager, *storage.Store) {
	t.Helper()
	dir := t.TempDir()
	cfgMgr, err := config.LoadOrCreate(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgMgr.Update(func(c *config.Config) error {
		c.Sync.Role = role
		c.Sync.Token = "secret123"
		c.Sync.EdgeKeepHours = 24
		c.Sync.EdgeMaxOfflineDays = 30
		c.Sync.LeaseTimeoutSec = 20
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewStore(cfgMgr.ResolvedDataDir(), time.Local)
	if err != nil {
		t.Fatal(err)
	}
	return cfgMgr, store
}

func makeEdgeTestServer(edgeCfg *config.Manager, edgeStore *storage.Store, edgeSyncer *Syncer) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AirMon-Token") != edgeCfg.Get().Sync.Token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/ha/heartbeat":
			var req HeartbeatPayload
			_ = json.NewDecoder(r.Body).Decode(&req)
			var recs []storage.RawRecord
			if req.RawB64 != "" {
				rawBytes, err := base64.StdEncoding.DecodeString(req.RawB64)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				recs, err = storage.DecodeRawStream(rawBytes)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			resp := edgeSyncer.HandleHeartbeat(req.LeaseSec, req.Snapshot, recs)
			_ = json.NewEncoder(w).Encode(resp)
		case "/api/ha/goodbye":
			edgeSyncer.HandleGoodbye()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/ha/backfill":
			body, _ := io.ReadAll(r.Body)
			recs, err := storage.DecodeRawStream(body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			accepted, err := edgeSyncer.HandleBackfill(recs)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "accepted": accepted})
		case "/api/sync/export_raw":
			recs, err := edgeStore.ExportUnsyncedRaw(0)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if len(recs) == 0 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write(storage.EncodeRawStream(recs))
		case "/api/sync/ack_raw":
			var req struct {
				UpToTS int64 `json:"up_to_ts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			cfg := edgeCfg.Get().Sync
			acked, trimmed, files, err := edgeStore.AckAndTrimEdge(req.UpToTS, cfg.EdgeKeepHours, cfg.EdgeMaxOfflineDays)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			edgeSyncer.RecordPurge(acked + trimmed)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "acked": acked, "trimmed": trimmed, "removed_files": files})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
}

func TestHAFailoverMirrorAndBackfill(t *testing.T) {
	edgeCfg, edgeStore := setupNode(t, "edge")
	hubCfg, hubStore := setupNode(t, "hub")

	edgeSyncer := New(edgeCfg, edgeStore)
	var liveSnap *device.DeviceSnapshot
	edgeSyncer.SetLiveSetter(func(s *device.DeviceSnapshot) { liveSnap = s })

	edgeSrv := makeEdgeTestServer(edgeCfg, edgeStore, edgeSyncer)
	defer edgeSrv.Close()

	_ = hubCfg.Update(func(c *config.Config) error {
		c.Sync.PeerURL = edgeSrv.URL
		return nil
	})
	hubSyncer := New(hubCfg, hubStore)

	now := time.Now().Unix()

	// Seed Hub with 12 historical points in last 24h so backfill triggers on empty Edge!
	for i := 0; i < 12; i++ {
		snap := &device.DeviceSnapshot{
			Timestamp:   now - 3600 + int64(i*5),
			DeviceID:    "aabbccddeeff",
			Temperature: device.MetricValue{Value: 20.0, Valid: true},
			CO2:         device.MetricValue{Value: 460 + float64(i), Valid: true},
		}
		hubStore.AddRawSample(snap, false)
	}

	// 1. Hub sends heartbeat with 2 new 5s points -> Edge enters edge_standby, mirrors points, receives backfill
	for i := 0; i < 2; i++ {
		snap := &device.DeviceSnapshot{
			Timestamp:   now - 10 + int64(i*5),
			DeviceID:    "aabbccddeeff",
			Temperature: device.MetricValue{Value: 20.5, Valid: true},
			CO2:         device.MetricValue{Value: 500 + float64(i*5), Valid: true},
		}
		rec := hubStore.AddRawSample(snap, false)
		hubSyncer.EnqueueHeartbeat(rec, snap)
	}
	if err := hubSyncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("Hub heartbeat failed: %v", err)
	}
	if edgeSyncer.ShouldEdgePoll() || edgeSyncer.HAMode() != "edge_standby" {
		t.Fatalf("expected Edge in edge_standby, got %s", edgeSyncer.HAMode())
	}
	if liveSnap == nil || liveSnap.CO2.Value != 505 {
		t.Fatalf("expected Edge live snapshot updated via heartbeat, got %+v", liveSnap)
	}
	edgeRaw, err := edgeStore.QueryRaw(0, 0)
	if err != nil || len(edgeRaw) != 14 {
		t.Fatalf("expected 14 raw points on Edge (2 heartbeat + 12 backfill), got %d (err=%v)", len(edgeRaw), err)
	}

	// 2. Hub sends goodbye -> Edge immediately switches to edge_takeover and wakes up!
	hubSyncer.SendGoodbye()
	if !edgeSyncer.ShouldEdgePoll() || edgeSyncer.HAMode() != "edge_takeover" {
		t.Fatalf("expected Edge in edge_takeover after goodbye, got %s", edgeSyncer.HAMode())
	}
	select {
	case <-edgeSyncer.WakeCh():
	default:
		t.Fatalf("expected WakeCh signaled on goodbye")
	}

	// 3. Edge collects 3 offline unsynced 5s points
	for i := 0; i < 3; i++ {
		edgeStore.AddRawSample(&device.DeviceSnapshot{
			Timestamp: now + int64(i*5),
			CO2:       device.MetricValue{Value: 610 + float64(i*10), Valid: true},
		}, true)
	}
	_, unsynced := edgeStore.RawStats()
	if unsynced != 3 {
		t.Fatalf("expected 3 unsynced points on Edge, got %d", unsynced)
	}

	// 4. Hub comes back online -> heartbeat detects unsynced -> pulls 3 points, fsyncs, ACKs -> Edge unsynced drops to 0!
	if err := hubSyncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("Hub recovery heartbeat failed: %v", err)
	}
	_, unsyncedAfter := edgeStore.RawStats()
	if unsyncedAfter != 0 {
		t.Fatalf("expected 0 unsynced points on Edge after Hub ACK, got %d", unsyncedAfter)
	}
	hubRaw, err := hubStore.QueryRaw(0, 0)
	if err != nil || len(hubRaw) != 17 {
		t.Fatalf("expected 17 total raw points on Hub (14 + 3 offline), got %d (err=%v)", len(hubRaw), err)
	}
}
