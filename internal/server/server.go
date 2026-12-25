package server

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"airmon/internal/config"
	"airmon/internal/device"
	"airmon/internal/stats"
	"airmon/internal/storage"
	"airmon/internal/syncer"
	"airmon/internal/web"
)

// LiveState provides current device polling state to the HTTP server.
type LiveState interface {
	Latest() (snap *device.DeviceSnapshot, online bool, lastPoll int64, lastErr string)
}

// Server serves the embedded Web UI, JSON APIs, HA heartbeat, and Edge<->Hub binary sync endpoints.
type Server struct {
	cfgMgr    *config.Manager
	store     *storage.Store
	syncer    *syncer.Syncer
	live      LiveState
	startedAt time.Time
	httpSrv   *http.Server
	loc       *time.Location
}

// New creates a configured HTTP Server.
func New(cfgMgr *config.Manager, store *storage.Store, sy *syncer.Syncer, live LiveState, loc *time.Location) *Server {
	if loc == nil {
		loc = time.Local
	}
	s := &Server{
		cfgMgr:    cfgMgr,
		store:     store,
		syncer:    sy,
		live:      live,
		startedAt: time.Now(),
		loc:       loc,
	}

	mux := http.NewServeMux()
	staticSub, _ := fs.Sub(web.Static, "static")
	fileSrv := http.FileServer(http.FS(staticSub))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, err := fs.ReadFile(staticSub, "index.html")
		if err != nil {
			http.Error(w, "ui missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})
	mux.Handle("/static/", http.StripPrefix("/static/", fileSrv))

	mux.HandleFunc("/api/live", s.handleLive)
	mux.HandleFunc("/api/series", s.handleSeries)
	mux.HandleFunc("/api/stats", s.handleStats)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/flush", s.handleFlush)
	mux.HandleFunc("/api/sync/ingest", s.handleSyncIngest)
	mux.HandleFunc("/api/sync/export", s.handleSyncExport)
	mux.HandleFunc("/api/sync/ack", s.handleSyncAck)
	mux.HandleFunc("/api/sync/export_raw", s.handleSyncExportRaw)
	mux.HandleFunc("/api/sync/ack_raw", s.handleSyncAckRaw)
	mux.HandleFunc("/api/sync/trigger", s.handleSyncTrigger)
	mux.HandleFunc("/api/ha/heartbeat", s.handleHAHeartbeat)
	mux.HandleFunc("/api/ha/goodbye", s.handleHAGoodbye)
	mux.HandleFunc("/api/ha/backfill", s.handleHABackfill)

	s.httpSrv = &http.Server{
		Addr:              cfgMgr.Get().ListenAddr,
		Handler:           gzipMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe() error {
	return s.httpSrv.ListenAndServe()
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgMgr.Get()
	snap, online, lastPoll, lastErr := s.live.Latest()

	var t, h, p25, p10, co2, tvoc, hcho *float64
	if snap != nil {
		if snap.Temperature.Valid {
			v := snap.Temperature.Value
			t = &v
		}
		if snap.Humidity.Valid {
			v := snap.Humidity.Value
			h = &v
		}
		if snap.PM25.Valid {
			v := snap.PM25.Value
			p25 = &v
		}
		if snap.PM10.Valid {
			v := snap.PM10.Value
			p10 = &v
		}
		if snap.CO2.Valid {
			v := snap.CO2.Value
			co2 = &v
		}
		if snap.TVOC.Valid {
			v := snap.TVOC.Value
			tvoc = &v
		}
		if snap.HCHO.Valid {
			v := snap.HCHO.Value
			hcho = &v
		}
	}
	comfort := stats.EvaluateComfort(t, h, p25, p10, co2, tvoc, hcho, cfg.Thresholds)
	if !online && snap == nil {
		comfort.StatusColor = "gray"
		comfort.IAQGrade = "离线"
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	diskBytes, diskFiles := s.store.DiskUsage()
	rawCount, unsyncedCount := s.store.RawStats()
	syStatus := s.syncer.Status()

	writeJSON(w, http.StatusOK, map[string]any{
		"online":            online,
		"last_poll_ts":      lastPoll,
		"last_error":        lastErr,
		"device_host":       cfg.DeviceHost,
		"device_id":         cfg.DeviceID,
		"listen_addr":       cfg.ListenAddr,
		"poll_interval_sec": cfg.PollIntervalSec,
		"ha_mode":           syStatus.HAMode,
		"snapshot":          snap,
		"comfort":           comfort,
		"thresholds":        cfg.Thresholds,
		"uptime_sec":        int64(time.Since(s.startedAt).Seconds()),
		"mem_alloc_mb":      float64(ms.Alloc) / (1024 * 1024),
		"mem_sys_mb":        float64(ms.Sys) / (1024 * 1024),
		"disk_bytes":        diskBytes,
		"disk_files":        diskFiles,
		"pending_minutes":   s.store.PendingCount(),
		"raw_count":         rawCount,
		"unsynced_count":    unsyncedCount,
		"last_flush_ts":     s.store.LastFlushTime().Unix(),
		"earliest_ts":       s.store.EarliestTimestamp(),
		"sync_status":       syStatus,
	})
}

type seriesPoint struct {
	TS   int64              `json:"ts"`
	Temp storage.MetricStat `json:"temp"`
	Hum  storage.MetricStat `json:"hum"`
	PM25 storage.MetricStat `json:"pm25"`
	PM10 storage.MetricStat `json:"pm10"`
	CO2  storage.MetricStat `json:"co2"`
	TVOC storage.MetricStat `json:"tvoc"`
	HCHO storage.MetricStat `json:"hcho"`
	RSSI *int8              `json:"rssi,omitempty"`
}

func (s *Server) handleSeries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.cfgMgr.Get()
	rng, from, to := s.parseRange(r)
	if s.shouldProxyHistory(from, to) && s.tryProxyToHub(w, r) {
		return
	}
	hasHCHO := false
	span := to - from

	// High-precision path for <= 3 hours (15m, 2h, or drag-zoomed windows <= 3h)
	if from > 0 && span <= 3*3600 {
		rawRecs, err := s.store.QueryRaw(from, to)
		if err == nil && len(rawRecs) > 0 {
			var pts []seriesPoint
			// Stitch any earlier 1-minute .airbin records strictly before the first raw record's minute.
			firstRawMin := (rawRecs[0].TS / 60) * 60
			if firstRawMin > from {
				if mins, merr := s.store.QueryMinutes(from, firstRawMin-1); merr == nil {
					for _, m := range mins {
						if m.TS >= firstRawMin {
							continue
						}
						if m.HCHO.Valid {
							hasHCHO = true
						}
						pts = append(pts, minuteToSeriesPoint(m))
					}
				}
			}
			if len(rawRecs) <= 2500 {
				for _, rr := range rawRecs {
					if rr.HasMetric(storage.FlagHCHO) {
						hasHCHO = true
					}
					pts = append(pts, rawToSeriesPoint(rr))
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"range":      rng,
					"from":       from,
					"to":         to,
					"resolution": fmt.Sprintf("%ds", cfg.PollIntervalSec),
					"has_hcho":   hasHCHO,
					"points":     pts,
				})
				return
			}
			ds := storage.DownsampleRaw(rawRecs, 480)
			for _, m := range ds {
				if m.HCHO.Valid {
					hasHCHO = true
				}
				pts = append(pts, minuteToSeriesPoint(m))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"range":      rng,
				"from":       from,
				"to":         to,
				"resolution": "bucket",
				"has_hcho":   hasHCHO,
				"points":     pts,
			})
			return
		}
	}

	// 24h path: stitch earlier .airbin minutes + raw records (downsampled if > 480 points)
	if from > 0 && span <= 26*3600 {
		rawRecs, err := s.store.QueryRaw(from, to)
		if err == nil && len(rawRecs) > 0 {
			var pts []seriesPoint
			firstRawMin := (rawRecs[0].TS / 60) * 60
			if firstRawMin > from {
				if mins, merr := s.store.QueryMinutes(from, firstRawMin-1); merr == nil {
					if len(mins) > 240 {
						mins = storage.Downsample(mins, 240)
					}
					for _, m := range mins {
						if m.TS >= firstRawMin {
							continue
						}
						if m.HCHO.Valid {
							hasHCHO = true
						}
						pts = append(pts, minuteToSeriesPoint(m))
					}
				}
			}
			resLabel := fmt.Sprintf("%ds", cfg.PollIntervalSec)
			if len(rawRecs) > 480 {
				resLabel = "bucket"
				ds := storage.DownsampleRaw(rawRecs, 480)
				for _, m := range ds {
					if m.HCHO.Valid {
						hasHCHO = true
					}
					pts = append(pts, minuteToSeriesPoint(m))
				}
			} else {
				for _, rr := range rawRecs {
					if rr.HasMetric(storage.FlagHCHO) {
						hasHCHO = true
					}
					pts = append(pts, rawToSeriesPoint(rr))
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"range":      rng,
				"from":       from,
				"to":         to,
				"resolution": resLabel,
				"has_hcho":   hasHCHO,
				"points":     pts,
			})
			return
		}
	}

	recs, err := s.store.QueryMinutes(from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resLabel := "1m"
	if len(recs) > 480 {
		recs = storage.Downsample(recs, 480)
		resLabel = "bucket"
	}
	pts := make([]seriesPoint, 0, len(recs))
	for _, m := range recs {
		if m.HCHO.Valid {
			hasHCHO = true
		}
		pts = append(pts, minuteToSeriesPoint(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range":      rng,
		"from":       from,
		"to":         to,
		"resolution": resLabel,
		"has_hcho":   hasHCHO,
		"points":     pts,
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, from, to := s.parseRange(r)
	if s.shouldProxyHistory(from, to) && s.tryProxyToHub(w, r) {
		return
	}
	recs, err := s.store.QueryMinutes(from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cfg := s.cfgMgr.Get()
	st := stats.Compute(recs, cfg.Thresholds, s.loc)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.cfgMgr.Get())
	case http.MethodPost:
		var req struct {
			DeviceHost      *string            `json:"device_host"`
			PollIntervalSec *int               `json:"poll_interval_sec"`
			RetentionDays   *int               `json:"retention_days"`
			Thresholds      *config.Thresholds `json:"thresholds"`
			Sync            *config.SyncConfig `json:"sync"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.cfgMgr.Update(func(c *config.Config) error {
			if req.DeviceHost != nil {
				c.DeviceHost = strings.TrimSpace(*req.DeviceHost)
			}
			if req.PollIntervalSec != nil {
				c.PollIntervalSec = *req.PollIntervalSec
			}
			if req.RetentionDays != nil {
				c.RetentionDays = *req.RetentionDays
			}
			if req.Thresholds != nil {
				c.Thresholds = *req.Thresholds
			}
			if req.Sync != nil {
				c.Sync = *req.Sync
			}
			return nil
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": s.cfgMgr.Get()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleFlush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.store.Flush(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	diskBytes, diskFiles := s.store.DiskUsage()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"disk_bytes": diskBytes,
		"disk_files": diskFiles,
	})
}

func (s *Server) checkSyncToken(r *http.Request) bool {
	tok := s.cfgMgr.Get().Sync.Token
	if tok == "" {
		return true
	}
	got := r.Header.Get("X-AirMon-Token")
	return subtle.ConstantTimeCompare([]byte(got), []byte(tok)) == 1
}

func (s *Server) handleHAHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req syncer.HeartbeatPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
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
	if req.HubPort > 0 && req.HubPort <= 65535 {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
			s.syncer.SetHubURL("http://" + net.JoinHostPort(host, strconv.Itoa(req.HubPort)))
		}
	}
	resp := s.syncer.HandleHeartbeat(req.LeaseSec, req.Snapshot, recs)
	writeJSON(w, http.StatusOK, resp)
}

var hubProxyClient = &http.Client{
	Timeout: 3 * time.Second,
	Transport: &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	},
}

func (s *Server) shouldProxyHistory(from, to int64) bool {
	if s.syncer == nil || s.syncer.HubURL() == "" {
		return false
	}
	return from == 0 || from < time.Now().Unix()-24*3600 || (to-from) > 24*3600
}

func (s *Server) tryProxyToHub(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-AirMon-Proxied") != "" {
		return false
	}
	hubURL := s.syncer.HubURL()
	if hubURL == "" {
		return false
	}
	target := hubURL + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-AirMon-Proxied", "1")
	if tok := s.cfgMgr.Get().Sync.Token; tok != "" {
		req.Header.Set("X-AirMon-Token", tok)
	}
	resp, err := hubProxyClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return false
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-AirMon-Source", "hub-proxy")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func (s *Server) handleHAGoodbye(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.syncer.HandleGoodbye()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ha_mode": s.syncer.HAMode()})
}

func (s *Server) handleHABackfill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	recs, err := storage.DecodeRawStream(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	accepted, err := s.syncer.HandleBackfill(recs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": accepted})
}

func (s *Server) handleSyncExportRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var afterTS int64
	if q := r.URL.Query().Get("after"); q != "" {
		afterTS, _ = strconv.ParseInt(q, 10, 64)
	}
	recs, err := s.store.ExportUnsyncedRaw(afterTS)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(recs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(storage.EncodeRawStream(recs))
}

func (s *Server) handleSyncAckRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		UpToTS int64 `json:"up_to_ts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sc := s.cfgMgr.Get().Sync
	acked, trimmed, files, err := s.store.AckAndTrimEdge(req.UpToTS, sc.EdgeKeepHours, sc.EdgeMaxOfflineDays)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.syncer.RecordPurge(acked + trimmed)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"acked":         acked,
		"trimmed":       trimmed,
		"removed_files": files,
	})
}

func (s *Server) handleSyncIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32*1024*1024))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	recs, err := storage.DecodeStream(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	accepted, maxTS, err := s.store.ImportRecords(recs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.syncer.RecordIngest(accepted)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"accepted":         accepted,
		"fsynced_up_to_ts": maxTS,
	})
}

func (s *Server) handleSyncExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var afterTS int64
	if q := r.URL.Query().Get("after"); q != "" {
		afterTS, _ = strconv.ParseInt(q, 10, 64)
	}
	recs, err := s.store.ExportRecords(afterTS)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(recs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(storage.EncodeStream(recs))
}

func (s *Server) handleSyncAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkSyncToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		UpToTS int64 `json:"up_to_ts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	removed, files, err := s.store.PurgeUpTo(req.UpToTS)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.syncer.RecordPurge(removed)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"removed_records": removed,
		"removed_files":   files,
	})
}

func (s *Server) handleSyncTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	err := s.syncer.TriggerNow(r.Context())
	resp := map[string]any{
		"ok":          err == nil,
		"sync_status": s.syncer.Status(),
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) parseRange(r *http.Request) (rng string, from, to int64) {
	q := r.URL.Query()
	rng = q.Get("range")
	now := time.Now().Unix()
	to = now

	if fStr := q.Get("from"); fStr != "" {
		if v, err := strconv.ParseInt(fStr, 10, 64); err == nil && v > 0 {
			from = v
			rng = "custom"
		}
	}
	if tStr := q.Get("to"); tStr != "" {
		if v, err := strconv.ParseInt(tStr, 10, 64); err == nil && v > 0 {
			to = v
		}
	}
	if rng == "custom" && from > 0 {
		return rng, from, to
	}

	switch rng {
	case "15m":
		return "15m", now - 900, now
	case "2h", "":
		return "2h", now - 2*3600, now
	case "24h":
		return "24h", now - 24*3600, now
	case "7d":
		return "7d", now - 7*86400, now
	case "30d":
		return "30d", now - 30*86400, now
	case "all":
		return "all", 0, now
	default:
		return "2h", now - 2*3600, now
	}
}

func minuteToSeriesPoint(m storage.MinuteRecord) seriesPoint {
	sp := seriesPoint{
		TS:   m.TS,
		Temp: m.Temp,
		Hum:  m.Hum,
		PM25: m.PM25,
		PM10: m.PM10,
		CO2:  m.CO2,
		TVOC: m.TVOC,
		HCHO: m.HCHO,
	}
	if m.HasMetric(storage.FlagRSSI) {
		v := m.RSSI
		sp.RSSI = &v
	}
	return sp
}

func rawToSeriesPoint(r storage.RawRecord) seriesPoint {
	mk := func(valid bool, v float64) storage.MetricStat {
		if !valid {
			return storage.MetricStat{}
		}
		return storage.MetricStat{Avg: v, Min: v, Max: v, Valid: true}
	}
	sp := seriesPoint{
		TS:   r.TS,
		Temp: mk(r.HasMetric(storage.FlagTemp), r.Temp),
		Hum:  mk(r.HasMetric(storage.FlagHum), r.Hum),
		PM25: mk(r.HasMetric(storage.FlagPM25), r.PM25),
		PM10: mk(r.HasMetric(storage.FlagPM10), r.PM10),
		CO2:  mk(r.HasMetric(storage.FlagCO2), r.CO2),
		TVOC: mk(r.HasMetric(storage.FlagTVOC), r.TVOC),
		HCHO: mk(r.HasMetric(storage.FlagHCHO), r.HCHO),
	}
	if r.HasMetric(storage.FlagRSSI) {
		v := r.RSSI
		sp.RSSI = &v
	}
	return sp
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var gzipPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	skip        bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	ct := g.Header().Get("Content-Type")
	if strings.Contains(ct, "octet-stream") || code == http.StatusNoContent {
		g.skip = true
		g.ResponseWriter.WriteHeader(code)
		return
	}
	g.Header().Set("Content-Encoding", "gzip")
	g.Header().Del("Content-Length")
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.skip {
		return g.ResponseWriter.Write(b)
	}
	return g.gz.Write(b)
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acceptsGzip := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
		if !acceptsGzip || strings.HasPrefix(r.URL.Path, "/api/sync/export") {
			next.ServeHTTP(w, r)
			return
		}
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(w)
		defer func() {
			_ = gz.Close()
			gzipPool.Put(gz)
		}()
		grw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		next.ServeHTTP(grw, r)
	})
}
