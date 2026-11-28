package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"airmon/internal/config"
	"airmon/internal/device"
	"airmon/internal/server"
	"airmon/internal/stats"
	"airmon/internal/storage"
	"airmon/internal/syncer"
	"airmon/internal/tray"
)

type liveHolder struct {
	mu       sync.RWMutex
	snap     *device.DeviceSnapshot
	online   bool
	lastPoll int64
	lastErr  string
}

func (l *liveHolder) SetSuccess(s *device.DeviceSnapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.snap = s
	l.online = true
	l.lastPoll = time.Now().Unix()
	l.lastErr = ""
}

func (l *liveHolder) SetError(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.online = false
	l.lastPoll = time.Now().Unix()
	if err != nil {
		l.lastErr = err.Error()
	}
}

func (l *liveHolder) Latest() (*device.DeviceSnapshot, bool, int64, string) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.snap, l.online, l.lastPoll, l.lastErr
}

func main() {
	exePath, _ := os.Executable()
	defaultCfg := filepath.Join(filepath.Dir(exePath), "config.json")

	cfgPath := flag.String("config", defaultCfg, "path to config.json")
	noTray := flag.Bool("no-tray", false, "run headless without system tray")
	flag.Parse()

	cfgMgr, err := config.LoadOrCreate(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	cfg := cfgMgr.Get()
	dashURL := buildDashboardURL(cfg.ListenAddr)

	if !*noTray {
		if !tray.AcquireSingleInstance(dashURL) {
			return
		}
	}

	loc := time.Local
	store, err := storage.NewStore(cfgMgr.ResolvedDataDir(), loc)
	if err != nil {
		log.Fatalf("init store: %v", err)
	}

	live := &liveHolder{}
	sy := syncer.New(cfgMgr, store)
	sy.SetLiveSetter(live.SetSuccess)
	srv := server.New(cfgMgr, store, sy, live, loc)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		ctrlMu sync.RWMutex
		ctrl   tray.Controller
	)
	setCtrl := func(c tray.Controller) {
		ctrlMu.Lock()
		ctrl = c
		ctrlMu.Unlock()
	}
	updateTray := func(st tray.State) {
		ctrlMu.RLock()
		c := ctrl
		ctrlMu.RUnlock()
		if c != nil {
			c.Update(st)
		}
	}

	// Start HTTP server
	go func() {
		log.Printf("AirMon listening on %s (config: %s, role: %s)", cfg.ListenAddr, cfgMgr.Path(), cfg.Sync.Role)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	// Start Edge <-> Hub background HA syncer
	go sy.Run(ctx)

	// Start 5s poller + 5m batch flusher
	go runPoller(ctx, cfgMgr, store, sy, live, updateTray)

	shutdown := func() {
		sy.SendGoodbye()
		cancel()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
		if err := store.Close(); err != nil {
			log.Printf("store close flush error: %v", err)
		}
	}

	if *noTray {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		shutdown()
		return
	}

	err = tray.Run(tray.Callbacks{
		DashboardURL: dashURL,
		OnFlush: func() {
			_ = store.Flush()
		},
		OnSync: func() {
			sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
			defer sCancel()
			_ = sy.TriggerNow(sCtx)
		},
		OnQuit: shutdown,
	}, setCtrl)
	if err != nil {
		log.Printf("tray exited with error (%v), falling back to headless wait", err)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		shutdown()
	}
}

func runPoller(
	ctx context.Context,
	cfgMgr *config.Manager,
	store *storage.Store,
	sy *syncer.Syncer,
	live *liveHolder,
	updateTray func(tray.State),
) {
	client := device.NewClient(5 * time.Second)
	consecFailures := 0
	var lastDiscover time.Time

	pollOnce := func() {
		cfg := cfgMgr.Get()

		// On Edge standby (active Hub lease), skip polling Daikin sensor and only flush if due.
		if cfg.Sync.Role == "edge" && !sy.ShouldEdgePoll() {
			flushEvery := time.Duration(cfg.FlushIntervalMin) * time.Minute
			if time.Since(store.LastFlushTime()) >= flushEvery {
				_ = store.Flush()
			}
			return
		}

		pCtx, cancel := context.WithTimeout(ctx, 4500*time.Millisecond)
		snap, err := client.FetchStatus(pCtx, cfg.DeviceHost)
		cancel()

		if err == nil {
			consecFailures = 0
			live.SetSuccess(snap)
			isEdgeTakeover := cfg.Sync.Role == "edge"
			rawRec := store.AddRawSample(snap, isEdgeTakeover)
			if cfg.Sync.Role == "hub" {
				sy.EnqueueHeartbeat(rawRec, snap)
			}
			updateTray(buildTrayState(snap, cfg, true, ""))

			flushEvery := time.Duration(cfg.FlushIntervalMin) * time.Minute
			if time.Since(store.LastFlushTime()) >= flushEvery {
				_ = store.Flush()
			}
			_ = store.PruneOldFiles(cfg.RetentionDays, false)
			return
		}

		consecFailures++
		live.SetError(err)
		prevSnap, _, _, _ := live.Latest()
		updateTray(buildTrayState(prevSnap, cfg, false, err.Error()))

		if cfg.AutoDiscover && consecFailures >= 6 && time.Since(lastDiscover) >= 5*time.Minute {
			lastDiscover = time.Now()
			dCtx, dCancel := context.WithTimeout(ctx, 12*time.Second)
			newIP, dErr := device.Discover(dCtx, cfg.DeviceHost, cfg.DeviceID)
			dCancel()
			if dErr == nil && newIP != "" && newIP != cfg.DeviceHost {
				log.Printf("rediscovered device %s at new IP %s", cfg.DeviceID, newIP)
				_ = cfgMgr.SetDeviceHost(newIP)
			}
		}
	}

	pollOnce()
	for {
		interval := time.Duration(cfgMgr.Get().PollIntervalSec) * time.Second
		if interval < 2*time.Second {
			interval = 5 * time.Second
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-sy.WakeCh():
			t.Stop()
			pollOnce()
		case <-t.C:
			pollOnce()
		}
	}
}

func buildTrayState(snap *device.DeviceSnapshot, cfg config.Config, online bool, errMsg string) tray.State {
	if !online || snap == nil {
		return tray.State{
			ColorKey:   "gray",
			Tooltip:    fmt.Sprintf("大金空气监控 · 离线 (%s)", cfg.DeviceHost),
			StatusLine: fmt.Sprintf("离线 · %s", cfg.DeviceHost),
		}
	}

	var t, h, p25, p10, co2, tvoc, hcho *float64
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

	comfort := stats.EvaluateComfort(t, h, p25, p10, co2, tvoc, hcho, cfg.Thresholds)
	valStr := func(m device.MetricValue, fmtStr string) string {
		if !m.Valid {
			return "--"
		}
		return fmt.Sprintf(fmtStr, m.Value)
	}
	tip := fmt.Sprintf("大金空气 [%s·%s]\n温%s°C 湿%s%% CO2:%sppm\nPM2.5:%s TVOC:%s",
		comfort.IAQGrade,
		comfort.ThermalLabel,
		valStr(snap.Temperature, "%.1f"),
		valStr(snap.Humidity, "%.0f"),
		valStr(snap.CO2, "%.0f"),
		valStr(snap.PM25, "%.0f"),
		valStr(snap.TVOC, "%.0f"),
	)
	return tray.State{
		ColorKey:   comfort.StatusColor,
		Tooltip:    tip,
		StatusLine: fmt.Sprintf("在线 · %s (%s)", cfg.DeviceHost, comfort.IAQGrade),
	}
}

func buildDashboardURL(listenAddr string) string {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		port = "8090"
	}
	return "http://127.0.0.1:" + port + "/"
}
