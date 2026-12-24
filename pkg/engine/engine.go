package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nichsedge/idx-bei/pkg/models"
	"github.com/parquet-go/parquet-go"
	talib "ta-lib.github.io/go"
)

var (
	alphaCacheLock sync.RWMutex
	alphaCache     *models.NetworkAlphaData
	alphaCacheMtime int64

	stockCacheLock sync.RWMutex
	stockCache     map[string][]models.ParquetStockRow
	stockCacheTime time.Time
)

// LoadDashboardData loads and caches data/network_alpha_data.json.
func LoadDashboardData(dataDir string) (*models.NetworkAlphaData, error) {
	filePath := filepath.Join(dataDir, "network_alpha_data.json")
	stat, err := os.Stat(filePath)
	if err != nil {
		return &models.NetworkAlphaData{Companies: []models.Company{}}, nil
	}

	alphaCacheLock.RLock()
	if alphaCache != nil && alphaCacheMtime == stat.ModTime().UnixNano() {
		defer alphaCacheLock.RUnlock()
		return alphaCache, nil
	}
	alphaCacheLock.RUnlock()

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read network_alpha_data.json: %w", err)
	}

	var res models.NetworkAlphaData
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("failed to parse network_alpha_data.json: %w", err)
	}

	// Compute compounder and forensic fields if missing
	for i := range res.Companies {
		enrichCompanyForensics(&res.Companies[i])
	}

	alphaCacheLock.Lock()
	alphaCache = &res
	alphaCacheMtime = stat.ModTime().UnixNano()
	alphaCacheLock.Unlock()

	return &res, nil
}

func enrichCompanyForensics(c *models.Company) {
	if c.CompounderScore > 0 {
		return
	}
	score := 0.0
	switch v := c.Score.(type) {
	case float64:
		score = v
	case map[string]any:
		if tot, ok := v["total"].(float64); ok {
			score = tot
		}
	}
	if score <= 0 {
		score = 50.0
		if c.ROE > 15.0 {
			score += 15.0
		} else if c.ROE > 10.0 {
			score += 8.0
		}
		if c.NPM > 10.0 {
			score += 10.0
		}
		if c.DERatio > 0 && c.DERatio < 1.5 {
			score += 10.0
		}
		if c.PriceBV > 0 && c.PriceBV < 2.0 {
			score += 10.0
		}
	}
	c.CompounderScore = score

	// Value trap check: anomalous NPM (>85% on non-financials) or negative equity
	if (c.NPM > 85.0 && !strings.Contains(strings.ToLower(c.Sector), "financial")) || c.Equity < 0 {
		c.IsValueTrap = true
	}

	if c.CompounderScore >= 70.0 && !c.IsValueTrap {
		c.DCAVerdict = "PRIME_DCA"
	} else if c.CompounderScore >= 55.0 {
		c.DCAVerdict = "ACCUMULATE"
	} else {
		c.DCAVerdict = "WATCH"
	}

	if c.PriceBV > 0 && c.PriceBV < 1.0 {
		c.ValuationStatus = "SECTOR_UNDERVALUED"
	} else {
		c.ValuationStatus = "FAIR_VALUED"
	}
}

// GetCompounderScreen filters and ranks companies by compounder score.
func GetCompounderScreen(dataDir string, minScore float64, excludeTraps bool, category string, limit int) ([]models.Company, error) {
	dash, err := LoadDashboardData(dataDir)
	if err != nil {
		return nil, err
	}

	var results []models.Company
	for _, c := range dash.Companies {
		if excludeTraps && c.IsValueTrap {
			continue
		}
		if c.CompounderScore < minScore {
			continue
		}
		if category == "prime_dca" && c.DCAVerdict != "PRIME_DCA" {
			continue
		}
		if category == "sector_value" && c.ValuationStatus != "SECTOR_UNDERVALUED" {
			continue
		}
		results = append(results, c)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].CompounderScore > results[j].CompounderScore
	})

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// GetPeers finds companies in the same sector or industry.
func GetPeers(dataDir, ticker string) ([]models.Company, error) {
	dash, err := LoadDashboardData(dataDir)
	if err != nil {
		return nil, err
	}

	ticker = strings.ToUpper(ticker)
	var target *models.Company
	for i := range dash.Companies {
		if dash.Companies[i].Code == ticker {
			target = &dash.Companies[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("ticker '%s' not found", ticker)
	}

	var peers []models.Company
	for _, c := range dash.Companies {
		if c.Code != ticker && (c.Sector == target.Sector || c.Industry == target.Industry) {
			peers = append(peers, c)
		}
	}
	return peers, nil
}

// GetDatasetPartitionInfo scans daily and compacted partitions for a dataset and returns total partition files and distinct dates.
func GetDatasetPartitionInfo(dataDir, ds string) (int, []string) {
	dsDir := filepath.Join(dataDir, "timeseries", ds)
	dateSet := make(map[string]struct{})
	totalFiles := 0

	_ = filepath.Walk(dsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		name := info.Name()
		if strings.HasSuffix(name, ".parquet") || strings.HasSuffix(name, ".json") {
			totalFiles++
			if strings.HasPrefix(name, "date=") {
				d := strings.TrimPrefix(name, "date=")
				d = strings.TrimSuffix(d, ".parquet")
				d = strings.TrimSuffix(d, ".json")
				dateSet[d] = struct{}{}
			}
		}
		return nil
	})

	distinctDates := make([]string, 0, len(dateSet))
	for d := range dateSet {
		distinctDates = append(distinctDates, d)
	}
	sort.Strings(distinctDates)

	return totalFiles, distinctDates
}

// LoadAllStockParquetMap reads all stock summary parquet files once and partitions by stock code.
func LoadAllStockParquetMap(dataDir string) (map[string][]models.ParquetStockRow, error) {
	stockCacheLock.RLock()
	if stockCache != nil && time.Since(stockCacheTime) < 5*time.Minute {
		defer stockCacheLock.RUnlock()
		return stockCache, nil
	}
	stockCacheLock.RUnlock()

	stockDir := filepath.Join(dataDir, "timeseries", "stock_summary")
	var files []string
	_ = filepath.Walk(stockDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(info.Name(), ".parquet") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)

	numWorkers := runtime.GOMAXPROCS(0)
	if numWorkers > len(files) {
		numWorkers = len(files)
	}
	if numWorkers < 1 {
		numWorkers = 1
	}

	results := make([]map[string][]models.ParquetStockRow, len(files))
	var wg sync.WaitGroup
	fileChan := make(chan int, len(files))
	for i := range files {
		fileChan <- i
	}
	close(fileChan)

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range fileChan {
				fPath := files[idx]
				f, err := os.Open(fPath)
				if err != nil {
					continue
				}
				stat, err := f.Stat()
				if err != nil {
					f.Close()
					continue
				}
				pr, err := parquet.OpenFile(f, stat.Size())
				if err != nil {
					f.Close()
					continue
				}

				reader := parquet.NewGenericReader[models.ParquetStockRow](pr)
				rows := make([]models.ParquetStockRow, 1024)
				localMap := make(map[string][]models.ParquetStockRow)
				for {
					n, err := reader.Read(rows)
					for i := 0; i < n; i++ {
						code := rows[i].StockCode
						localMap[code] = append(localMap[code], rows[i])
					}
					if err != nil {
						break
					}
				}
				f.Close()
				results[idx] = localMap
			}
		}()
	}
	wg.Wait()

	allMap := make(map[string][]models.ParquetStockRow)
	for _, localMap := range results {
		for code, rows := range localMap {
			allMap[code] = append(allMap[code], rows...)
		}
	}

	// Concurrent chronological sorting across tickers
	codes := make([]string, 0, len(allMap))
	for k := range allMap {
		codes = append(codes, k)
	}
	var sortWg sync.WaitGroup
	sortChan := make(chan string, len(codes))
	for _, c := range codes {
		sortChan <- c
	}
	close(sortChan)

	for w := 0; w < numWorkers; w++ {
		sortWg.Add(1)
		go func() {
			defer sortWg.Done()
			for k := range sortChan {
				sort.Slice(allMap[k], func(i, j int) bool {
					return allMap[k][i].Date < allMap[k][j].Date
				})
			}
		}()
	}
	sortWg.Wait()

	stockCacheLock.Lock()
	stockCache = allMap
	stockCacheTime = time.Now()
	stockCacheLock.Unlock()

	return allMap, nil
}

// LoadStockParquetRows reads historical stock summary rows for a specific ticker.
func LoadStockParquetRows(dataDir, ticker string) ([]models.ParquetStockRow, error) {
	allMap, err := LoadAllStockParquetMap(dataDir)
	if err != nil {
		return nil, err
	}
	ticker = strings.ToUpper(ticker)
	return allMap[ticker], nil
}

// GetStockData returns OHLCV records with computed technical indicators (RSI14, EMA20/50/200, Bollinger Bands, ATR14).
func GetStockData(dataDir, ticker string, limit int) ([]models.StockRecord, *models.StockRecord, error) {
	ticker = strings.ToUpper(ticker)
	rows, err := LoadStockParquetRows(dataDir, ticker)
	if err != nil || len(rows) == 0 {
		return nil, nil, fmt.Errorf("ticker '%s' not found or has no trading history", ticker)
	}

	records := make([]models.StockRecord, len(rows))
	for i, r := range rows {
		openVal := r.OpenPrice
		if openVal == 0 {
			openVal = r.Close
		}
		highVal := r.High
		if highVal == 0 {
			highVal = r.Close
		}
		lowVal := r.Low
		if lowVal == 0 {
			lowVal = r.Close
		}

		netFlow := r.ForeignBuy - r.ForeignSell

		records[i] = models.StockRecord{
			Date:             r.Date,
			Time:             r.Date,
			StockCode:        r.StockCode,
			StockName:        r.StockName,
			Open:             openVal,
			High:             highVal,
			Low:              lowVal,
			Close:            r.Close,
			Volume:           r.Volume,
			Value:            r.Value,
			Frequency:        r.Frequency,
			NetForeignFlow:   netFlow,
			ForeignBuy:       r.ForeignBuy,
			ForeignSell:      r.ForeignSell,
			NonRegularVolume: r.NonRegularVolume,
			NonRegularValue:  r.NonRegularValue,
		}
	}

	ComputeTechnicalIndicators(records)

	if limit > 0 && len(records) > limit {
		records = records[len(records)-limit:]
	}

	var latest *models.StockRecord
	if len(records) > 0 {
		latest = &records[len(records)-1]
	}

	return records, latest, nil
}

// ta keeps TA-Lib's default settings, so every goroutine can share it.
var ta = talib.NewCore()

// ComputeTechnicalIndicators mutates records in-place with RSI, EMA, Bollinger Bands, and ATR.
func ComputeTechnicalIndicators(records []models.StockRecord) {
	n := len(records)
	if n == 0 {
		return
	}

	prices := make([]float64, n*3)
	high, low, closes := prices[:n], prices[n:2*n], prices[2*n:]
	for i := range records {
		high[i], low[i], closes[i] = records[i].High, records[i].Low, records[i].Close
	}

	// One contiguous arena holds the 8 indicator series the records point into.
	arena := make([]float64, n*8)
	series := func(slot int) []float64 { return arena[slot*n : (slot+1)*n] }

	// fill rounds a series to 2 decimals and points each record's field at its value.
	// Records before the first value keep a nil field.
	fill := func(r talib.OutRange, values []float64, field func(*models.StockRecord) **float64) {
		for i := range r.NBElement {
			values[i] = math.Round(values[i]*100) / 100
			*field(&records[r.BegIdx+i]) = &values[i]
		}
	}

	// TA-Lib refuses only an invalid period, range or slice, which cannot happen here, so the errors are ignored.
	out := series(0)
	r, _ := ta.EMA(0, n-1, closes, 20, out)
	fill(r, out, func(rec *models.StockRecord) **float64 { return &rec.EMA20 })

	out = series(1)
	r, _ = ta.EMA(0, n-1, closes, 50, out)
	fill(r, out, func(rec *models.StockRecord) **float64 { return &rec.EMA50 })

	out = series(2)
	r, _ = ta.EMA(0, n-1, closes, 200, out)
	fill(r, out, func(rec *models.StockRecord) **float64 { return &rec.EMA200 })

	upper, mid, lower := series(3), series(4), series(5)
	r, _ = ta.BBANDS(0, n-1, closes, 20, 2, 2, talib.MATypeSMA, upper, mid, lower)
	fill(r, upper, func(rec *models.StockRecord) **float64 { return &rec.BBUpper })
	fill(r, mid, func(rec *models.StockRecord) **float64 { return &rec.BBMid })
	fill(r, lower, func(rec *models.StockRecord) **float64 { return &rec.BBLower })

	out = series(6)
	r, _ = ta.RSI(0, n-1, closes, 14, out)
	fill(r, out, func(rec *models.StockRecord) **float64 { return &rec.RSI14 })

	out = series(7)
	r, _ = ta.ATR(0, n-1, high, low, closes, 14, out)
	fill(r, out, func(rec *models.StockRecord) **float64 { return &rec.ATR14 })
}
