package storage

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"airmon/internal/device"
)

func TestBinaryRecordSizeAndRoundTrip(t *testing.T) {
	rec := MinuteRecord{
		TS:      1764310200,
		Samples: 6,
		RSSI:    -44,
		Flags:   FlagTemp | FlagHum | FlagPM25 | FlagPM10 | FlagCO2 | FlagTVOC | FlagHCHO | FlagRSSI,
		Temp:    MetricStat{Avg: 18.35, Min: 18.10, Max: 18.60, Valid: true},
		Hum:     MetricStat{Avg: 27.26, Min: 27.00, Max: 27.50, Valid: true},
		PM25:    MetricStat{Avg: 8.5, Min: 7.0, Max: 10.0, Valid: true},
		PM10:    MetricStat{Avg: 3.0, Min: 2.0, Max: 5.0, Valid: true},
		CO2:     MetricStat{Avg: 445, Min: 440, Max: 450, Valid: true},
		TVOC:    MetricStat{Avg: 12, Min: 7, Max: 18, Valid: true},
		HCHO:    MetricStat{Avg: 0.032, Min: 0.025, Max: 0.041, Valid: true},
	}

	raw := rec.MarshalBinary()
	if len(raw) != 52 {
		t.Fatalf("expected 52 bytes, got %d", len(raw))
	}
	got := UnmarshalMinuteRecord(raw[:])
	if got.TS != rec.TS || got.Samples != 6 || got.RSSI != -44 || got.Flags != rec.Flags {
		t.Fatalf("header mismatch: %+v", got)
	}
	if math.Abs(got.Temp.Avg-18.35) > 0.011 || math.Abs(got.HCHO.Max-0.041) > 0.0011 {
		t.Fatalf("metric mismatch: %+v", got)
	}
}

func TestStoreAggregationFlushQueryAndDedup(t *testing.T) {
	dir := t.TempDir()
	loc := time.FixedZone("CST", 8*3600)
	st, err := NewStore(dir, loc)
	if err != nil {
		t.Fatal(err)
	}

	baseTS := time.Date(2026, 11, 28, 15, 0, 0, 0, loc).Unix()
	// Minute 0: two samples
	st.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 5,
		RSSI:        -44,
		RSSIValid:   true,
		Temperature: device.MetricValue{Value: 20.0, Valid: true},
		CO2:         device.MetricValue{Value: 500, Valid: true},
	})
	st.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 25,
		RSSI:        -46,
		RSSIValid:   true,
		Temperature: device.MetricValue{Value: 22.0, Valid: true},
		CO2:         device.MetricValue{Value: 700, Valid: true},
	})
	// Minute 1: rolls minute 0 into pendingFlush
	st.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 65,
		RSSI:        -45,
		RSSIValid:   true,
		Temperature: device.MetricValue{Value: 21.0, Valid: true},
		CO2:         device.MetricValue{Value: 600, Valid: true},
	})

	if st.PendingCount() != 1 {
		t.Fatalf("expected 1 pending minute, got %d", st.PendingCount())
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	if st.PendingCount() != 0 {
		t.Fatalf("expected 0 pending after flush, got %d", st.PendingCount())
	}

	// Re-open store on same directory and verify persistence + live minute merging
	st2, err := NewStore(dir, loc)
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate minute 0 with updated reading to test dedup (newest wins)
	st2.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 40,
		Temperature: device.MetricValue{Value: 23.0, Valid: true},
		CO2:         device.MetricValue{Value: 800, Valid: true},
	})
	st2.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 120,
		Temperature: device.MetricValue{Value: 24.0, Valid: true},
		CO2:         device.MetricValue{Value: 900, Valid: true},
	})

	recs, err := st2.QueryMinutes(baseTS-60, baseTS+300)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 deduplicated minutes, got %d", len(recs))
	}
	if math.Abs(recs[0].Temp.Avg-23.0) > 0.02 || recs[1].CO2.Avg != 900 {
		t.Fatalf("unexpected query results: %+v", recs)
	}
	if len(st2.QueryLive(0, 0)) != 2 {
		t.Fatalf("expected 2 live samples in L0 ring")
	}
}

func TestDownsampleAndPrune(t *testing.T) {
	dir := t.TempDir()
	loc := time.UTC
	st, err := NewStore(dir, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Create an old monthly file from 2020-01
	oldFile := filepath.Join(dir, "2020-01.airbin")
	if err := os.WriteFile(oldFile, []byte("AM01\x01\x00\x34\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneOldFiles(365, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected old monthly file to be pruned")
	}

	var recs []MinuteRecord
	for i := 0; i < 100; i++ {
		recs = append(recs, MinuteRecord{
			TS:      int64(1700000000 + i*60),
			Samples: 6,
			Flags:   FlagCO2,
			CO2:     MetricStat{Avg: float64(400 + i), Min: float64(390 + i), Max: float64(410 + i), Valid: true},
		})
	}
	ds := Downsample(recs, 10)
	if len(ds) > 11 || len(ds) < 9 {
		t.Fatalf("unexpected downsampled length: %d", len(ds))
	}
	if ds[0].CO2.Min != 390 || ds[len(ds)-1].CO2.Max != 509 {
		t.Fatalf("expected preserved global min/max in buckets: first=%+v last=%+v", ds[0].CO2, ds[len(ds)-1].CO2)
	}
}

func TestStreamExportImportAndPurge(t *testing.T) {
	edgeDir := t.TempDir()
	hubDir := t.TempDir()
	loc := time.FixedZone("CST", 8*3600)

	edge, err := NewStore(edgeDir, loc)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := NewStore(hubDir, loc)
	if err != nil {
		t.Fatal(err)
	}

	baseTS := time.Date(2026, 11, 28, 10, 0, 0, 0, loc).Unix()
	for m := 0; m < 4; m++ {
		edge.AddSample(&device.DeviceSnapshot{
			Timestamp:   baseTS + int64(m*60) + 5,
			Temperature: device.MetricValue{Value: 20.0 + float64(m), Valid: true},
			CO2:         device.MetricValue{Value: 500 + float64(m*50), Valid: true},
		})
	}
	// Minute 3 is still curMinute; minutes 0..2 are in pendingFlush.
	if err := edge.Flush(); err != nil {
		t.Fatal(err)
	}
	// Add minute 4 so minute 3 becomes finalized in pendingFlush.
	edge.AddSample(&device.DeviceSnapshot{
		Timestamp:   baseTS + 4*60 + 5,
		Temperature: device.MetricValue{Value: 24.0, Valid: true},
		CO2:         device.MetricValue{Value: 700, Valid: true},
	})

	exported, err := edge.ExportRecords(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(exported) != 4 {
		t.Fatalf("expected 4 finalized records (3 disk + 1 pending), got %d", len(exported))
	}

	raw := EncodeStream(exported)
	decoded, err := DecodeStream(raw)
	if err != nil {
		t.Fatal(err)
	}

	accepted, maxTS, err := hub.ImportRecords(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if accepted != 4 || maxTS != baseTS+3*60 {
		t.Fatalf("unexpected import result: accepted=%d maxTS=%d", accepted, maxTS)
	}

	// Re-import overlapping duplicate should keep hub clean with 4 records.
	if _, _, err := hub.ImportRecords(decoded[:2]); err != nil {
		t.Fatal(err)
	}
	hubRecs, err := hub.QueryMinutes(0, 0)
	if err != nil || len(hubRecs) != 4 {
		t.Fatalf("expected 4 records on hub, got %d (err=%v)", len(hubRecs), err)
	}

	// Purge edge up to maxTS -> should remove all 3 disk records + 1 pending record AND delete the .airbin file!
	removedRecs, removedFiles, err := edge.PurgeUpTo(maxTS)
	if err != nil {
		t.Fatal(err)
	}
	if removedRecs != 4 || removedFiles != 1 {
		t.Fatalf("expected removedRecs=4 removedFiles=1, got %d, %d", removedRecs, removedFiles)
	}
	diskBytes, fileCount := edge.DiskUsage()
	if diskBytes != 0 || fileCount != 0 {
		t.Fatalf("expected 0 disk bytes on edge after full purge, got %d bytes (%d files)", diskBytes, fileCount)
	}
	// Active curMinute (minute 4) and L0 ring buffer should still be intact!
	if len(edge.QueryLive(0, 0)) != 5 {
		t.Fatalf("expected L0 ring buffer untouched")
	}
	rem, err := edge.QueryMinutes(0, 0)
	if err != nil || len(rem) != 1 || rem[0].TS != baseTS+4*60 {
		t.Fatalf("expected only active minute 4 remaining on edge, got %+v (err=%v)", rem, err)
	}
}

func TestRawRecordAndEdgeAckTrim(t *testing.T) {
	edgeDir := t.TempDir()
	hubDir := t.TempDir()
	loc := time.Local

	edge, err := NewStore(edgeDir, loc)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := NewStore(hubDir, loc)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	oldTS := now - 30*3600 // 30 hours ago (> 24h keep window)
	recentTS := now - 60   // 1 minute ago

	// 1. Round-trip 24-byte RawRecord
	rawRec := RawRecord{
		TS:    recentTS,
		Flags: FlagTemp | FlagHum | FlagCO2 | FlagPM25 | FlagRSSI,
		RSSI:  -42,
		Meta:  RawMetaUnsynced,
		Temp:  21.45,
		Hum:   33.50,
		PM25:  12,
		CO2:   567,
	}
	b := rawRec.MarshalBinary()
	if len(b) != 24 {
		t.Fatalf("expected 24 bytes, got %d", len(b))
	}
	dec := UnmarshalRawRecord(b[:])
	if dec.TS != rawRec.TS || dec.RSSI != -42 || !dec.IsUnsynced() || math.Abs(dec.Temp-21.45) > 0.02 || dec.CO2 != 567 {
		t.Fatalf("raw roundtrip mismatch: %+v", dec)
	}

	// 2. Edge collects old offline unsynced points (>24h ago) + recent unsynced points, flushed to disk.
	edge.AddRawSample(&device.DeviceSnapshot{
		Timestamp:   oldTS,
		Temperature: device.MetricValue{Value: 19.0, Valid: true},
		CO2:         device.MetricValue{Value: 800, Valid: true},
	}, true)
	edge.AddRawSample(&device.DeviceSnapshot{
		Timestamp:   recentTS,
		Temperature: device.MetricValue{Value: 20.5, Valid: true},
		CO2:         device.MetricValue{Value: 510, Valid: true},
	}, true)
	if err := edge.Flush(); err != nil {
		t.Fatal(err)
	}

	// Before ACK: even >24h old unsynced record MUST survive AckAndTrimEdge(0, 24, 30)!
	_, trimmedBefore, _, err := edge.AckAndTrimEdge(0, 24, 30)
	if err != nil || trimmedBefore != 0 {
		t.Fatalf("unsynced >24h record must not be trimmed before ACK: trimmed=%d err=%v", trimmedBefore, err)
	}

	// 3. Export unsynced -> Import to Hub (rebuilds L1 minutes too) -> ACK & trim on Edge
	unsynced, err := edge.ExportUnsyncedRaw(0)
	if err != nil || len(unsynced) != 2 {
		t.Fatalf("expected 2 unsynced raw records, got %d (err=%v)", len(unsynced), err)
	}
	accepted, maxTS, err := hub.ImportRawRecords(unsynced, true)
	if err != nil || accepted != 2 || maxTS != recentTS {
		t.Fatalf("hub ImportRawRecords failed: accepted=%d maxTS=%d err=%v", accepted, maxTS, err)
	}
	hubMins, err := hub.QueryMinutes(0, 0)
	if err != nil || len(hubMins) != 2 {
		t.Fatalf("expected hub L1 minutes rebuilt to 2, got %d (err=%v)", len(hubMins), err)
	}

	acked, trimmed, _, err := edge.AckAndTrimEdge(maxTS, 24, 30)
	if err != nil {
		t.Fatal(err)
	}
	if acked != 2 || trimmed != 1 {
		t.Fatalf("expected acked=2 trimmed=1 (30h old synced record), got acked=%d trimmed=%d", acked, trimmed)
	}
	remRaw, err := edge.QueryRaw(0, 0)
	if err != nil || len(remRaw) != 1 || remRaw[0].TS != recentTS || remRaw[0].IsUnsynced() {
		t.Fatalf("expected only recent synced record remaining on edge, got %+v (err=%v)", remRaw, err)
	}
}
