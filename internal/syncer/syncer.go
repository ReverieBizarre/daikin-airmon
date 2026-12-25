package syncer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"airmon/internal/config"
	"airmon/internal/device"
	"airmon/internal/storage"
)

// Status describes the live synchronization and HA active-standby state exposed via /api/live.
type Status struct {
	Role          string `json:"role"`
	HAMode        string `json:"ha_mode"`
	LeaseActive   bool   `json:"lease_active"`
	PeerURL       string `json:"peer_url"`
	LastSyncAt    int64  `json:"last_sync_at"`
	LastSuccessAt int64  `json:"last_success_at"`
	TotalSynced   int64  `json:"total_synced"`
	TotalPurged   int64  `json:"total_purged"`
	LastError     string `json:"last_error,omitempty"`
	Running       bool   `json:"running"`
}

// Syncer handles HA active-standby heartbeats, 5s raw mirroring/pulling, and safe edge trimming.
type Syncer struct {
	cfgMgr     *config.Manager
	store      *storage.Store
	httpClient *http.Client
	triggerCh  chan struct{}
	wakeCh     chan struct{}
	liveSetter func(*device.DeviceSnapshot)

	mu     sync.RWMutex
	status Status
	syncMu sync.Mutex

	haMu           sync.RWMutex
	leaseExpiry    time.Time
	lastBackfillAt time.Time
	hubURL         string

	hbMu     sync.Mutex
	hbBuf    []storage.RawRecord
	lastSnap *device.DeviceSnapshot
}

// New creates a new Syncer.
func New(cfgMgr *config.Manager, store *storage.Store) *Syncer {
	cfg := cfgMgr.Get()
	return &Syncer{
		cfgMgr:     cfgMgr,
		store:      store,
		httpClient: &http.Client{Timeout: 8 * time.Second},
		triggerCh:  make(chan struct{}, 1),
		wakeCh:     make(chan struct{}, 1),
		status: Status{
			Role:    cfg.Sync.Role,
			PeerURL: cfg.Sync.PeerURL,
		},
	}
}

// SetLiveSetter registers a callback to update the node's live snapshot when receiving Hub heartbeats.
func (s *Syncer) SetLiveSetter(fn func(*device.DeviceSnapshot)) {
	s.liveSetter = fn
}

// WakeCh signals Edge's poller to wake immediately when Hub sends goodbye.
func (s *Syncer) WakeCh() <-chan struct{} {
	return s.wakeCh
}

// ShouldEdgePoll returns true if Edge should actively poll the Daikin sensor (lease expired or not in edge role).
func (s *Syncer) ShouldEdgePoll() bool {
	cfg := s.cfgMgr.Get()
	if cfg.Sync.Role != "edge" {
		return true
	}
	s.haMu.RLock()
	exp := s.leaseExpiry
	s.haMu.RUnlock()
	return exp.IsZero() || !time.Now().Before(exp)
}

// HAMode returns the current active-standby state string.
func (s *Syncer) HAMode() string {
	cfg := s.cfgMgr.Get()
	switch cfg.Sync.Role {
	case "hub":
		return "hub_active"
	case "edge":
		if s.ShouldEdgePoll() {
			return "edge_takeover"
		}
		return "edge_standby"
	default:
		return "standalone"
	}
}

// Status returns a thread-safe snapshot of the current sync and HA status.
func (s *Syncer) Status() Status {
	s.mu.RLock()
	st := s.status
	s.mu.RUnlock()

	cfg := s.cfgMgr.Get()
	st.Role = cfg.Sync.Role
	st.PeerURL = cfg.Sync.PeerURL
	st.HAMode = s.HAMode()

	s.haMu.RLock()
	st.LeaseActive = !s.leaseExpiry.IsZero() && time.Now().Before(s.leaseExpiry)
	s.haMu.RUnlock()
	return st
}

// EnqueueHeartbeat buffers a newly polled 5s RawRecord on Hub to push on the next 10s heartbeat.
func (s *Syncer) EnqueueHeartbeat(rec storage.RawRecord, snap *device.DeviceSnapshot) {
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	if rec.TS > 0 {
		s.hbBuf = append(s.hbBuf, rec)
		if len(s.hbBuf) > 240 {
			s.hbBuf = s.hbBuf[len(s.hbBuf)-240:]
		}
	}
	if snap != nil {
		s.lastSnap = snap
	}
}

// RecordIngest updates hub-side metrics when an edge pushes data.
func (s *Syncer) RecordIngest(accepted int) {
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.LastSyncAt = now
	s.status.LastSuccessAt = now
	s.status.TotalSynced += int64(accepted)
	s.status.LastError = ""
}

// RecordPurge updates edge-side metrics when a hub ACKs/trims records.
func (s *Syncer) RecordPurge(removed int) {
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.LastSyncAt = now
	s.status.LastSuccessAt = now
	s.status.TotalPurged += int64(removed)
	s.status.LastError = ""
}

// TriggerNow runs a single sync/heartbeat cycle synchronously.
func (s *Syncer) TriggerNow(ctx context.Context) error {
	return s.SyncOnce(ctx)
}

// HeartbeatPayload is sent from Hub (PC) to Edge (router) every ~10 seconds.
type HeartbeatPayload struct {
	TS       int64                  `json:"ts"`
	LeaseSec int                    `json:"lease_sec"`
	HubPort  int                    `json:"hub_port,omitempty"`
	Snapshot *device.DeviceSnapshot `json:"snapshot,omitempty"`
	RawB64   string                 `json:"raw_b64,omitempty"`
}

// HeartbeatResponse is returned by Edge (K3C) to Hub (PC).
type HeartbeatResponse struct {
	OK            bool   `json:"ok"`
	UnsyncedCount int    `json:"unsynced_count"`
	NeedBackfill  bool   `json:"need_backfill"`
	HAMode        string `json:"ha_mode"`
}

// HandleHeartbeat processes an incoming Hub heartbeat on Edge.
func (s *Syncer) HandleHeartbeat(leaseSec int, snap *device.DeviceSnapshot, recs []storage.RawRecord) HeartbeatResponse {
	if leaseSec < 10 {
		leaseSec = 20
	}
	s.haMu.Lock()
	s.leaseExpiry = time.Now().Add(time.Duration(leaseSec) * time.Second)
	lastBF := s.lastBackfillAt
	s.haMu.Unlock()

	if len(recs) > 0 {
		s.store.IngestSyncedRaw(recs, snap)
	}
	if snap != nil && s.liveSetter != nil {
		s.liveSetter(snap)
	}

	total, unsynced := s.store.RawStats()
	needBackfill := total < 10 && time.Since(lastBF) > 2*time.Minute

	now := time.Now().Unix()
	s.mu.Lock()
	s.status.LastSyncAt = now
	s.status.LastSuccessAt = now
	s.status.TotalSynced += int64(len(recs))
	s.status.LastError = ""
	s.mu.Unlock()

	return HeartbeatResponse{
		OK:            true,
		UnsyncedCount: unsynced,
		NeedBackfill:  needBackfill,
		HAMode:        s.HAMode(),
	}
}

// HandleBackfill imports Hub's recent 24h raw window onto Edge so its RAM cache refills immediately after router reboot.
func (s *Syncer) HandleBackfill(recs []storage.RawRecord) (int, error) {
	accepted, _, err := s.store.ImportRawRecords(recs, true)
	if err != nil {
		return 0, err
	}
	s.haMu.Lock()
	s.lastBackfillAt = time.Now()
	s.haMu.Unlock()
	s.RecordIngest(accepted)
	return accepted, nil
}

// SetHubURL records the online Hub's base URL learned from incoming heartbeat packets.
func (s *Syncer) SetHubURL(url string) {
	u := strings.TrimRight(strings.TrimSpace(url), "/")
	if u == "" {
		return
	}
	s.haMu.Lock()
	s.hubURL = u
	s.haMu.Unlock()
}

// HubURL returns the online Hub's base URL when running as Edge with an active lease.
func (s *Syncer) HubURL() string {
	cfg := s.cfgMgr.Get()
	if cfg.Sync.Role != "edge" {
		return ""
	}
	s.haMu.RLock()
	defer s.haMu.RUnlock()
	if s.hubURL == "" || s.leaseExpiry.IsZero() || !time.Now().Before(s.leaseExpiry) {
		return ""
	}
	return s.hubURL
}

// HandleGoodbye clears the active Hub lease on Edge and wakes Edge's poller immediately.
func (s *Syncer) HandleGoodbye() {
	s.haMu.Lock()
	s.leaseExpiry = time.Time{}
	s.hubURL = ""
	s.haMu.Unlock()

	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// SendGoodbye notifies PeerURL (K3C) on graceful PC shutdown so K3C takes over polling within 1s.
func (s *Syncer) SendGoodbye() {
	cfg := s.cfgMgr.Get()
	peer := strings.TrimRight(strings.TrimSpace(cfg.Sync.PeerURL), "/")
	if cfg.Sync.Role != "hub" || peer == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/api/ha/goodbye", bytes.NewReader([]byte("{}")))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Sync.Token != "" {
		req.Header.Set("X-AirMon-Token", cfg.Sync.Token)
	}
	if resp, err := s.httpClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// Run starts the background sync/heartbeat loop until ctx is canceled.
func (s *Syncer) Run(ctx context.Context) {
	s.mu.Lock()
	s.status.Running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.status.Running = false
		s.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return
	case <-time.After(1500 * time.Millisecond):
	}
	_ = s.SyncOnce(ctx)

	for {
		cfg := s.cfgMgr.Get()
		var interval time.Duration
		if cfg.Sync.Role == "hub" {
			interval = time.Duration(cfg.Sync.HeartbeatSec) * time.Second
			if interval < 5*time.Second {
				interval = 10 * time.Second
			}
		} else {
			interval = time.Duration(cfg.Sync.IntervalSec) * time.Second
			if interval < 15*time.Second {
				interval = 60 * time.Second
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.triggerCh:
			timer.Stop()
			_ = s.SyncOnce(ctx)
		case <-timer.C:
			_ = s.SyncOnce(ctx)
		}
	}
}

// SyncOnce executes one sync/heartbeat cycle according to role and peer_url.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	cfg := s.cfgMgr.Get()
	peer := strings.TrimRight(strings.TrimSpace(cfg.Sync.PeerURL), "/")
	if cfg.Sync.Role == "standalone" {
		return nil
	}

	var err error
	switch cfg.Sync.Role {
	case "hub":
		if peer != "" {
			err = s.runHubCycle(ctx, peer, cfg.ListenAddr, cfg.Sync)
		}
	case "edge":
		err = s.runEdgeCycle(ctx, peer, cfg.Sync)
	}

	now := time.Now().Unix()
	s.mu.Lock()
	s.status.LastSyncAt = now
	if err != nil {
		s.status.LastError = err.Error()
	} else {
		s.status.LastError = ""
		s.status.LastSuccessAt = now
	}
	s.mu.Unlock()
	return err
}

func parseListenPort(addr string) int {
	_, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return 0
	}
	return p
}

func (s *Syncer) runHubCycle(ctx context.Context, peer, listenAddr string, sc config.SyncConfig) error {
	// 1. Drain buffered 5s raw records for this heartbeat
	s.hbMu.Lock()
	recs := s.hbBuf
	s.hbBuf = nil
	snap := s.lastSnap
	s.hbMu.Unlock()

	payload := HeartbeatPayload{
		TS:       time.Now().Unix(),
		LeaseSec: sc.LeaseTimeoutSec,
		HubPort:  parseListenPort(listenAddr),
		Snapshot: snap,
	}
	if len(recs) > 0 {
		payload.RawB64 = base64.StdEncoding.EncodeToString(storage.EncodeRawStream(recs))
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/api/ha/heartbeat", bytes.NewReader(bodyBytes))
	if err != nil {
		s.requeueHeartbeat(recs)
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if sc.Token != "" {
		req.Header.Set("X-AirMon-Token", sc.Token)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.requeueHeartbeat(recs)
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		s.requeueHeartbeat(recs)
		return err
	}
	if resp.StatusCode != http.StatusOK {
		s.requeueHeartbeat(recs)
		return fmt.Errorf("heartbeat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var hbResp HeartbeatResponse
	if err := json.Unmarshal(respBody, &hbResp); err != nil {
		return fmt.Errorf("invalid heartbeat response: %w", err)
	}

	// 2. If Edge collected offline unsynced points, pull + fsync + ACK immediately
	if hbResp.UnsyncedCount > 0 {
		if err := s.pullUnsyncedFromEdge(ctx, peer, sc); err != nil {
			return err
		}
	}

	// 3. If Edge has empty RAM (e.g. router reboot), backfill recent 24h raw points
	s.haMu.RLock()
	shouldBF := hbResp.NeedBackfill && time.Since(s.lastBackfillAt) > 2*time.Minute
	s.haMu.RUnlock()
	if shouldBF {
		if err := s.backfillEdge24h(ctx, peer, sc); err != nil {
			return err
		}
	}

	return nil
}

func (s *Syncer) requeueHeartbeat(recs []storage.RawRecord) {
	if len(recs) == 0 {
		return
	}
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	combined := append(recs, s.hbBuf...)
	if len(combined) > 240 {
		combined = combined[len(combined)-240:]
	}
	s.hbBuf = combined
}

func (s *Syncer) pullUnsyncedFromEdge(ctx context.Context, peer string, sc config.SyncConfig) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peer+"/api/sync/export_raw?unsynced=1", nil)
	if err != nil {
		return err
	}
	if sc.Token != "" {
		req.Header.Set("X-AirMon-Token", sc.Token)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("export_raw HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if len(body) == 0 {
		return nil
	}

	recs, err := storage.DecodeRawStream(body)
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return nil
	}

	accepted, maxTS, err := s.store.ImportRawRecords(recs, true)
	if err != nil {
		return err
	}

	var purged int
	if accepted > 0 && maxTS > 0 {
		ackBody, _ := json.Marshal(map[string]int64{"up_to_ts": maxTS})
		ackReq, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/api/sync/ack_raw", bytes.NewReader(ackBody))
		if err == nil {
			ackReq.Header.Set("Content-Type", "application/json")
			if sc.Token != "" {
				ackReq.Header.Set("X-AirMon-Token", sc.Token)
			}
			if ackResp, err := s.httpClient.Do(ackReq); err == nil {
				var ackRes struct {
					OK      bool `json:"ok"`
					Acked   int  `json:"acked"`
					Trimmed int  `json:"trimmed"`
				}
				_ = json.NewDecoder(ackResp.Body).Decode(&ackRes)
				ackResp.Body.Close()
				purged = ackRes.Acked + ackRes.Trimmed
			}
		}
	}

	s.mu.Lock()
	s.status.TotalSynced += int64(accepted)
	s.status.TotalPurged += int64(purged)
	s.mu.Unlock()
	return nil
}

func (s *Syncer) backfillEdge24h(ctx context.Context, peer string, sc config.SyncConfig) error {
	now := time.Now().Unix()
	from := now - int64(sc.EdgeKeepHours)*3600
	recs, err := s.store.QueryRaw(from, now)
	if err != nil || len(recs) == 0 {
		return err
	}
	for i := range recs {
		recs[i].Meta &^= storage.RawMetaUnsynced
	}
	stream := storage.EncodeRawStream(recs)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/api/ha/backfill", bytes.NewReader(stream))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if sc.Token != "" {
		req.Header.Set("X-AirMon-Token", sc.Token)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("backfill HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	s.haMu.Lock()
	s.lastBackfillAt = time.Now()
	s.haMu.Unlock()
	return nil
}

func (s *Syncer) runEdgeCycle(_ context.Context, _ string, sc config.SyncConfig) error {
	// Periodically trim synced data older than EdgeKeepHours (24h) while preserving unsynced offline data.
	_, trimmed, _, err := s.store.AckAndTrimEdge(0, sc.EdgeKeepHours, sc.EdgeMaxOfflineDays)
	if err != nil {
		return err
	}
	if trimmed > 0 {
		s.mu.Lock()
		s.status.TotalPurged += int64(trimmed)
		s.mu.Unlock()
	}
	return nil
}

func (s *Syncer) pullLegacyMinutes(ctx context.Context, peer string, sc config.SyncConfig) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peer+"/api/sync/export?after=0", nil)
	if err != nil {
		return err
	}
	if sc.Token != "" {
		req.Header.Set("X-AirMon-Token", sc.Token)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil || len(body) == 0 {
		return nil
	}
	recs, err := storage.DecodeStream(body)
	if err != nil || len(recs) == 0 {
		return nil
	}
	accepted, maxTS, err := s.store.ImportRecords(recs)
	if err == nil && accepted > 0 && maxTS > 0 {
		ackBody, _ := json.Marshal(map[string]int64{"up_to_ts": maxTS})
		ackReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/api/sync/ack", bytes.NewReader(ackBody))
		if ackReq != nil {
			ackReq.Header.Set("Content-Type", "application/json")
			if sc.Token != "" {
				ackReq.Header.Set("X-AirMon-Token", sc.Token)
			}
			if r2, e2 := s.httpClient.Do(ackReq); e2 == nil {
				r2.Body.Close()
			}
		}
	}
	return nil
}
