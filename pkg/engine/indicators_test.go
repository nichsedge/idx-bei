package engine_test

import (
	"testing"

	"github.com/nichsedge/idx-bei/pkg/engine"
	"github.com/nichsedge/idx-bei/pkg/models"
)

func closesToRecords(closes ...float64) []models.StockRecord {
	records := make([]models.StockRecord, len(closes))
	for i, c := range closes {
		records[i] = models.StockRecord{High: c + 5, Low: c - 5, Close: c}
	}
	return records
}

func repeat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func check(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s: got nil, want %.2f", name, want)
	} else if *got != want {
		t.Errorf("%s: got %v, want %.2f", name, *got, want)
	}
}

func TestIndicatorsOnUnmovedPrice(t *testing.T) {
	records := closesToRecords(repeat(50, 250)...)
	engine.ComputeTechnicalIndicators(records)
	last := records[len(records)-1]
	check(t, "RSI14", last.RSI14, 50)
	check(t, "EMA20", last.EMA20, 50)
	check(t, "EMA50", last.EMA50, 50)
	check(t, "EMA200", last.EMA200, 50)
	check(t, "BBUpper", last.BBUpper, 50)
	check(t, "BBMid", last.BBMid, 50)
	check(t, "BBLower", last.BBLower, 50)
	check(t, "ATR14", last.ATR14, 10)
}

func TestRSIExtremes(t *testing.T) {
	var up, down []float64
	for i := range 30 {
		up = append(up, 100+float64(i))
		down = append(down, 100-float64(i))
	}
	rising, falling := closesToRecords(up...), closesToRecords(down...)
	engine.ComputeTechnicalIndicators(rising)
	engine.ComputeTechnicalIndicators(falling)
	check(t, "rising RSI14", rising[29].RSI14, 100)
	check(t, "falling RSI14", falling[29].RSI14, 0)
}

// 20 closes of 100, then 110: every value below can be worked out by hand.
func TestIndicatorValues(t *testing.T) {
	records := closesToRecords(append(repeat(100, 20), 110)...)
	engine.ComputeTechnicalIndicators(records)
	last := records[20]
	check(t, "EMA20", last.EMA20, 100.95)     // 100 + 10*2/21
	check(t, "BBMid", last.BBMid, 100.5)      // (19*100 + 110) / 20
	check(t, "BBUpper", last.BBUpper, 104.86) // 100.5 + 2*sqrt(4.75)
	check(t, "BBLower", last.BBLower, 96.14)  // 100.5 - 2*sqrt(4.75)
	check(t, "RSI14", last.RSI14, 100)        // gains only
	check(t, "ATR14", last.ATR14, 10.36)      // (13*10 + 15) / 14
}

func TestLongEMAs(t *testing.T) {
	records := closesToRecords(append(repeat(100, 200), 110)...)
	engine.ComputeTechnicalIndicators(records)
	check(t, "EMA50", records[200].EMA50, 100.39)  // 100 + 10*2/51
	check(t, "EMA200", records[200].EMA200, 100.1) // 100 + 10*2/201
}

func TestRSIOfMixedMoves(t *testing.T) {
	closes := []float64{100}
	for i := range 14 {
		closes = append(closes, closes[i]+[]float64{2, -1}[i%2])
	}
	records := closesToRecords(closes...)
	for i := range records {
		records[i].High += float64(i % 3 * 7) // so that only the closes give the right RSI
	}
	engine.ComputeTechnicalIndicators(records)
	check(t, "RSI14", records[14].RSI14, 66.67) // gains of 14 against losses of 7
}

func TestIndicatorsStartOnTheirFirstFullWindow(t *testing.T) {
	records := closesToRecords(repeat(100, 200)...)
	engine.ComputeTechnicalIndicators(records)
	for _, tc := range []struct {
		name  string
		first int
		get   func(models.StockRecord) *float64
	}{
		{"EMA20", 19, func(r models.StockRecord) *float64 { return r.EMA20 }},
		{"EMA50", 49, func(r models.StockRecord) *float64 { return r.EMA50 }},
		{"EMA200", 199, func(r models.StockRecord) *float64 { return r.EMA200 }},
		{"BBUpper", 19, func(r models.StockRecord) *float64 { return r.BBUpper }},
		{"BBMid", 19, func(r models.StockRecord) *float64 { return r.BBMid }},
		{"BBLower", 19, func(r models.StockRecord) *float64 { return r.BBLower }},
		{"RSI14", 14, func(r models.StockRecord) *float64 { return r.RSI14 }},
		{"ATR14", 14, func(r models.StockRecord) *float64 { return r.ATR14 }},
	} {
		for i := range records {
			if set := tc.get(records[i]) != nil; set != (i >= tc.first) {
				t.Errorf("%s: bar %d set = %v, want values from bar %d", tc.name, i, set, tc.first)
				break
			}
		}
	}

	engine.ComputeTechnicalIndicators(nil)
	short := closesToRecords(100, 101, 102)
	engine.ComputeTechnicalIndicators(short)
	if r := short[2]; r.RSI14 != nil || r.EMA20 != nil || r.BBMid != nil || r.ATR14 != nil {
		t.Error("3 bars must leave every indicator unset")
	}
}
