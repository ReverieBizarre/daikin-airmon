package storage

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"

	"airmon/internal/device"
)

const (
	RawFileMagic    = "AM02"
	RawFileVersion  = uint16(1)
	RawHeaderSize   = 8
	RawRecordSize   = 24
	RawMetaUnsynced = uint8(1 << 0)
)

// RawRecord stores a single high-resolution (5s) sample in 24 LittleEndian bytes.
type RawRecord struct {
	TS    int64
	Flags uint8
	RSSI  int8
	Meta  uint8
	Temp  float64
	Hum   float64
	PM25  float64
	PM10  float64
	CO2   float64
	TVOC  float64
	HCHO  float64
}

// HasMetric returns whether the given flag bit is set.
func (r RawRecord) HasMetric(flag uint8) bool {
	return (r.Flags & flag) != 0
}

// IsUnsynced returns whether this raw record was collected offline and still needs Hub fsync.
func (r RawRecord) IsUnsynced() bool {
	return (r.Meta & RawMetaUnsynced) != 0
}

// SnapshotToRaw converts a DeviceSnapshot into a compact RawRecord.
func SnapshotToRaw(s *device.DeviceSnapshot, unsynced bool) RawRecord {
	var r RawRecord
	r.TS = s.Timestamp
	if unsynced {
		r.Meta |= RawMetaUnsynced
	}
	if s.RSSIValid {
		r.Flags |= FlagRSSI
		rssi := s.RSSI
		if rssi < -128 {
			rssi = -128
		} else if rssi > 127 {
			rssi = 127
		}
		r.RSSI = int8(rssi)
	}
	if s.Temperature.Valid {
		r.Flags |= FlagTemp
		r.Temp = s.Temperature.Value
	}
	if s.Humidity.Valid {
		r.Flags |= FlagHum
		r.Hum = s.Humidity.Value
	}
	if s.PM25.Valid {
		r.Flags |= FlagPM25
		r.PM25 = s.PM25.Value
	}
	if s.PM10.Valid {
		r.Flags |= FlagPM10
		r.PM10 = s.PM10.Value
	}
	if s.CO2.Valid {
		r.Flags |= FlagCO2
		r.CO2 = s.CO2.Value
	}
	if s.TVOC.Valid {
		r.Flags |= FlagTVOC
		r.TVOC = s.TVOC.Value
	}
	if s.HCHO.Valid {
		r.Flags |= FlagHCHO
		r.HCHO = s.HCHO.Value
	}
	return r
}

// MarshalBinary encodes RawRecord into 24 LittleEndian bytes.
// Layout:
//   [0..4)   ts (uint32)
//   [4]      flags (uint8)
//   [5]      rssi (int8)
//   [6]      meta (uint8)
//   [7]      reserved (uint8)
//   [8..10)  temp (int16 * 100)
//   [10..12) hum  (uint16 * 100)
//   [12..14) pm25 (uint16 * 10)
//   [14..16) pm10 (uint16 * 10)
//   [16..18) co2  (uint16)
//   [18..20) tvoc (uint16)
//   [20..22) hcho (uint16 * 1000)
//   [22..24) reserved2 (uint16)
func (r RawRecord) MarshalBinary() [RawRecordSize]byte {
	var b [RawRecordSize]byte
	binary.LittleEndian.PutUint32(b[0:4], uint32(r.TS))
	b[4] = r.Flags
	b[5] = byte(r.RSSI)
	b[6] = r.Meta
	b[7] = 0

	if r.HasMetric(FlagTemp) {
		binary.LittleEndian.PutUint16(b[8:10], uint16(clampInt16(r.Temp*100)))
	}
	if r.HasMetric(FlagHum) {
		binary.LittleEndian.PutUint16(b[10:12], clampUint16(r.Hum*100))
	}
	if r.HasMetric(FlagPM25) {
		binary.LittleEndian.PutUint16(b[12:14], clampUint16(r.PM25*10))
	}
	if r.HasMetric(FlagPM10) {
		binary.LittleEndian.PutUint16(b[14:16], clampUint16(r.PM10*10))
	}
	if r.HasMetric(FlagCO2) {
		binary.LittleEndian.PutUint16(b[16:18], clampUint16(r.CO2))
	}
	if r.HasMetric(FlagTVOC) {
		binary.LittleEndian.PutUint16(b[18:20], clampUint16(r.TVOC))
	}
	if r.HasMetric(FlagHCHO) {
		binary.LittleEndian.PutUint16(b[20:22], clampUint16(r.HCHO*1000))
	}
	binary.LittleEndian.PutUint16(b[22:24], 0)
	return b
}

// UnmarshalRawRecord decodes a 24-byte LittleEndian slice into a RawRecord.
func UnmarshalRawRecord(b []byte) RawRecord {
	flags := b[4]
	r := RawRecord{
		TS:    int64(binary.LittleEndian.Uint32(b[0:4])),
		Flags: flags,
		RSSI:  int8(b[5]),
		Meta:  b[6],
	}
	if (flags & FlagTemp) != 0 {
		r.Temp = float64(int16(binary.LittleEndian.Uint16(b[8:10]))) / 100.0
	}
	if (flags & FlagHum) != 0 {
		r.Hum = float64(binary.LittleEndian.Uint16(b[10:12])) / 100.0
	}
	if (flags & FlagPM25) != 0 {
		r.PM25 = float64(binary.LittleEndian.Uint16(b[12:14])) / 10.0
	}
	if (flags & FlagPM10) != 0 {
		r.PM10 = float64(binary.LittleEndian.Uint16(b[14:16])) / 10.0
	}
	if (flags & FlagCO2) != 0 {
		r.CO2 = float64(binary.LittleEndian.Uint16(b[16:18]))
	}
	if (flags & FlagTVOC) != 0 {
		r.TVOC = float64(binary.LittleEndian.Uint16(b[18:20]))
	}
	if (flags & FlagHCHO) != 0 {
		r.HCHO = float64(binary.LittleEndian.Uint16(b[20:22])) / 1000.0
	}
	return r
}

// EncodeRawStream serializes RawRecords into a portable AM02 LittleEndian stream.
func EncodeRawStream(recs []RawRecord) []byte {
	buf := make([]byte, RawHeaderSize+len(recs)*RawRecordSize)
	copy(buf[0:4], RawFileMagic)
	binary.LittleEndian.PutUint16(buf[4:6], RawFileVersion)
	binary.LittleEndian.PutUint16(buf[6:8], RawRecordSize)
	for i, r := range recs {
		enc := r.MarshalBinary()
		copy(buf[RawHeaderSize+i*RawRecordSize:], enc[:])
	}
	return buf
}

// DecodeRawStream parses a portable AM02 LittleEndian stream into RawRecords.
func DecodeRawStream(data []byte) ([]RawRecord, error) {
	if len(data) < RawHeaderSize {
		return nil, fmt.Errorf("raw stream too short (%d bytes)", len(data))
	}
	if string(data[0:4]) != RawFileMagic {
		return nil, fmt.Errorf("invalid raw stream magic %q", string(data[0:4]))
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	if ver != RawFileVersion {
		return nil, fmt.Errorf("unsupported raw stream version %d", ver)
	}
	recSize := int(binary.LittleEndian.Uint16(data[6:8]))
	if recSize != RawRecordSize {
		return nil, fmt.Errorf("unsupported raw record size %d", recSize)
	}
	payload := data[RawHeaderSize:]
	if len(payload)%RawRecordSize != 0 {
		return nil, fmt.Errorf("unaligned raw stream payload %d bytes", len(payload))
	}
	n := len(payload) / RawRecordSize
	out := make([]RawRecord, 0, n)
	for i := 0; i < n; i++ {
		off := i * RawRecordSize
		out = append(out, UnmarshalRawRecord(payload[off:off+RawRecordSize]))
	}
	return out, nil
}

// RawToSnapshot reconstructs a DeviceSnapshot from a RawRecord (used by Edge when mirroring Hub heartbeats).
func RawToSnapshot(r RawRecord, base *device.DeviceSnapshot) *device.DeviceSnapshot {
	snap := &device.DeviceSnapshot{
		Timestamp: r.TS,
	}
	if base != nil {
		snap.DeviceID = base.DeviceID
		snap.HardwareModel = base.HardwareModel
		snap.PMSensor = base.PMSensor
		snap.Version = base.Version
		snap.SSID = base.SSID
		snap.IP = base.IP
		snap.FormaldehydePresent = base.FormaldehydePresent
		snap.CO2WarmupSecondsRemaining = base.CO2WarmupSecondsRemaining
	}
	if r.HasMetric(FlagRSSI) {
		snap.RSSI = int(r.RSSI)
		snap.RSSIValid = true
	}
	if r.HasMetric(FlagTemp) {
		snap.Temperature = device.MetricValue{Value: r.Temp, Valid: true}
	}
	if r.HasMetric(FlagHum) {
		snap.Humidity = device.MetricValue{Value: r.Hum, Valid: true}
	}
	if r.HasMetric(FlagPM25) {
		snap.PM25 = device.MetricValue{Value: r.PM25, Valid: true}
	}
	if r.HasMetric(FlagPM10) {
		snap.PM10 = device.MetricValue{Value: r.PM10, Valid: true}
	}
	if r.HasMetric(FlagCO2) {
		snap.CO2 = device.MetricValue{Value: r.CO2, Valid: true}
	}
	if r.HasMetric(FlagTVOC) {
		snap.TVOC = device.MetricValue{Value: r.TVOC, Valid: true}
	}
	if r.HasMetric(FlagHCHO) {
		snap.HCHO = device.MetricValue{Value: r.HCHO, Valid: true}
	}
	return snap
}

// AggregateRawToMinutes groups sorted or unsorted RawRecords into 1-minute MinuteRecords.
func AggregateRawToMinutes(recs []RawRecord) []MinuteRecord {
	if len(recs) == 0 {
		return nil
	}
	byMin := make(map[int64]*minuteAcc)
	for _, r := range recs {
		minTS := (r.TS / 60) * 60
		acc := byMin[minTS]
		if acc == nil {
			acc = &minuteAcc{ts: minTS}
			byMin[minTS] = acc
		}
		acc.addRaw(r)
	}
	out := make([]MinuteRecord, 0, len(byMin))
	for _, acc := range byMin {
		out = append(out, acc.toRecord())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

// DownsampleRaw aggregates sorted RawRecords into at most maxPoints MinuteRecord buckets.
func DownsampleRaw(recs []RawRecord, maxPoints int) []MinuteRecord {
	if len(recs) == 0 || maxPoints <= 0 {
		return nil
	}
	start := recs[0].TS
	end := recs[len(recs)-1].TS
	span := end - start
	if span <= 0 {
		return AggregateRawToMinutes(recs[:1])
	}
	bucketSec := (span + int64(maxPoints) - 1) / int64(maxPoints)
	if bucketSec < 5 {
		bucketSec = 5
	}

	var out []MinuteRecord
	var cur *minuteAcc
	var curIdx int64 = -1
	for _, r := range recs {
		idx := (r.TS - start) / bucketSec
		if cur == nil || idx != curIdx {
			if cur != nil {
				out = append(out, cur.toRecord())
			}
			curIdx = idx
			cur = &minuteAcc{ts: start + idx*bucketSec}
		}
		cur.addRaw(r)
	}
	if cur != nil {
		out = append(out, cur.toRecord())
	}
	return out
}

func (m *minuteAcc) addRaw(r RawRecord) {
	m.samples++
	if r.HasMetric(FlagRSSI) {
		m.rssiSum += int64(r.RSSI)
		m.rssiCnt++
	}
	if r.HasMetric(FlagTemp) {
		m.temp.add(r.Temp)
	}
	if r.HasMetric(FlagHum) {
		m.hum.add(r.Hum)
	}
	if r.HasMetric(FlagPM25) {
		m.pm25.add(r.PM25)
	}
	if r.HasMetric(FlagPM10) {
		m.pm10.add(r.PM10)
	}
	if r.HasMetric(FlagCO2) {
		m.co2.add(r.CO2)
	}
	if r.HasMetric(FlagTVOC) {
		m.tvoc.add(r.TVOC)
	}
	if r.HasMetric(FlagHCHO) {
		m.hcho.add(r.HCHO)
	}
}

func readRawbinFile(path string) ([]RawRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < RawHeaderSize {
		return nil, nil
	}
	return DecodeRawStream(data)
}

func writeRawbinAtomic(path string, recs []RawRecord) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	buf := EncodeRawStream(recs)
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

func appendRawbinFile(path string, recs []RawRecord) error {
	_, err := os.Stat(path)
	isNew := os.IsNotExist(err)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	if isNew {
		var hdr [RawHeaderSize]byte
		copy(hdr[0:4], RawFileMagic)
		binary.LittleEndian.PutUint16(hdr[4:6], RawFileVersion)
		binary.LittleEndian.PutUint16(hdr[6:8], RawRecordSize)
		if _, err := f.Write(hdr[:]); err != nil {
			return err
		}
	} else {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			var hdr [RawHeaderSize]byte
			copy(hdr[0:4], RawFileMagic)
			binary.LittleEndian.PutUint16(hdr[4:6], RawFileVersion)
			binary.LittleEndian.PutUint16(hdr[6:8], RawRecordSize)
			if _, err := f.Write(hdr[:]); err != nil {
				return err
			}
		} else if info.Size() >= RawHeaderSize {
			var hdr [RawHeaderSize]byte
			if _, err := f.ReadAt(hdr[:], 0); err != nil {
				return err
			}
			if string(hdr[0:4]) != RawFileMagic || binary.LittleEndian.Uint16(hdr[6:8]) != RawRecordSize {
				return fmt.Errorf("corrupt rawbin header in %s", path)
			}
		}
	}

	buf := make([]byte, 0, len(recs)*RawRecordSize)
	for _, r := range recs {
		enc := r.MarshalBinary()
		buf = append(buf, enc[:]...)
	}
	if _, err := f.Write(buf); err != nil {
		return err
	}
	return f.Sync()
}
