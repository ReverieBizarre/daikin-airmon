package storage

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"airmon/internal/device"
)

const l0RingCapacity = 1440 // 2 hours at 5-second polling

type metricAcc struct {
	sum   float64
	min   float64
	max   float64
	count uint16
}

func (a *metricAcc) add(v float64) {
	if a.count == 0 {
		a.min = v
		a.max = v
	} else {
		if v < a.min {
			a.min = v
		}
		if v > a.max {
			a.max = v
		}
	}
	a.sum += v
	a.count++
}

func (a metricAcc) stat() MetricStat {
	if a.count == 0 {
		return MetricStat{}
	}
	return MetricStat{
		Avg:   a.sum / float64(a.count),
		Min:   a.min,
		Max:   a.max,
		Valid: true,
	}
}

type minuteAcc struct {
	ts      int64
	samples uint16
	rssiSum int64
	rssiCnt uint16
	temp    metricAcc
	hum     metricAcc
	pm25    metricAcc
	pm10    metricAcc
	co2     metricAcc
	tvoc    metricAcc
	hcho    metricAcc
}

func (m *minuteAcc) add(s *device.DeviceSnapshot) {
	m.samples++
	if s.RSSIValid {
		m.rssiSum += int64(s.RSSI)
		m.rssiCnt++
	}
	if s.Temperature.Valid {
		m.temp.add(s.Temperature.Value)
	}
	if s.Humidity.Valid {
		m.hum.add(s.Humidity.Value)
	}
	if s.PM25.Valid {
		m.pm25.add(s.PM25.Value)
	}
	if s.PM10.Valid {
		m.pm10.add(s.PM10.Value)
	}
	if s.CO2.Valid {
		m.co2.add(s.CO2.Value)
	}
	if s.TVOC.Valid {
		m.tvoc.add(s.TVOC.Value)
	}
	if s.HCHO.Valid {
		m.hcho.add(s.HCHO.Value)
	}
}

func (m *minuteAcc) toRecord() MinuteRecord {
	var flags uint8
	temp := m.temp.stat()
	if temp.Valid {
		flags |= FlagTemp
	}
	hum := m.hum.stat()
	if hum.Valid {
		flags |= FlagHum
	}
	pm25 := m.pm25.stat()
	if pm25.Valid {
		flags |= FlagPM25
	}
	pm10 := m.pm10.stat()
	if pm10.Valid {
		flags |= FlagPM10
	}
	co2 := m.co2.stat()
	if co2.Valid {
		flags |= FlagCO2
	}
	tvoc := m.tvoc.stat()
	if tvoc.Valid {
		flags |= FlagTVOC
	}
	hcho := m.hcho.stat()
	if hcho.Valid {
		flags |= FlagHCHO
	}

	var rssi int8
	if m.rssiCnt > 0 {
		flags |= FlagRSSI
		avgRssi := m.rssiSum / int64(m.rssiCnt)
		if avgRssi < -128 {
			avgRssi = -128
		} else if avgRssi > 127 {
			avgRssi = 127
		}
		rssi = int8(avgRssi)
	}

	cnt := m.samples
	if cnt > 255 {
		cnt = 255
	}
	return MinuteRecord{
		TS:      m.ts,
		Samples: uint8(cnt),
		RSSI:    rssi,
		Flags:   flags,
		Temp:    temp,
		Hum:     hum,
		PM25:    pm25,
		PM10:    pm10,
		CO2:     co2,
		TVOC:    tvoc,
		HCHO:    hcho,
	}
}

// Store manages the L0 high-resolution ring buffer + daily .rawbin files,
// L1 1-minute aggregation + monthly .airbin files, and Edge/Hub sync buffers.
// Locking order: always acquire diskMu before mu if both are needed.
type Store struct {
	diskMu          sync.Mutex
	mu              sync.RWMutex
	dataDir         string
	loc             *time.Location
	ring            [l0RingCapacity]LiveSample
	ringHead        int
	ringCount       int
	curMinute       *minuteAcc
	pendingFlush    []MinuteRecord
	pendingRawFlush []RawRecord
	lastFlushAt     time.Time
	lastPruneDay    string
}

// NewStore initializes a Store backed by dataDir.
func NewStore(dataDir string, loc *time.Location) (*Store, error) {
	if loc == nil {
		loc = time.Local
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	return &Store{
		dataDir:     dataDir,
		loc:         loc,
		lastFlushAt: time.Now(),
	}, nil
}

// AddSample ingests a snapshot as synced (legacy helper).
func (s *Store) AddSample(snap *device.DeviceSnapshot) {
	s.AddRawSample(snap, false)
}

// AddRawSample ingests a snapshot into L0 ring buffer, L1 minute accumulator, and pendingRawFlush.
func (s *Store) AddRawSample(snap *device.DeviceSnapshot, unsynced bool) RawRecord {
	if snap == nil {
		return RawRecord{}
	}
	raw := SnapshotToRaw(snap, unsynced)
	sample := snapshotToLive(snap)
	minTS := (snap.Timestamp / 60) * 60

	s.mu.Lock()
	defer s.mu.Unlock()

	s.ring[s.ringHead] = sample
	s.ringHead = (s.ringHead + 1) % l0RingCapacity
	if s.ringCount < l0RingCapacity {
		s.ringCount++
	}

	if s.curMinute == nil {
		s.curMinute = &minuteAcc{ts: minTS}
	} else if s.curMinute.ts != minTS {
		if s.curMinute.samples > 0 {
			s.pendingFlush = append(s.pendingFlush, s.curMinute.toRecord())
		}
		s.curMinute = &minuteAcc{ts: minTS}
	}
	s.curMinute.add(snap)
	s.pendingRawFlush = append(s.pendingRawFlush, raw)
	return raw
}

// IngestSyncedRaw mirrors synced raw records received via PC heartbeat on Edge into RAM buffers
// without writing to disk on every heartbeat (batched during Flush).
func (s *Store) IngestSyncedRaw(recs []RawRecord, baseMeta *device.DeviceSnapshot) {
	if len(recs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range recs {
		r.Meta &^= RawMetaUnsynced
		snap := RawToSnapshot(r, baseMeta)
		sample := snapshotToLive(snap)
		minTS := (r.TS / 60) * 60

		s.ring[s.ringHead] = sample
		s.ringHead = (s.ringHead + 1) % l0RingCapacity
		if s.ringCount < l0RingCapacity {
			s.ringCount++
		}

		if s.curMinute == nil {
			s.curMinute = &minuteAcc{ts: minTS}
		} else if s.curMinute.ts != minTS {
			if s.curMinute.samples > 0 {
				s.pendingFlush = append(s.pendingFlush, s.curMinute.toRecord())
			}
			s.curMinute = &minuteAcc{ts: minTS}
		}
		s.curMinute.addRaw(r)
		s.pendingRawFlush = append(s.pendingRawFlush, r)
	}
}

// PendingCount returns the number of finalized minutes waiting to be flushed.
func (s *Store) PendingCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pendingFlush)
}

// LastFlushTime returns the time of the most recent successful flush.
func (s *Store) LastFlushTime() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFlushAt
}

// Flush writes all finalized pending MinuteRecords (.airbin) and RawRecords (.rawbin) to disk.
func (s *Store) Flush() error {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	s.mu.Lock()
	if len(s.pendingFlush) == 0 && len(s.pendingRawFlush) == 0 {
		s.lastFlushAt = time.Now()
		s.mu.Unlock()
		return nil
	}
	minBatch := make([]MinuteRecord, len(s.pendingFlush))
	copy(minBatch, s.pendingFlush)
	rawBatch := make([]RawRecord, len(s.pendingRawFlush))
	copy(rawBatch, s.pendingRawFlush)
	s.mu.Unlock()

	if len(minBatch) > 0 {
		if err := s.writeBatch(minBatch); err != nil {
			return err
		}
	}
	if len(rawBatch) > 0 {
		if err := s.writeRawBatch(rawBatch); err != nil {
			return err
		}
	}

	s.mu.Lock()
	if len(minBatch) > 0 {
		flushedSet := make(map[int64]struct{}, len(minBatch))
		for _, r := range minBatch {
			flushedSet[r.TS] = struct{}{}
		}
		remaining := s.pendingFlush[:0]
		for _, r := range s.pendingFlush {
			if _, ok := flushedSet[r.TS]; !ok {
				remaining = append(remaining, r)
			}
		}
		s.pendingFlush = remaining
	}
	if len(rawBatch) > 0 {
		flushedRaw := make(map[int64]struct{}, len(rawBatch))
		for _, r := range rawBatch {
			flushedRaw[r.TS] = struct{}{}
		}
		remRaw := s.pendingRawFlush[:0]
		for _, r := range s.pendingRawFlush {
			if _, ok := flushedRaw[r.TS]; !ok {
				remRaw = append(remRaw, r)
			}
		}
		s.pendingRawFlush = remRaw
	}
	s.lastFlushAt = time.Now()
	s.mu.Unlock()
	return nil
}

// Close finalizes the active minute accumulator (if non-empty) and flushes all pending data to disk.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.curMinute != nil && s.curMinute.samples > 0 {
		s.pendingFlush = append(s.pendingFlush, s.curMinute.toRecord())
		s.curMinute = nil
	}
	s.mu.Unlock()
	return s.Flush()
}

// QueryRaw returns deduplicated RawRecords within [from, to] in ascending chronological order.
func (s *Store) QueryRaw(from, to int64) ([]RawRecord, error) {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	files, err := s.matchingRawFiles(from, to)
	if err != nil {
		return nil, err
	}

	byTS := make(map[int64]RawRecord)
	for _, path := range files {
		recs, err := readRawbinFile(path)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if (from == 0 || r.TS >= from) && (to == 0 || r.TS <= to) {
				byTS[r.TS] = r
			}
		}
	}

	s.mu.RLock()
	for _, r := range s.pendingRawFlush {
		if (from == 0 || r.TS >= from) && (to == 0 || r.TS <= to) {
			byTS[r.TS] = r
		}
	}
	s.mu.RUnlock()

	if len(byTS) == 0 {
		return nil, nil
	}
	out := make([]RawRecord, 0, len(byTS))
	for _, r := range byTS {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// ImportRawRecords merges incoming raw records into daily .rawbin files (fsynced atomically)
// and rebuilds the affected 1-minute .airbin rollups.
func (s *Store) ImportRawRecords(recs []RawRecord, clearUnsynced bool) (accepted int, maxTS int64, err error) {
	if len(recs) == 0 {
		return 0, 0, nil
	}

	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return 0, 0, err
	}

	byDay := make(map[string][]RawRecord)
	for _, r := range recs {
		if clearUnsynced {
			r.Meta &^= RawMetaUnsynced
		}
		if r.TS > maxTS {
			maxTS = r.TS
		}
		ymd := time.Unix(r.TS, 0).In(s.loc).Format("2006-01-02")
		byDay[ymd] = append(byDay[ymd], r)
	}

	var minsToImport []MinuteRecord
	for ymd, incoming := range byDay {
		path := filepath.Join(s.dataDir, ymd+".rawbin")
		byTS := make(map[int64]RawRecord)

		if existing, err := readRawbinFile(path); err == nil {
			for _, r := range existing {
				byTS[r.TS] = r
			}
		} else if !os.IsNotExist(err) {
			return 0, 0, err
		}

		touchedMin := make(map[int64]struct{})
		for _, r := range incoming {
			if prev, ok := byTS[r.TS]; ok {
				if clearUnsynced {
					r.Meta &^= RawMetaUnsynced
				} else if prev.IsUnsynced() && !r.IsUnsynced() {
					// Keep synced state if incoming is synced.
				}
			}
			byTS[r.TS] = r
			touchedMin[(r.TS/60)*60] = struct{}{}
		}

		merged := make([]RawRecord, 0, len(byTS))
		var touchedRaw []RawRecord
		for _, r := range byTS {
			merged = append(merged, r)
			if _, ok := touchedMin[(r.TS/60)*60]; ok {
				touchedRaw = append(touchedRaw, r)
			}
		}
		sort.Slice(merged, func(i, j int) bool { return merged[i].TS < merged[j].TS })

		if err := writeRawbinAtomic(path, merged); err != nil {
			return 0, 0, err
		}
		minsToImport = append(minsToImport, AggregateRawToMinutes(touchedRaw)...)
	}

	if len(minsToImport) > 0 {
		if _, _, err := s.importRecordsLocked(minsToImport); err != nil {
			return 0, 0, err
		}
	}
	return len(recs), maxTS, nil
}

// ExportUnsyncedRaw returns deduplicated ascending RawRecords marked with RawMetaUnsynced and TS > afterTS.
func (s *Store) ExportUnsyncedRaw(afterTS int64) ([]RawRecord, error) {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	files, err := s.matchingRawFiles(afterTS+1, 0)
	if err != nil {
		return nil, err
	}

	byTS := make(map[int64]RawRecord)
	for _, path := range files {
		recs, err := readRawbinFile(path)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if r.IsUnsynced() && r.TS > afterTS {
				byTS[r.TS] = r
			}
		}
	}

	s.mu.RLock()
	for _, r := range s.pendingRawFlush {
		if r.IsUnsynced() && r.TS > afterTS {
			byTS[r.TS] = r
		}
	}
	s.mu.RUnlock()

	if len(byTS) == 0 {
		return nil, nil
	}
	out := make([]RawRecord, 0, len(byTS))
	for _, r := range byTS {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// AckAndTrimEdge clears RawMetaUnsynced up to upToTS, trims synced records older than keepHours,
// and enforces the maxOfflineDays safety cap on unsynced records.
func (s *Store) AckAndTrimEdge(upToTS int64, keepHours int, maxOfflineDays int) (acked int, trimmed int, removedFiles int, err error) {
	now := time.Now().Unix()
	var syncCutoff int64 = math.MaxInt64
	if keepHours > 0 {
		syncCutoff = now - int64(keepHours)*3600
	}
	var offlineCutoff int64
	if maxOfflineDays > 0 {
		offlineCutoff = now - int64(maxOfflineDays)*86400
	}

	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	unsyncedMonths := make(map[string]bool)

	s.mu.Lock()
	if len(s.pendingRawFlush) > 0 {
		keptRaw := s.pendingRawFlush[:0]
		for _, r := range s.pendingRawFlush {
			if upToTS > 0 && r.TS <= upToTS && r.IsUnsynced() {
				r.Meta &^= RawMetaUnsynced
				acked++
			}
			if r.IsUnsynced() {
				if offlineCutoff > 0 && r.TS < offlineCutoff {
					trimmed++
					continue
				}
				ym := time.Unix(r.TS, 0).In(s.loc).Format("2006-01")
				unsyncedMonths[ym] = true
			} else if r.TS < syncCutoff {
				trimmed++
				continue
			}
			keptRaw = append(keptRaw, r)
		}
		s.pendingRawFlush = keptRaw
	}
	if len(s.pendingFlush) > 0 {
		keptMin := s.pendingFlush[:0]
		for _, r := range s.pendingFlush {
			ym := time.Unix(r.TS, 0).In(s.loc).Format("2006-01")
			if !unsyncedMonths[ym] && r.TS < syncCutoff {
				continue
			}
			keptMin = append(keptMin, r)
		}
		s.pendingFlush = keptMin
	}
	s.mu.Unlock()

	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return acked, trimmed, 0, nil
		}
		return acked, trimmed, 0, err
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".rawbin") {
			continue
		}
		path := filepath.Join(s.dataDir, e.Name())
		recs, err := readRawbinFile(path)
		if err != nil {
			continue
		}
		changed := false
		var kept []RawRecord
		for _, r := range recs {
			if upToTS > 0 && r.TS <= upToTS && r.IsUnsynced() {
				r.Meta &^= RawMetaUnsynced
				acked++
				changed = true
			}
			if r.IsUnsynced() {
				if offlineCutoff > 0 && r.TS < offlineCutoff {
					trimmed++
					changed = true
					continue
				}
				ym := time.Unix(r.TS, 0).In(s.loc).Format("2006-01")
				unsyncedMonths[ym] = true
			} else if r.TS < syncCutoff {
				trimmed++
				changed = true
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			if err := os.Remove(path); err == nil {
				removedFiles++
			}
		} else if changed {
			if err := writeRawbinAtomic(path, kept); err != nil {
				return acked, trimmed, removedFiles, err
			}
		}
	}

	// Trim synced .airbin files older than syncCutoff when no unsynced raw records remain in that month.
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".airbin") {
			continue
		}
		ym := strings.TrimSuffix(e.Name(), ".airbin")
		if unsyncedMonths[ym] {
			continue
		}
		path := filepath.Join(s.dataDir, e.Name())
		recs, err := readAirbinFile(path)
		if err != nil {
			continue
		}
		var kept []MinuteRecord
		changed := false
		for _, r := range recs {
			if r.TS < syncCutoff {
				changed = true
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			if err := os.Remove(path); err == nil {
				removedFiles++
			}
		} else if changed {
			if err := writeAirbinAtomic(path, kept); err != nil {
				return acked, trimmed, removedFiles, err
			}
		}
	}

	return acked, trimmed, removedFiles, nil
}

// RawStats returns approximate total raw records stored and exact count of unsynced raw records.
func (s *Store) RawStats() (totalApprox int, unsynced int) {
	s.diskMu.Lock()
	entries, err := os.ReadDir(s.dataDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".rawbin") {
				continue
			}
			path := filepath.Join(s.dataDir, e.Name())
			if info, err := e.Info(); err == nil && info.Size() >= RawHeaderSize {
				totalApprox += int((info.Size() - RawHeaderSize) / RawRecordSize)
			}
			if recs, err := readRawbinFile(path); err == nil {
				for _, r := range recs {
					if r.IsUnsynced() {
						unsynced++
					}
				}
			}
		}
	}
	s.diskMu.Unlock()

	s.mu.RLock()
	totalApprox += len(s.pendingRawFlush)
	for _, r := range s.pendingRawFlush {
		if r.IsUnsynced() {
			unsynced++
		}
	}
	s.mu.RUnlock()
	return totalApprox, unsynced
}

// EncodeStream serializes MinuteRecords into a portable AM01 LittleEndian binary stream.
func EncodeStream(recs []MinuteRecord) []byte {
	buf := make([]byte, HeaderSize+len(recs)*RecordSize)
	copy(buf[0:4], FileMagic)
	binary.LittleEndian.PutUint16(buf[4:6], FileVersion)
	binary.LittleEndian.PutUint16(buf[6:8], RecordSize)
	for i, r := range recs {
		enc := r.MarshalBinary()
		copy(buf[HeaderSize+i*RecordSize:], enc[:])
	}
	return buf
}

// DecodeStream parses a portable AM01 LittleEndian binary stream into MinuteRecords.
func DecodeStream(data []byte) ([]MinuteRecord, error) {
	if len(data) < HeaderSize {
		return nil, fmt.Errorf("stream too short (%d bytes)", len(data))
	}
	if string(data[0:4]) != FileMagic {
		return nil, fmt.Errorf("invalid stream magic %q", string(data[0:4]))
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	if ver != FileVersion {
		return nil, fmt.Errorf("unsupported stream version %d", ver)
	}
	recSize := int(binary.LittleEndian.Uint16(data[6:8]))
	if recSize != RecordSize {
		return nil, fmt.Errorf("unsupported record size %d", recSize)
	}
	payload := data[HeaderSize:]
	if len(payload)%RecordSize != 0 {
		return nil, fmt.Errorf("unaligned stream payload %d bytes", len(payload))
	}
	n := len(payload) / RecordSize
	out := make([]MinuteRecord, 0, n)
	for i := 0; i < n; i++ {
		off := i * RecordSize
		out = append(out, UnmarshalMinuteRecord(payload[off:off+RecordSize]))
	}
	return out, nil
}

// ExportRecords returns all finalized minute records (disk + pendingFlush, excluding active curMinute)
// with TS > afterTS, deduplicated and sorted ascending.
func (s *Store) ExportRecords(afterTS int64) ([]MinuteRecord, error) {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	files, err := s.matchingFiles(afterTS+1, 0)
	if err != nil {
		return nil, err
	}

	byTS := make(map[int64]MinuteRecord)
	for _, path := range files {
		recs, err := readAirbinFile(path)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if r.TS > afterTS {
				byTS[r.TS] = r
			}
		}
	}

	s.mu.RLock()
	for _, r := range s.pendingFlush {
		if r.TS > afterTS {
			byTS[r.TS] = r
		}
	}
	s.mu.RUnlock()

	if len(byTS) == 0 {
		return nil, nil
	}
	out := make([]MinuteRecord, 0, len(byTS))
	for _, r := range byTS {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// ImportRecords merges incoming MinuteRecords into monthly .airbin files, deduplicates by TS,
// atomically writes and fsyncs each touched file, and returns (accepted, maxTS, nil).
func (s *Store) ImportRecords(recs []MinuteRecord) (accepted int, maxTS int64, err error) {
	if len(recs) == 0 {
		return 0, 0, nil
	}
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	return s.importRecordsLocked(recs)
}

func (s *Store) importRecordsLocked(recs []MinuteRecord) (accepted int, maxTS int64, err error) {
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return 0, 0, err
	}

	byMonth := make(map[string][]MinuteRecord)
	for _, r := range recs {
		if r.TS > maxTS {
			maxTS = r.TS
		}
		ym := time.Unix(r.TS, 0).In(s.loc).Format("2006-01")
		byMonth[ym] = append(byMonth[ym], r)
	}

	for ym, incoming := range byMonth {
		path := filepath.Join(s.dataDir, ym+".airbin")
		byTS := make(map[int64]MinuteRecord)

		if existing, err := readAirbinFile(path); err == nil {
			for _, r := range existing {
				byTS[r.TS] = r
			}
		} else if !os.IsNotExist(err) {
			return 0, 0, err
		}

		for _, r := range incoming {
			if prev, ok := byTS[r.TS]; ok {
				if r.Samples >= prev.Samples {
					byTS[r.TS] = r
				}
			} else {
				byTS[r.TS] = r
			}
		}

		merged := make([]MinuteRecord, 0, len(byTS))
		for _, r := range byTS {
			merged = append(merged, r)
		}
		sort.Slice(merged, func(i, j int) bool { return merged[i].TS < merged[j].TS })

		if err := writeAirbinAtomic(path, merged); err != nil {
			return 0, 0, err
		}
	}

	return len(recs), maxTS, nil
}

// PurgeUpTo removes finalized records with TS <= upToTS from pendingFlush and monthly .airbin files.
// Any .airbin file whose records are completely purged is deleted from disk.
func (s *Store) PurgeUpTo(upToTS int64) (removedRecords int, removedFiles int, err error) {
	if upToTS <= 0 {
		return 0, 0, nil
	}

	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	s.mu.Lock()
	if len(s.pendingFlush) > 0 {
		keptPending := s.pendingFlush[:0]
		for _, r := range s.pendingFlush {
			if r.TS <= upToTS {
				removedRecords++
			} else {
				keptPending = append(keptPending, r)
			}
		}
		s.pendingFlush = keptPending
	}
	if len(s.pendingRawFlush) > 0 {
		keptRaw := s.pendingRawFlush[:0]
		for _, r := range s.pendingRawFlush {
			if (r.TS/60)*60 <= upToTS {
				// Also purge matching raw records.
			} else {
				keptRaw = append(keptRaw, r)
			}
		}
		s.pendingRawFlush = keptRaw
	}
	s.mu.Unlock()

	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return removedRecords, 0, nil
		}
		return removedRecords, 0, err
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		path := filepath.Join(s.dataDir, name)
		if strings.HasSuffix(name, ".airbin") {
			recs, err := readAirbinFile(path)
			if err != nil {
				continue
			}
			var kept []MinuteRecord
			hadPurge := false
			for _, r := range recs {
				if r.TS <= upToTS {
					hadPurge = true
					removedRecords++
				} else {
					kept = append(kept, r)
				}
			}
			if !hadPurge && len(recs) > 0 {
				continue
			}
			if len(kept) == 0 {
				if err := os.Remove(path); err == nil {
					removedFiles++
				}
			} else if hadPurge {
				if err := writeAirbinAtomic(path, kept); err != nil {
					return removedRecords, removedFiles, err
				}
			}
		} else if strings.HasSuffix(name, ".rawbin") {
			recs, err := readRawbinFile(path)
			if err != nil {
				continue
			}
			var kept []RawRecord
			hadPurge := false
			for _, r := range recs {
				if (r.TS/60)*60 <= upToTS {
					hadPurge = true
				} else {
					kept = append(kept, r)
				}
			}
			if !hadPurge && len(recs) > 0 {
				continue
			}
			if len(kept) == 0 {
				_ = os.Remove(path)
			} else if hadPurge {
				if err := writeRawbinAtomic(path, kept); err != nil {
					return removedRecords, removedFiles, err
				}
			}
		}
	}

	return removedRecords, removedFiles, nil
}

// DiskUsage returns the total size in bytes and file count of *.airbin and *.rawbin files in dataDir.
func (s *Store) DiskUsage() (totalBytes int64, fileCount int) {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".airbin") && !strings.HasSuffix(name, ".rawbin") {
			continue
		}
		if info, err := e.Info(); err == nil {
			totalBytes += info.Size()
			fileCount++
		}
	}
	return totalBytes, fileCount
}

func (s *Store) writeBatch(batch []MinuteRecord) error {
	byMonth := make(map[string][]MinuteRecord)
	for _, r := range batch {
		ym := time.Unix(r.TS, 0).In(s.loc).Format("2006-01")
		byMonth[ym] = append(byMonth[ym], r)
	}
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	for ym, recs := range byMonth {
		path := filepath.Join(s.dataDir, ym+".airbin")
		if err := appendAirbinFile(path, recs); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) writeRawBatch(batch []RawRecord) error {
	byDay := make(map[string][]RawRecord)
	for _, r := range batch {
		ymd := time.Unix(r.TS, 0).In(s.loc).Format("2006-01-02")
		byDay[ymd] = append(byDay[ymd], r)
	}
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	for ymd, recs := range byDay {
		path := filepath.Join(s.dataDir, ymd+".rawbin")
		if err := appendRawbinFile(path, recs); err != nil {
			return err
		}
	}
	return nil
}

func writeAirbinAtomic(path string, recs []MinuteRecord) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	buf := EncodeStream(recs)
	if _, err := f.Write(buf); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func appendAirbinFile(path string, recs []MinuteRecord) error {
	_, err := os.Stat(path)
	isNew := os.IsNotExist(err)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	if isNew {
		var hdr [HeaderSize]byte
		copy(hdr[0:4], FileMagic)
		binary.LittleEndian.PutUint16(hdr[4:6], FileVersion)
		binary.LittleEndian.PutUint16(hdr[6:8], RecordSize)
		if _, err := f.Write(hdr[:]); err != nil {
			return err
		}
	} else {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			var hdr [HeaderSize]byte
			copy(hdr[0:4], FileMagic)
			binary.LittleEndian.PutUint16(hdr[4:6], FileVersion)
			binary.LittleEndian.PutUint16(hdr[6:8], RecordSize)
			if _, err := f.Write(hdr[:]); err != nil {
				return err
			}
		} else if info.Size() >= HeaderSize {
			var hdr [HeaderSize]byte
			if _, err := f.ReadAt(hdr[:], 0); err != nil {
				return err
			}
			if string(hdr[0:4]) != FileMagic || binary.LittleEndian.Uint16(hdr[6:8]) != RecordSize {
				return fmt.Errorf("corrupt airbin header in %s", path)
			}
		}
	}

	buf := make([]byte, 0, len(recs)*RecordSize)
	for _, r := range recs {
		enc := r.MarshalBinary()
		buf = append(buf, enc[:]...)
	}
	if _, err := f.Write(buf); err != nil {
		return err
	}
	return f.Sync()
}

// QueryLive returns L0 high-res samples within [from, to] in ascending chronological order.
func (s *Store) QueryLive(from, to int64) []LiveSample {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.ringCount == 0 {
		return nil
	}
	out := make([]LiveSample, 0, s.ringCount)
	start := (s.ringHead - s.ringCount + l0RingCapacity) % l0RingCapacity
	for i := 0; i < s.ringCount; i++ {
		idx := (start + i) % l0RingCapacity
		item := s.ring[idx]
		if (from == 0 || item.TS >= from) && (to == 0 || item.TS <= to) {
			out = append(out, item)
		}
	}
	return out
}

// QueryMinutes reads matching records from disk files, pending buffer, and live minute,
// returning them deduplicated by TS and sorted ascending.
func (s *Store) QueryMinutes(from, to int64) ([]MinuteRecord, error) {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	files, err := s.matchingFiles(from, to)
	if err != nil {
		return nil, err
	}

	byTS := make(map[int64]MinuteRecord)
	for _, path := range files {
		recs, err := readAirbinFile(path)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if (from == 0 || r.TS >= from) && (to == 0 || r.TS <= to) {
				byTS[r.TS] = r
			}
		}
	}

	s.mu.RLock()
	for _, r := range s.pendingFlush {
		if (from == 0 || r.TS >= from) && (to == 0 || r.TS <= to) {
			byTS[r.TS] = r
		}
	}
	if s.curMinute != nil && s.curMinute.samples > 0 {
		r := s.curMinute.toRecord()
		if (from == 0 || r.TS >= from) && (to == 0 || r.TS <= to) {
			byTS[r.TS] = r
		}
	}
	s.mu.RUnlock()

	if len(byTS) == 0 {
		return nil, nil
	}
	out := make([]MinuteRecord, 0, len(byTS))
	for _, r := range byTS {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

func (s *Store) matchingFiles(from, to int64) ([]string, error) {
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".airbin") {
			continue
		}
		ymStr := strings.TrimSuffix(e.Name(), ".airbin")
		t, err := time.ParseInLocation("2006-01", ymStr, s.loc)
		if err != nil {
			continue
		}
		monthStart := t.Unix()
		monthEnd := t.AddDate(0, 1, 0).Unix() - 1
		if to != 0 && monthStart > to {
			continue
		}
		if from != 0 && monthEnd < from {
			continue
		}
		out = append(out, filepath.Join(s.dataDir, e.Name()))
	}
	sort.Strings(out)
	return out, nil
}

func (s *Store) matchingRawFiles(from, to int64) ([]string, error) {
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".rawbin") {
			continue
		}
		ymdStr := strings.TrimSuffix(e.Name(), ".rawbin")
		t, err := time.ParseInLocation("2006-01-02", ymdStr, s.loc)
		if err != nil {
			continue
		}
		dayStart := t.Unix()
		dayEnd := t.AddDate(0, 0, 1).Unix() - 1
		if to != 0 && dayStart > to {
			continue
		}
		if from != 0 && dayEnd < from {
			continue
		}
		out = append(out, filepath.Join(s.dataDir, e.Name()))
	}
	sort.Strings(out)
	return out, nil
}

func readAirbinFile(path string) ([]MinuteRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < HeaderSize {
		return nil, nil
	}
	if string(data[0:4]) != FileMagic {
		return nil, fmt.Errorf("invalid magic in %s", path)
	}
	recSize := int(binary.LittleEndian.Uint16(data[6:8]))
	if recSize != RecordSize {
		return nil, fmt.Errorf("unsupported record size %d in %s", recSize, path)
	}
	payload := data[HeaderSize:]
	n := len(payload) / RecordSize
	if n == 0 {
		return nil, nil
	}
	out := make([]MinuteRecord, 0, n)
	for i := 0; i < n; i++ {
		off := i * RecordSize
		out = append(out, UnmarshalMinuteRecord(payload[off:off+RecordSize]))
	}
	return out, nil
}

// EarliestTimestamp returns the earliest stored minute timestamp, or 0 if empty.
func (s *Store) EarliestTimestamp() int64 {
	s.diskMu.Lock()
	entries, err := os.ReadDir(s.dataDir)
	if err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".airbin") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			f, err := os.Open(filepath.Join(s.dataDir, name))
			if err != nil {
				continue
			}
			var hdr [HeaderSize]byte
			_, err1 := io.ReadFull(f, hdr[:])
			var rec [RecordSize]byte
			_, err2 := io.ReadFull(f, rec[:])
			f.Close()
			if err1 == nil && err2 == nil && string(hdr[0:4]) == FileMagic {
				r := UnmarshalMinuteRecord(rec[:])
				if r.TS > 0 {
					s.diskMu.Unlock()
					return r.TS
				}
			}
		}
	}
	s.diskMu.Unlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingFlush) > 0 {
		return s.pendingFlush[0].TS
	}
	if s.curMinute != nil && s.curMinute.samples > 0 {
		return s.curMinute.ts
	}
	return 0
}

// PruneOldFiles removes monthly .airbin and daily .rawbin files older than retentionDays.
// Runs at most once per calendar day unless force is true.
func (s *Store) PruneOldFiles(retentionDays int, force bool) error {
	if retentionDays <= 0 {
		return nil
	}
	now := time.Now().In(s.loc)
	today := now.Format("2006-01-02")

	s.diskMu.Lock()
	defer s.diskMu.Unlock()

	s.mu.Lock()
	if !force && s.lastPruneDay == today {
		s.mu.Unlock()
		return nil
	}
	s.lastPruneDay = today
	s.mu.Unlock()

	cutoff := now.AddDate(0, 0, -retentionDays).Unix()
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".airbin") {
			ymStr := strings.TrimSuffix(name, ".airbin")
			t, err := time.ParseInLocation("2006-01", ymStr, s.loc)
			if err != nil {
				continue
			}
			monthEnd := t.AddDate(0, 1, 0).Unix() - 1
			if monthEnd < cutoff {
				_ = os.Remove(filepath.Join(s.dataDir, name))
			}
		} else if strings.HasSuffix(name, ".rawbin") {
			ymdStr := strings.TrimSuffix(name, ".rawbin")
			t, err := time.ParseInLocation("2006-01-02", ymdStr, s.loc)
			if err != nil {
				continue
			}
			dayEnd := t.AddDate(0, 0, 1).Unix() - 1
			if dayEnd < cutoff {
				_ = os.Remove(filepath.Join(s.dataDir, name))
			}
		}
	}
	return nil
}

// Downsample aggregates MinuteRecords into at most maxPoints uniform time buckets,
// computing weighted averages and true min/max across each bucket.
func Downsample(records []MinuteRecord, maxPoints int) []MinuteRecord {
	if len(records) <= maxPoints || maxPoints <= 0 {
		return records
	}
	start := records[0].TS
	end := records[len(records)-1].TS
	span := end - start
	if span <= 0 {
		return records[:1]
	}
	bucketSec := (span + int64(maxPoints) - 1) / int64(maxPoints)
	if bucketSec < 60 {
		bucketSec = 60
	}

	type bucketAcc struct {
		ts         int64
		samplesSum int
		rssiSum    int
		rssiCnt    int
		flags      uint8
		temp       bucketMetric
		hum        bucketMetric
		pm25       bucketMetric
		pm10       bucketMetric
		co2        bucketMetric
		tvoc       bucketMetric
		hcho       bucketMetric
	}

	buckets := make([]*bucketAcc, 0, maxPoints)
	var cur *bucketAcc
	var curIdx int64 = -1

	for _, r := range records {
		idx := (r.TS - start) / bucketSec
		if cur == nil || idx != curIdx {
			curIdx = idx
			cur = &bucketAcc{ts: start + idx*bucketSec}
			buckets = append(buckets, cur)
		}
		w := int(r.Samples)
		if w == 0 {
			w = 1
		}
		cur.samplesSum += w
		cur.flags |= r.Flags
		if r.HasMetric(FlagRSSI) {
			cur.rssiSum += int(r.RSSI) * w
			cur.rssiCnt += w
		}
		cur.temp.merge(r.Temp, w)
		cur.hum.merge(r.Hum, w)
		cur.pm25.merge(r.PM25, w)
		cur.pm10.merge(r.PM10, w)
		cur.co2.merge(r.CO2, w)
		cur.tvoc.merge(r.TVOC, w)
		cur.hcho.merge(r.HCHO, w)
	}

	out := make([]MinuteRecord, 0, len(buckets))
	for _, b := range buckets {
		cnt := b.samplesSum
		if cnt > 255 {
			cnt = 255
		}
		var rssi int8
		if b.rssiCnt > 0 {
			avg := b.rssiSum / b.rssiCnt
			if avg < -128 {
				avg = -128
			} else if avg > 127 {
				avg = 127
			}
			rssi = int8(avg)
		}
		out = append(out, MinuteRecord{
			TS:      b.ts,
			Samples: uint8(cnt),
			RSSI:    rssi,
			Flags:   b.flags,
			Temp:    b.temp.stat(),
			Hum:     b.hum.stat(),
			PM25:    b.pm25.stat(),
			PM10:    b.pm10.stat(),
			CO2:     b.co2.stat(),
			TVOC:    b.tvoc.stat(),
			HCHO:    b.hcho.stat(),
		})
	}
	return out
}

type bucketMetric struct {
	weightedSum float64
	weight      int
	min         float64
	max         float64
	valid       bool
}

func (bm *bucketMetric) merge(m MetricStat, w int) {
	if !m.Valid {
		return
	}
	if !bm.valid {
		bm.min = m.Min
		bm.max = m.Max
		bm.valid = true
	} else {
		if m.Min < bm.min {
			bm.min = m.Min
		}
		if m.Max > bm.max {
			bm.max = m.Max
		}
	}
	bm.weightedSum += m.Avg * float64(w)
	bm.weight += w
}

func (bm bucketMetric) stat() MetricStat {
	if !bm.valid || bm.weight == 0 {
		return MetricStat{}
	}
	return MetricStat{
		Avg:   bm.weightedSum / float64(bm.weight),
		Min:   bm.min,
		Max:   bm.max,
		Valid: true,
	}
}

func snapshotToLive(s *device.DeviceSnapshot) LiveSample {
	ls := LiveSample{TS: s.Timestamp}
	if s.Temperature.Valid {
		v := s.Temperature.Value
		ls.Temp = &v
	}
	if s.Humidity.Valid {
		v := s.Humidity.Value
		ls.Hum = &v
	}
	if s.PM25.Valid {
		v := s.PM25.Value
		ls.PM25 = &v
	}
	if s.PM10.Valid {
		v := s.PM10.Value
		ls.PM10 = &v
	}
	if s.CO2.Valid {
		v := s.CO2.Value
		ls.CO2 = &v
	}
	if s.TVOC.Valid {
		v := s.TVOC.Value
		ls.TVOC = &v
	}
	if s.HCHO.Valid {
		v := s.HCHO.Value
		ls.HCHO = &v
	}
	if s.RSSIValid {
		v := s.RSSI
		ls.RSSI = &v
	}
	return ls
}
