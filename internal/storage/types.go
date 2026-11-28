package storage

import (
	"encoding/binary"
	"math"
)

const (
	FileMagic   = "AM01"
	FileVersion = uint16(1)
	HeaderSize  = 8
	RecordSize  = 52
)

// Flag bitmask for valid metrics inside a MinuteRecord.
const (
	FlagTemp uint8 = 1 << 0
	FlagHum  uint8 = 1 << 1
	FlagPM25 uint8 = 1 << 2
	FlagPM10 uint8 = 1 << 3
	FlagCO2  uint8 = 1 << 4
	FlagTVOC uint8 = 1 << 5
	FlagHCHO uint8 = 1 << 6
	FlagRSSI uint8 = 1 << 7
)

// MetricStat holds aggregated avg/min/max for one metric over a bucket.
type MetricStat struct {
	Avg   float64 `json:"avg"`
	Min   float64 `json:"min"`
	Max   float64 `json:"max"`
	Valid bool    `json:"valid"`
}

// LiveSample represents a high-resolution (10s) reading stored in the L0 ring buffer.
type LiveSample struct {
	TS        int64    `json:"ts"`
	Temp      *float64 `json:"temp,omitempty"`
	Hum       *float64 `json:"hum,omitempty"`
	PM25      *float64 `json:"pm25,omitempty"`
	PM10      *float64 `json:"pm10,omitempty"`
	CO2       *float64 `json:"co2,omitempty"`
	TVOC      *float64 `json:"tvoc,omitempty"`
	HCHO      *float64 `json:"hcho,omitempty"`
	RSSI      *int     `json:"rssi,omitempty"`
}

// MinuteRecord represents an aggregated 1-minute data record (52 bytes on disk in LittleEndian).
type MinuteRecord struct {
	TS      int64      `json:"ts"`
	Samples uint8      `json:"samples"`
	RSSI    int8       `json:"rssi"`
	Flags   uint8      `json:"flags"`
	Temp    MetricStat `json:"temp"`
	Hum     MetricStat `json:"hum"`
	PM25    MetricStat `json:"pm25"`
	PM10    MetricStat `json:"pm10"`
	CO2     MetricStat `json:"co2"`
	TVOC    MetricStat `json:"tvoc"`
	HCHO    MetricStat `json:"hcho"`
}

// HasMetric returns whether the given flag bit is set.
func (r MinuteRecord) HasMetric(flag uint8) bool {
	return (r.Flags & flag) != 0
}

// MarshalBinary encodes MinuteRecord into exactly 52 LittleEndian bytes.
// Layout:
//   [0..4)   ts (uint32)
//   [4]      flags (uint8)
//   [5]      samples (uint8)
//   [6]      rssi (int8)
//   [7]      reserved (uint8)
//   [8..14)  temp avg/min/max (int16 * 100)
//   [14..20) hum  avg/min/max (uint16 * 100)
//   [20..26) pm25 avg/min/max (uint16 * 10)
//   [26..32) pm10 avg/min/max (uint16 * 10)
//   [32..38) co2  avg/min/max (uint16 * 1)
//   [38..44) tvoc avg/min/max (uint16 * 1)
//   [44..50) hcho avg/min/max (uint16 * 1000)
//   [50..52) reserved2 (uint16)
func (r MinuteRecord) MarshalBinary() [RecordSize]byte {
	var b [RecordSize]byte
	binary.LittleEndian.PutUint32(b[0:4], uint32(r.TS))
	b[4] = r.Flags
	b[5] = r.Samples
	b[6] = byte(r.RSSI)
	b[7] = 0

	putI16Triplet(b[8:14], r.Temp, 100)
	putU16Triplet(b[14:20], r.Hum, 100)
	putU16Triplet(b[20:26], r.PM25, 10)
	putU16Triplet(b[26:32], r.PM10, 10)
	putU16Triplet(b[32:38], r.CO2, 1)
	putU16Triplet(b[38:44], r.TVOC, 1)
	putU16Triplet(b[44:50], r.HCHO, 1000)
	binary.LittleEndian.PutUint16(b[50:52], 0)
	return b
}

// UnmarshalMinuteRecord decodes a 52-byte LittleEndian slice into a MinuteRecord.
func UnmarshalMinuteRecord(b []byte) MinuteRecord {
	flags := b[4]
	return MinuteRecord{
		TS:      int64(binary.LittleEndian.Uint32(b[0:4])),
		Flags:   flags,
		Samples: b[5],
		RSSI:    int8(b[6]),
		Temp:    getI16Triplet(b[8:14], 100, (flags&FlagTemp) != 0),
		Hum:     getU16Triplet(b[14:20], 100, (flags&FlagHum) != 0),
		PM25:    getU16Triplet(b[20:26], 10, (flags&FlagPM25) != 0),
		PM10:    getU16Triplet(b[26:32], 10, (flags&FlagPM10) != 0),
		CO2:     getU16Triplet(b[32:38], 1, (flags&FlagCO2) != 0),
		TVOC:    getU16Triplet(b[38:44], 1, (flags&FlagTVOC) != 0),
		HCHO:    getU16Triplet(b[44:50], 1000, (flags&FlagHCHO) != 0),
	}
}

func putI16Triplet(dst []byte, m MetricStat, scale float64) {
	if !m.Valid {
		return
	}
	binary.LittleEndian.PutUint16(dst[0:2], uint16(clampInt16(m.Avg*scale)))
	binary.LittleEndian.PutUint16(dst[2:4], uint16(clampInt16(m.Min*scale)))
	binary.LittleEndian.PutUint16(dst[4:6], uint16(clampInt16(m.Max*scale)))
}

func putU16Triplet(dst []byte, m MetricStat, scale float64) {
	if !m.Valid {
		return
	}
	binary.LittleEndian.PutUint16(dst[0:2], clampUint16(m.Avg*scale))
	binary.LittleEndian.PutUint16(dst[2:4], clampUint16(m.Min*scale))
	binary.LittleEndian.PutUint16(dst[4:6], clampUint16(m.Max*scale))
}

func getI16Triplet(src []byte, scale float64, valid bool) MetricStat {
	if !valid {
		return MetricStat{}
	}
	return MetricStat{
		Avg:   float64(int16(binary.LittleEndian.Uint16(src[0:2]))) / scale,
		Min:   float64(int16(binary.LittleEndian.Uint16(src[2:4]))) / scale,
		Max:   float64(int16(binary.LittleEndian.Uint16(src[4:6]))) / scale,
		Valid: true,
	}
}

func getU16Triplet(src []byte, scale float64, valid bool) MetricStat {
	if !valid {
		return MetricStat{}
	}
	return MetricStat{
		Avg:   float64(binary.LittleEndian.Uint16(src[0:2])) / scale,
		Min:   float64(binary.LittleEndian.Uint16(src[2:4])) / scale,
		Max:   float64(binary.LittleEndian.Uint16(src[4:6])) / scale,
		Valid: true,
	}
}

func clampInt16(v float64) int16 {
	r := math.Round(v)
	if r < math.MinInt16 {
		return math.MinInt16
	}
	if r > math.MaxInt16 {
		return math.MaxInt16
	}
	return int16(r)
}

func clampUint16(v float64) uint16 {
	r := math.Round(v)
	if r < 0 {
		return 0
	}
	if r > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(r)
}
