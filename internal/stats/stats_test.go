package stats

import (
	"math"
	"testing"
	"time"

	"airmon/internal/config"
	"airmon/internal/storage"
)

func fptr(v float64) *float64 { return &v }

func TestDewPointAndComfort(t *testing.T) {
	dp := DewPoint(25, 50)
	if math.Abs(dp-13.86) > 0.3 {
		t.Fatalf("unexpected dew point at 25C/50%%: %.2f", dp)
	}

	th := config.DefaultConfig().Thresholds
	ev := EvaluateComfort(fptr(22), fptr(50), fptr(8), fptr(12), fptr(450), fptr(10), nil, th)
	if ev.ThermalLabel != "温湿舒适" || ev.IAQGrade != "优" || ev.StatusColor != "green" {
		t.Fatalf("unexpected good comfort eval: %+v", ev)
	}

	ev2 := EvaluateComfort(fptr(18.3), fptr(27.2), fptr(8), fptr(12), fptr(1350), fptr(10), nil, th)
	if ev2.ThermalLabel != "偏干" || ev2.StatusColor != "red" {
		t.Fatalf("unexpected dry+high co2 eval: %+v", ev2)
	}
}

func TestComputeIntervalStatsAndHourly(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	th := config.DefaultConfig().Thresholds

	// Build 15 minutes across hours 07:00 and 14:00
	h07 := time.Date(2026, 11, 28, 7, 0, 0, 0, loc).Unix()
	h14 := time.Date(2026, 11, 28, 14, 0, 0, 0, loc).Unix()

	var recs []storage.MinuteRecord
	// 5 minutes at 07:00: first 3 exceed CO2 (1100, 1200, 1300), then 2 normal (600, 650)
	for i := 0; i < 5; i++ {
		co2 := 600.0
		if i < 3 {
			co2 = float64(1100 + i*100)
		}
		recs = append(recs, storage.MinuteRecord{
			TS:    h07 + int64(i*60),
			Flags: storage.FlagTemp | storage.FlagHum | storage.FlagCO2 | storage.FlagPM25,
			Temp:  storage.MetricStat{Avg: 21, Min: 20.5, Max: 21.5, Valid: true},
			Hum:   storage.MetricStat{Avg: 45, Min: 44, Max: 46, Valid: true},
			CO2:   storage.MetricStat{Avg: co2, Min: co2 - 10, Max: co2 + 20, Valid: true},
			PM25:  storage.MetricStat{Avg: 12, Min: 10, Max: 14, Valid: true},
		})
	}
	// 2 minutes at 14:00: another CO2 exceedance episode (1150, 1250)
	for i := 0; i < 2; i++ {
		co2 := float64(1150 + i*100)
		recs = append(recs, storage.MinuteRecord{
			TS:    h14 + int64(i*60),
			Flags: storage.FlagTemp | storage.FlagHum | storage.FlagCO2 | storage.FlagPM25,
			Temp:  storage.MetricStat{Avg: 23, Min: 22.5, Max: 23.5, Valid: true},
			Hum:   storage.MetricStat{Avg: 35, Min: 34, Max: 36, Valid: true},
			CO2:   storage.MetricStat{Avg: co2, Min: co2 - 5, Max: co2 + 15, Valid: true},
			PM25:  storage.MetricStat{Avg: 40, Min: 38, Max: 42, Valid: true},
		})
	}

	st := Compute(recs, th, loc)
	co2 := st.Metrics["co2"]
	if co2.ValidMinutes != 7 || co2.ExceedMinutes != 5 || co2.Episodes != 2 || co2.LongestEpisodeMin != 3 {
		t.Fatalf("unexpected CO2 summary: %+v", co2)
	}
	if co2.Max != 1320 || co2.MaxTS != h07+2*60 {
		t.Fatalf("unexpected CO2 max/ts: max=%.1f ts=%d", co2.Max, co2.MaxTS)
	}
	if st.HourlyProfile[7].SampleMinutes != 5 || st.HourlyProfile[14].SampleMinutes != 2 {
		t.Fatalf("unexpected hourly counts: h7=%+v h14=%+v", st.HourlyProfile[7], st.HourlyProfile[14])
	}
	if math.Abs(st.Comfort.ComfortPct-71.4) > 0.2 || math.Abs(st.Comfort.DryPct-28.6) > 0.2 {
		t.Fatalf("unexpected comfort breakdown: %+v", st.Comfort)
	}
}
