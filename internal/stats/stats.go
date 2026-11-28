package stats

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"airmon/internal/config"
	"airmon/internal/storage"
)

// ComfortEval summarizes live thermal comfort, dew point, and IAQ grading.
type ComfortEval struct {
	DewPointC    float64 `json:"dew_point_c"`
	HasDewPoint  bool    `json:"has_dew_point"`
	ThermalLabel string  `json:"thermal_label"`
	IAQGrade     string  `json:"iaq_grade"`
	StatusColor  string  `json:"status_color"` // "green" | "amber" | "red" | "gray"
	Advice       string  `json:"advice"`
}

// MetricSummary holds interval statistics for one sensor metric.
type MetricSummary struct {
	Key               string  `json:"key"`
	ValidMinutes      int     `json:"valid_minutes"`
	Avg               float64 `json:"avg"`
	Min               float64 `json:"min"`
	MinTS             int64   `json:"min_ts"`
	Max               float64 `json:"max"`
	MaxTS             int64   `json:"max_ts"`
	P95               float64 `json:"p95"`
	Threshold         float64 `json:"threshold,omitempty"`
	HasThreshold      bool    `json:"has_threshold"`
	ExceedMinutes     int     `json:"exceed_minutes"`
	ExceedPct         float64 `json:"exceed_pct"`
	Episodes          int     `json:"episodes"`
	LongestEpisodeMin int     `json:"longest_episode_min"`
}

// ComfortBreakdown summarizes thermal/humidity comfort proportions over an interval.
type ComfortBreakdown struct {
	ValidMinutes int     `json:"valid_minutes"`
	AvgDewPointC float64 `json:"avg_dew_point_c"`
	ComfortPct   float64 `json:"comfort_pct"`
	DryPct       float64 `json:"dry_pct"`
	HumidPct     float64 `json:"humid_pct"`
	ColdPct      float64 `json:"cold_pct"`
	HotPct       float64 `json:"hot_pct"`
}

// HourlyBucket holds 0..23 hour-of-day averaged statistics.
type HourlyBucket struct {
	Hour          int     `json:"hour"`
	SampleMinutes int     `json:"sample_minutes"`
	TempAvg       float64 `json:"temp_avg"`
	HumAvg        float64 `json:"hum_avg"`
	PM25Avg       float64 `json:"pm25_avg"`
	PM10Avg       float64 `json:"pm10_avg"`
	CO2Avg        float64 `json:"co2_avg"`
	TVOCAvg       float64 `json:"tvoc_avg"`
	HCHOAvg       float64 `json:"hcho_avg"`
	CO2ExceedPct  float64 `json:"co2_exceed_pct"`
	PM25ExceedPct float64 `json:"pm25_exceed_pct"`
	TVOCExceedPct float64 `json:"tvoc_exceed_pct"`
}

// IntervalStats is the complete response structure for /api/stats.
type IntervalStats struct {
	From          int64                    `json:"from"`
	To            int64                    `json:"to"`
	TotalMinutes  int                      `json:"total_minutes"`
	HasHCHO       bool                     `json:"has_hcho"`
	Metrics       map[string]MetricSummary `json:"metrics"`
	Comfort       ComfortBreakdown         `json:"comfort"`
	HourlyProfile []HourlyBucket           `json:"hourly_profile"`
	Insights      []string                 `json:"insights"`
}

// DewPoint calculates dew point (°C) using the Magnus-Tetens approximation.
func DewPoint(tempC, rh float64) float64 {
	if rh <= 0.5 {
		rh = 0.5
	}
	if rh > 100 {
		rh = 100
	}
	const a = 17.625
	const b = 243.04
	gamma := math.Log(rh/100.0) + (a*tempC)/(b+tempC)
	return (b * gamma) / (a - gamma)
}

// EvaluateComfort computes live comfort label, dew point, and overall IAQ grade.
func EvaluateComfort(
	temp, hum, pm25, pm10, co2, tvoc, hcho *float64,
	th config.Thresholds,
) ComfortEval {
	eval := ComfortEval{
		ThermalLabel: "等待数据",
		IAQGrade:     "离线",
		StatusColor:  "gray",
		Advice:       "等待传感器返回有效读数",
	}

	if temp != nil && hum != nil {
		dp := DewPoint(*temp, *hum)
		eval.DewPointC = round2(dp)
		eval.HasDewPoint = true

		t := *temp
		h := *hum
		var parts []string
		switch {
		case t < 18:
			parts = append(parts, "偏冷")
		case t > 26:
			parts = append(parts, "偏热")
		}
		switch {
		case h < 40:
			parts = append(parts, "偏干")
		case h > 60:
			parts = append(parts, "偏湿")
		}
		if len(parts) == 0 {
			eval.ThermalLabel = "温湿舒适"
		} else {
			eval.ThermalLabel = strings.Join(parts, "·")
		}
	}

	type check struct {
		name  string
		val   *float64
		limit float64
	}
	checks := []check{
		{"CO₂", co2, th.CO2},
		{"PM2.5", pm25, th.PM25},
		{"PM10", pm10, th.PM10},
		{"TVOC", tvoc, th.TVOC},
		{"甲醛", hcho, th.HCHO},
	}

	maxRatio := 0.0
	anyValid := false
	var highItems []string
	var warnItems []string
	for _, c := range checks {
		if c.val == nil || c.limit <= 0 {
			continue
		}
		anyValid = true
		ratio := *c.val / c.limit
		if ratio > maxRatio {
			maxRatio = ratio
		}
		if ratio > 1.0 {
			highItems = append(highItems, c.name)
		} else if ratio >= 0.75 {
			warnItems = append(warnItems, c.name)
		}
	}

	if !anyValid {
		if eval.HasDewPoint {
			eval.IAQGrade = "预热中"
			eval.StatusColor = "amber"
			eval.Advice = "部分气体传感器仍在预热或等待首帧采样"
		}
		return eval
	}

	switch {
	case maxRatio > 1.25:
		eval.IAQGrade = "超标"
		eval.StatusColor = "red"
		eval.Advice = fmt.Sprintf("%s 明显偏高，建议立即开窗通风或开启净化/新风", strings.Join(highItems, "、"))
	case maxRatio > 1.0:
		eval.IAQGrade = "轻度超标"
		eval.StatusColor = "red"
		eval.Advice = fmt.Sprintf("%s 超过设定阈值，建议适当通风换气", strings.Join(highItems, "、"))
	case maxRatio >= 0.75:
		eval.IAQGrade = "良·注意"
		eval.StatusColor = "amber"
		eval.Advice = fmt.Sprintf("%s 接近阈值，可留意通风节奏", strings.Join(warnItems, "、"))
	case maxRatio >= 0.60:
		eval.IAQGrade = "良"
		eval.StatusColor = "green"
		eval.Advice = "空气质量良好，温湿度正常"
	default:
		eval.IAQGrade = "优"
		eval.StatusColor = "green"
		eval.Advice = "室内空气清新，各项指标处于理想区间"
	}

	if eval.ThermalLabel == "偏干" || strings.Contains(eval.ThermalLabel, "偏干") {
		if eval.StatusColor == "green" {
			eval.Advice += "（空气偏干，可酌情加湿）"
		}
	}
	return eval
}

// Compute derives interval summaries, comfort breakdown, exceedance tracking, and 0-23 hourly patterns.
func Compute(records []storage.MinuteRecord, th config.Thresholds, loc *time.Location) IntervalStats {
	if loc == nil {
		loc = time.Local
	}
	res := IntervalStats{
		TotalMinutes:  len(records),
		Metrics:       make(map[string]MetricSummary),
		HourlyProfile: make([]HourlyBucket, 24),
	}
	for h := 0; h < 24; h++ {
		res.HourlyProfile[h].Hour = h
	}
	if len(records) == 0 {
		return res
	}
	res.From = records[0].TS
	res.To = records[len(records)-1].TS

	type metricSpec struct {
		key       string
		threshold float64
		hasThresh bool
		extract   func(storage.MinuteRecord) storage.MetricStat
	}
	specs := []metricSpec{
		{"temp", 0, false, func(r storage.MinuteRecord) storage.MetricStat { return r.Temp }},
		{"hum", 0, false, func(r storage.MinuteRecord) storage.MetricStat { return r.Hum }},
		{"pm25", th.PM25, true, func(r storage.MinuteRecord) storage.MetricStat { return r.PM25 }},
		{"pm10", th.PM10, true, func(r storage.MinuteRecord) storage.MetricStat { return r.PM10 }},
		{"co2", th.CO2, true, func(r storage.MinuteRecord) storage.MetricStat { return r.CO2 }},
		{"tvoc", th.TVOC, true, func(r storage.MinuteRecord) storage.MetricStat { return r.TVOC }},
		{"hcho", th.HCHO, true, func(r storage.MinuteRecord) storage.MetricStat { return r.HCHO }},
	}

	for _, sp := range specs {
		sum := MetricSummary{
			Key:          sp.key,
			Threshold:    sp.threshold,
			HasThreshold: sp.hasThresh,
		}
		var avgVals []float64
		var avgSum float64
		var curRun int
		var prevExceedTS int64

		for _, r := range records {
			m := sp.extract(r)
			if !m.Valid {
				if curRun > 0 {
					if curRun > sum.LongestEpisodeMin {
						sum.LongestEpisodeMin = curRun
					}
					curRun = 0
				}
				continue
			}
			if sp.key == "hcho" {
				res.HasHCHO = true
			}
			if sum.ValidMinutes == 0 {
				sum.Min = m.Min
				sum.MinTS = r.TS
				sum.Max = m.Max
				sum.MaxTS = r.TS
			} else {
				if m.Min < sum.Min {
					sum.Min = m.Min
					sum.MinTS = r.TS
				}
				if m.Max > sum.Max {
					sum.Max = m.Max
					sum.MaxTS = r.TS
				}
			}
			sum.ValidMinutes++
			avgSum += m.Avg
			avgVals = append(avgVals, m.Avg)

			if sp.hasThresh && m.Avg > sp.threshold {
				sum.ExceedMinutes++
				if curRun == 0 || (r.TS-prevExceedTS) > 300 {
					if curRun > sum.LongestEpisodeMin {
						sum.LongestEpisodeMin = curRun
					}
					sum.Episodes++
					curRun = 1
				} else {
					curRun++
				}
				prevExceedTS = r.TS
			} else if curRun > 0 {
				if curRun > sum.LongestEpisodeMin {
					sum.LongestEpisodeMin = curRun
				}
				curRun = 0
			}
		}
		if curRun > sum.LongestEpisodeMin {
			sum.LongestEpisodeMin = curRun
		}
		if sum.ValidMinutes > 0 {
			sum.Avg = round2(avgSum / float64(sum.ValidMinutes))
			sum.Min = round2(sum.Min)
			sum.Max = round2(sum.Max)
			sort.Float64s(avgVals)
			pIdx := int(math.Ceil(0.95*float64(len(avgVals)))) - 1
			if pIdx < 0 {
				pIdx = 0
			}
			if pIdx >= len(avgVals) {
				pIdx = len(avgVals) - 1
			}
			sum.P95 = round2(avgVals[pIdx])
			if sp.hasThresh {
				sum.ExceedPct = round1(float64(sum.ExceedMinutes) * 100.0 / float64(sum.ValidMinutes))
			}
		}
		res.Metrics[sp.key] = sum
	}

	// Comfort breakdown & 0..23 hourly profile
	type hourAcc struct {
		cnt, tCnt, hCnt, pm25Cnt, pm10Cnt, co2Cnt, tvocCnt, hchoCnt int
		tSum, hSum, pm25Sum, pm10Sum, co2Sum, tvocSum, hchoSum      float64
		co2Ex, pm25Ex, tvocEx                                       int
	}
	var hours [24]hourAcc
	var dpSum float64
	var comfortCnt, dryCnt, humidCnt, coldCnt, hotCnt int

	for _, r := range records {
		hr := time.Unix(r.TS, 0).In(loc).Hour()
		ha := &hours[hr]
		ha.cnt++

		if r.Temp.Valid {
			ha.tSum += r.Temp.Avg
			ha.tCnt++
		}
		if r.Hum.Valid {
			ha.hSum += r.Hum.Avg
			ha.hCnt++
		}
		if r.Temp.Valid && r.Hum.Valid {
			res.Comfort.ValidMinutes++
			dpSum += DewPoint(r.Temp.Avg, r.Hum.Avg)
			t := r.Temp.Avg
			h := r.Hum.Avg
			inComfort := true
			if t < 18 {
				coldCnt++
				inComfort = false
			} else if t > 26 {
				hotCnt++
				inComfort = false
			}
			if h < 40 {
				dryCnt++
				inComfort = false
			} else if h > 60 {
				humidCnt++
				inComfort = false
			}
			if inComfort {
				comfortCnt++
			}
		}
		if r.PM25.Valid {
			ha.pm25Sum += r.PM25.Avg
			ha.pm25Cnt++
			if th.PM25 > 0 && r.PM25.Avg > th.PM25 {
				ha.pm25Ex++
			}
		}
		if r.PM10.Valid {
			ha.pm10Sum += r.PM10.Avg
			ha.pm10Cnt++
		}
		if r.CO2.Valid {
			ha.co2Sum += r.CO2.Avg
			ha.co2Cnt++
			if th.CO2 > 0 && r.CO2.Avg > th.CO2 {
				ha.co2Ex++
			}
		}
		if r.TVOC.Valid {
			ha.tvocSum += r.TVOC.Avg
			ha.tvocCnt++
			if th.TVOC > 0 && r.TVOC.Avg > th.TVOC {
				ha.tvocEx++
			}
		}
		if r.HCHO.Valid {
			ha.hchoSum += r.HCHO.Avg
			ha.hchoCnt++
		}
	}

	if res.Comfort.ValidMinutes > 0 {
		n := float64(res.Comfort.ValidMinutes)
		res.Comfort.AvgDewPointC = round2(dpSum / n)
		res.Comfort.ComfortPct = round1(float64(comfortCnt) * 100.0 / n)
		res.Comfort.DryPct = round1(float64(dryCnt) * 100.0 / n)
		res.Comfort.HumidPct = round1(float64(humidCnt) * 100.0 / n)
		res.Comfort.ColdPct = round1(float64(coldCnt) * 100.0 / n)
		res.Comfort.HotPct = round1(float64(hotCnt) * 100.0 / n)
	}

	for h := 0; h < 24; h++ {
		ha := hours[h]
		b := &res.HourlyProfile[h]
		b.SampleMinutes = ha.cnt
		if ha.tCnt > 0 {
			b.TempAvg = round2(ha.tSum / float64(ha.tCnt))
		}
		if ha.hCnt > 0 {
			b.HumAvg = round2(ha.hSum / float64(ha.hCnt))
		}
		if ha.pm25Cnt > 0 {
			b.PM25Avg = round1(ha.pm25Sum / float64(ha.pm25Cnt))
			b.PM25ExceedPct = round1(float64(ha.pm25Ex) * 100.0 / float64(ha.pm25Cnt))
		}
		if ha.pm10Cnt > 0 {
			b.PM10Avg = round1(ha.pm10Sum / float64(ha.pm10Cnt))
		}
		if ha.co2Cnt > 0 {
			b.CO2Avg = round1(ha.co2Sum / float64(ha.co2Cnt))
			b.CO2ExceedPct = round1(float64(ha.co2Ex) * 100.0 / float64(ha.co2Cnt))
		}
		if ha.tvocCnt > 0 {
			b.TVOCAvg = round1(ha.tvocSum / float64(ha.tvocCnt))
			b.TVOCExceedPct = round1(float64(ha.tvocEx) * 100.0 / float64(ha.tvocCnt))
		}
		if ha.hchoCnt > 0 {
			b.HCHOAvg = round3(ha.hchoSum / float64(ha.hchoCnt))
		}
	}

	res.Insights = buildInsights(res.HourlyProfile, res.Metrics, th)
	return res
}

func buildInsights(hourly []HourlyBucket, metrics map[string]MetricSummary, th config.Thresholds) []string {
	var insights []string

	// Find peak & lowest CO2 hours
	co2PeakH, co2LowH := -1, -1
	for _, b := range hourly {
		if b.SampleMinutes == 0 || b.CO2Avg <= 0 {
			continue
		}
		if co2PeakH == -1 || b.CO2Avg > hourly[co2PeakH].CO2Avg {
			co2PeakH = b.Hour
		}
		if co2LowH == -1 || b.CO2Avg < hourly[co2LowH].CO2Avg {
			co2LowH = b.Hour
		}
	}
	if co2PeakH >= 0 {
		insights = append(insights, fmt.Sprintf("CO₂ 峰值多出现在 %02d:00（均值 %.0f ppm），%02d:00 最低（%.0f ppm）",
			co2PeakH, hourly[co2PeakH].CO2Avg, co2LowH, hourly[co2LowH].CO2Avg))
	}

	// Find peak PM2.5 hour
	pmPeakH := -1
	for _, b := range hourly {
		if b.SampleMinutes == 0 || b.PM25Avg <= 0 {
			continue
		}
		if pmPeakH == -1 || b.PM25Avg > hourly[pmPeakH].PM25Avg {
			pmPeakH = b.Hour
		}
	}
	if pmPeakH >= 0 {
		insights = append(insights, fmt.Sprintf("PM2.5 高峰在 %02d:00（均值 %.0f µg/m³）", pmPeakH, hourly[pmPeakH].PM25Avg))
	}

	if co2Sum, ok := metrics["co2"]; ok && co2Sum.ExceedMinutes > 0 {
		insights = append(insights, fmt.Sprintf("区间内 CO₂ (>%.0f ppm) 累计超标 %d 分钟（占比 %.1f%%，共 %d 次）",
			th.CO2, co2Sum.ExceedMinutes, co2Sum.ExceedPct, co2Sum.Episodes))
	}
	if pmSum, ok := metrics["pm25"]; ok && pmSum.ExceedMinutes > 0 {
		insights = append(insights, fmt.Sprintf("区间内 PM2.5 (>%.0f µg/m³) 累计超标 %d 分钟（占比 %.1f%%）",
			th.PM25, pmSum.ExceedMinutes, pmSum.ExceedPct))
	}
	return insights
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
