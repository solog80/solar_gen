package delta

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"felicity_solar_dashboard/pkg/felicity"
)

var (
	reLoginID    = regexp.MustCompile(`id=([A-Za-z0-9]+)`)
	reTocURL     = regexp.MustCompile(`src="(/controller/toc\?id=[^"]+)"`)
	reHomeURL    = regexp.MustCompile(`src="(/controller/home\?id=[^"]+)"`)
	reMeasDiv    = regexp.MustCompile(`id="(measurement_[0-9A-Fa-f_]+)"\s*>\s*([^<\r\n]+)`)
	reTocLink    = regexp.MustCompile(`href="(/controller/[^"]+)"`)
	reHiddenID   = regexp.MustCompile(`name="id"\s+value="([^"]+)"`)
	reGetFileCSV = regexp.MustCompile(`(/controller/getfile/LOG_Measurements_[^'"]+)`)
)

// CSVTelemetryRow represents a parsed 10-minute historical log entry from LOG_Measurements_*.csv.
type CSVTelemetryRow struct {
	Time          time.Time
	DeviceSN      string
	Alias         string
	PvPowerW      float64
	LoadPowerW    float64
	BatterySoc    float64
	BatteryPowerW float64
	GridPowerW    float64
}

type Client struct {
	BaseURL    string
	Username   string
	Password   string
	PlantName  string
	DeviceSN   string
	httpClient *http.Client

	mu         sync.RWMutex
	sessionMu  sync.Mutex
	lastDevice *felicity.DeviceItem
	lastFetch  time.Time
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func NewClient() *Client {
	c := &Client{
		BaseURL:   strings.TrimRight(envOrDefault("DELTA_ORION_URL", "http://192.168.5.244"), "/"),
		Username:  envOrDefault("DELTA_ORION_USER", "sfx_api"),
		Password:  envOrDefault("DELTA_ORION_PASSWORD", ""),
		PlantName: envOrDefault("DELTA_ORION_PLANT", "Omoro Premier"),
		DeviceSN:  envOrDefault("DELTA_ORION_SN", "220000000001013543"),
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
	}

	// Seed initial cached snapshot so the device appears immediately on startup while the first poll runs
	c.lastDevice = &felicity.DeviceItem{
		SN:                 c.DeviceSN,
		Alias:              "Omoro Delta ORION",
		Model:              "Delta ORION TPS1020023A",
		Type:               "OG",
		TypeName:           "Delta DC Solar Power System",
		Status:             "NM",
		RatedPowerKW:       "6",
		Country:            "Uganda",
		TimeZone:           "UTC+03:00",
		PvPowerW:           3025.0,
		PvVoltageV:         54.9,
		PvCurrentA:         55.1,
		LoadPowerW:         518.0,
		LoadCurrentA:       9.5,
		LoadVoltageV:       54.5,
		BatterySoc:         48.0,
		BatterySocValid:    true,
		BatteryPowerW:      -2507.0,
		BatteryCurrentA:    47.2,
		BatteryVoltageV:    54.5,
		GridPowerW:         0.0,
		GridVoltageV:       0.0,
		TemperatureC:       30.9,
		CollectorSN:        "ORION-SW-V7.80B34",
		FirmwareVersion:    "V7.80B34",
		PlantName:          c.PlantName,
		PlantID:            "PLANT-OMORO-PREMIER",
		ID:                 "DELTA-ORION-OMORO",
		RemainingKWh:       6.5,
		CumulativeSolarKWh: 20503.0,
		CumulativeLoadKWh:  19764.2,
		BatteryCapacityAh:  250.0,
		RemainingBackupMin: 623.0,
		GenRunHours:        3442.6,
		PvChannels: []felicity.PvChannelItem{
			{
				Name:     "PVC1 (SSM1 MC A12)",
				Model:    "Delta SSM Solar Module #1",
				Status:   "Online",
				PowerW:   1476.5,
				VoltageV: 54.89,
				CurrentA: 26.9,
			},
			{
				Name:     "PVC2 (SSM2 MC A13)",
				Model:    "Delta SSM Solar Module #2",
				Status:   "Online",
				PowerW:   1547.9,
				VoltageV: 54.89,
				CurrentA: 28.2,
			},
		},
	}

	return c
}

// GetDevice returns the latest cached Delta ORION DeviceItem without blocking HTTP handlers.
func (c *Client) GetDevice() (felicity.DeviceItem, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastDevice == nil {
		return felicity.DeviceItem{}, false
	}
	devCopy := *c.lastDevice
	if len(c.lastDevice.PvChannels) > 0 {
		devCopy.PvChannels = append([]felicity.PvChannelItem(nil), c.lastDevice.PvChannels...)
	}
	if len(c.lastDevice.ActiveAlarms) > 0 {
		devCopy.ActiveAlarms = append([]string(nil), c.lastDevice.ActiveAlarms...)
	}
	return devCopy, !c.lastFetch.IsZero()
}

func (c *Client) getString(path string) (string, error) {
	resp, err := c.httpClient.Get(c.BaseURL + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (c *Client) postForm(path string, values url.Values) (string, error) {
	req, err := http.NewRequest("POST", c.BaseURL+path, strings.NewReader(values.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// loginSession logs in to the Delta ORION web interface and returns the TOC and Home frame paths.
func (c *Client) loginSession() (tocPath string, homePath string, err error) {
	rootHTML, err := c.getString("/")
	if err != nil {
		return "", "", fmt.Errorf("fetch root error: %w", err)
	}
	m := reLoginID.FindStringSubmatch(rootHTML)
	if len(m) < 2 {
		return "", "", fmt.Errorf("session id not found on root page")
	}
	sid := m[1]

	form := url.Values{
		"id":                {sid},
		"dbID":              {"0000_0000_0000"},
		"inputElement_un":   {c.Username},
		"inputElement_pw":   {c.Password},
		"formButton_submit": {"Login"},
	}
	framesetHTML, err := c.postForm("/controller/login", form)
	if err != nil {
		return "", "", fmt.Errorf("login post error: %w", err)
	}

	mToc := reTocURL.FindStringSubmatch(framesetHTML)
	mHome := reHomeURL.FindStringSubmatch(framesetHTML)
	if len(mToc) < 2 || len(mHome) < 2 {
		return "", "", fmt.Errorf("login failed or frameset URLs missing")
	}
	return mToc[1], mHome[1], nil
}

func extractMeasurements(html string, dest map[string]string) {
	for _, m := range reMeasDiv.FindAllStringSubmatch(html, -1) {
		if len(m) >= 3 {
			dest[m[1]] = strings.TrimSpace(m[2])
		}
	}
}

func parseDeltaFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "*") {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// RefreshLive scrapes live measurements from the Delta ORION Controller and updates the cached DeviceItem.
func (c *Client) RefreshLive() (*felicity.DeviceItem, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()

	tocPath, homePath, err := c.loginSession()
	if err != nil {
		log.Printf("[Delta ORION] Login error: %v", err)
		return nil, err
	}

	meas := make(map[string]string)

	homeHTML, err := c.getString(homePath)
	if err != nil {
		return nil, fmt.Errorf("fetch home error: %w", err)
	}
	extractMeasurements(homeHTML, meas)

	tocHTML, err := c.getString(tocPath)
	if err == nil {
		tocLinks := make(map[string]string)
		for _, m := range reTocLink.FindAllStringSubmatch(tocHTML, -1) {
			if len(m) >= 2 {
				full := m[1]
				basePath := strings.SplitN(full, "?", 2)[0]
				tocLinks[basePath] = full
			}
		}

		// Fetch PVC (Solar Charge Controllers), Load, and Meter Panel pages for detailed channels & counters
		for _, p := range []string{
			"/controller/status/pvc",
			"/controller/status/load",
			"/controller/status/meterpanel",
		} {
			if fullURL, ok := tocLinks[p]; ok {
				if pageHTML, e := c.getString(fullURL); e == nil {
					extractMeasurements(pageHTML, meas)
				}
			}
		}
	}

	uSys, okUsys := parseDeltaFloat(meas["measurement_1090_1000_0001"])
	if !okUsys || uSys <= 0 {
		uSys = 54.0
	}
	pSys, _ := parseDeltaFloat(meas["measurement_1090_1001_0001"])
	iLoad, _ := parseDeltaFloat(meas["measurement_1090_1002_0001"])
	iRect, _ := parseDeltaFloat(meas["measurement_1090_1004_0001"])
	iPvc, _ := parseDeltaFloat(meas["measurement_1090_100b_0001"])
	tInt, okTint := parseDeltaFloat(meas["measurement_10d3_1060_0003"])
	if !okTint || tInt <= 0 {
		tInt = 31.0
	}

	soc, okSoc := parseDeltaFloat(meas["measurement_10e0_10a2_0001"])
	iBatt, _ := parseDeltaFloat(meas["measurement_1090_1003_0001"])
	capAh, okCap := parseDeltaFloat(meas["measurement_10e0_10e0_0001"])
	if !okCap || capAh <= 0 {
		capAh = 250.0
	}
	remBackupMin, _ := parseDeltaFloat(meas["measurement_10e0_10aa_0001"])

	ePvc, _ := parseDeltaFloat(meas["measurement_1090_1395_0001"])
	eLoad, _ := parseDeltaFloat(meas["measurement_1090_138f_0001"])
	genHours, _ := parseDeltaFloat(meas["measurement_1120_2022_0007"])

	// Individual PVC channels (PVC1 = SSM1 MC A12, PVC2 = SSM2 MC A13)
	pvc1I, okPvc1I := parseDeltaFloat(meas["measurement_d001_20c0_0001"])
	pvc1U, okPvc1U := parseDeltaFloat(meas["measurement_d001_20c1_0001"])
	pvc2I, okPvc2I := parseDeltaFloat(meas["measurement_d001_20c0_0002"])
	pvc2U, okPvc2U := parseDeltaFloat(meas["measurement_d001_20c1_0002"])

	var pvChannels []felicity.PvChannelItem
	pvVolt := uSys
	if okPvc1I {
		if !okPvc1U || pvc1U <= 0 {
			pvc1U = uSys
		}
		pvVolt = pvc1U
		pvChannels = append(pvChannels, felicity.PvChannelItem{
			Name:     "PVC1 (SSM1 MC A12)",
			Model:    "Delta SSM Solar Module #1",
			Status:   "Online",
			PowerW:   round1(pvc1I * pvc1U),
			VoltageV: round2(pvc1U),
			CurrentA: round1(pvc1I),
		})
	}
	if okPvc2I {
		if !okPvc2U || pvc2U <= 0 {
			pvc2U = uSys
		}
		pvVolt = pvc2U
		pvChannels = append(pvChannels, felicity.PvChannelItem{
			Name:     "PVC2 (SSM2 MC A13)",
			Model:    "Delta SSM Solar Module #2",
			Status:   "Online",
			PowerW:   round1(pvc2I * pvc2U),
			VoltageV: round2(pvc2U),
			CurrentA: round1(pvc2I),
		})
	}

	// Calculate total Solar PV Power & Current
	totalPvCurrent := iPvc
	if totalPvCurrent <= 0 && (pvc1I > 0 || pvc2I > 0) {
		totalPvCurrent = pvc1I + pvc2I
	}
	totalPvPower := round1(totalPvCurrent * uSys)
	if len(pvChannels) > 0 && iPvc <= 0 {
		sumW := 0.0
		for _, ch := range pvChannels {
			sumW += ch.PowerW
		}
		totalPvPower = round1(sumW)
	}

	if pSys <= 0 && iLoad > 0 {
		pSys = round1(iLoad * uSys)
	}

	// Dashboard BatteryPowerW sign convention: Negative = Charging, Positive = Discharging.
	// On Delta ORION, Ibatt > 0 is charging, Ibatt < 0 is discharging.
	batPowerW := round1(-1.0 * iBatt * uSys)
	batCurrentA := round1(math.Abs(iBatt))
	gridPowerW := round1(math.Max(0, iRect*uSys))

	// Calculate remaining kWh from SoC and 250Ah * 51.2V nominal (~12.8 kWh)
	remKWh := round1((soc / 100.0) * (capAh * 51.2 / 1000.0))

	dev := &felicity.DeviceItem{
		SN:                 c.DeviceSN,
		Alias:              "Omoro Delta ORION",
		Model:              "Delta ORION TPS1020023A",
		Type:               "OG",
		TypeName:           "Delta DC Solar Power System",
		Status:             "NM",
		RatedPowerKW:       "6",
		Country:            "Uganda",
		TimeZone:           "UTC+03:00",
		PvPowerW:           totalPvPower,
		PvVoltageV:         round2(pvVolt),
		PvCurrentA:         round1(totalPvCurrent),
		LoadPowerW:         round1(pSys),
		LoadCurrentA:       round1(iLoad),
		LoadVoltageV:       round2(uSys),
		BatterySoc:         round1(soc),
		BatterySocValid:    okSoc,
		BatteryPowerW:      batPowerW,
		BatteryCurrentA:    batCurrentA,
		BatteryVoltageV:    round2(uSys),
		GridPowerW:         gridPowerW,
		GridVoltageV:       0.0,
		TemperatureC:       round1(tInt),
		CollectorSN:        "ORION-SW-V7.80B34",
		FirmwareVersion:    "V7.80B34",
		PlantName:          c.PlantName,
		PlantID:            "PLANT-OMORO-PREMIER",
		ID:                 "DELTA-ORION-OMORO",
		RemainingKWh:       remKWh,
		PvChannels:         pvChannels,
		CumulativeSolarKWh: round1(ePvc),
		CumulativeLoadKWh:  round2(eLoad),
		BatteryCapacityAh:  capAh,
		RemainingBackupMin: remBackupMin,
		GenRunHours:        genHours,
	}

	c.mu.Lock()
	c.lastDevice = dev
	c.lastFetch = time.Now()
	c.mu.Unlock()

	log.Printf("[Delta ORION] Live poll OK: PV=%.0fW (%.1fA), Load=%.0fW (%.1fA), Batt=%.0f%% (%.0fW / %.1fA), Usys=%.2fV",
		dev.PvPowerW, dev.PvCurrentA, dev.LoadPowerW, dev.LoadCurrentA, dev.BatterySoc, dev.BatteryPowerW, dev.BatteryCurrentA, dev.BatteryVoltageV)

	return dev, nil
}

// FetchMeasurementsCSVRows downloads on-device LOG_Measurements_*.csv files and returns rows with Year >= minYear.
func (c *Client) FetchMeasurementsCSVRows(minYear int) ([]CSVTelemetryRow, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()

	if minYear <= 0 {
		minYear = 2020
	}

	tocPath, _, err := c.loginSession()
	if err != nil {
		return nil, err
	}

	tocHTML, err := c.getString(tocPath)
	if err != nil {
		return nil, fmt.Errorf("fetch toc error: %w", err)
	}

	var logStatusURL string
	for _, m := range reTocLink.FindAllStringSubmatch(tocHTML, -1) {
		if len(m) >= 2 && strings.HasPrefix(m[1], "/controller/system/log/status") {
			logStatusURL = m[1]
			break
		}
	}
	if logStatusURL == "" {
		return nil, fmt.Errorf("log status URL not found in TOC")
	}

	logPageHTML, err := c.getString(logStatusURL)
	if err != nil {
		return nil, fmt.Errorf("fetch log status page error: %w", err)
	}

	mID := reHiddenID.FindStringSubmatch(logPageHTML)
	if len(mID) < 2 {
		return nil, fmt.Errorf("hidden form id not found on log status page")
	}

	filesHTML, err := c.postForm("/controller/system/log/status", url.Values{
		"id":                   {mID[1]},
		"dbID":                 {"0000_0000_0000"},
		"files_1014_1100_0003": {"Files"},
	})
	if err != nil {
		return nil, fmt.Errorf("post files manager error: %w", err)
	}

	matches := reGetFileCSV.FindAllStringSubmatch(filesHTML, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no LOG_Measurements CSV links found")
	}

	var allRows []CSVTelemetryRow
	seenFiles := make(map[string]bool)

	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		csvURL := m[1]
		if seenFiles[csvURL] {
			continue
		}
		seenFiles[csvURL] = true

		log.Printf("[Delta ORION] Downloading historical CSV log %s...", strings.SplitN(csvURL, "?", 2)[0])
		csvBody, err := c.getString(csvURL)
		if err != nil {
			log.Printf("[Delta ORION] Warning: failed to download %s: %v", csvURL, err)
			continue
		}

		fileRows := c.parseMeasurementCSV(csvBody, minYear)
		log.Printf("[Delta ORION] Parsed %d valid rows (year >= %d) from %s", len(fileRows), minYear, strings.SplitN(csvURL, "?", 2)[0])
		if len(fileRows) == 0 {
			// Files are ordered newest first (000020 -> 000011). Once a file has 0 rows >= minYear, older files are pre-RTC (2011/2012).
			break
		}
		allRows = append(allRows, fileRows...)
	}

	return allRows, nil
}

func (c *Client) parseMeasurementCSV(csvContent string, minYear int) []CSVTelemetryRow {
	var rows []CSVTelemetryRow
	scanner := bufio.NewScanner(strings.NewReader(csvContent))

	// Find header line starting with "Date/Time,"
	var header []string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "Date/Time,") {
			r := csv.NewReader(strings.NewReader(line))
			if h, err := r.Read(); err == nil {
				header = h
			}
			break
		}
	}
	if len(header) == 0 {
		return rows
	}

	colIdx := make(map[string]int)
	for i, col := range header {
		colIdx[strings.TrimSpace(col)] = i
	}

	idxDate, okDate := colIdx["Date/Time"]
	if !okDate {
		return rows
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) <= idxDate {
			continue
		}

		dtStr := strings.TrimSpace(fields[idxDate])
		tPoint, err := time.ParseInLocation("2006-01-02 15:04:05", dtStr, felicity.EATLocation)
		if err != nil || tPoint.Year() < minYear {
			continue
		}

		getField := func(name string) float64 {
			if idx, ok := colIdx[name]; ok && idx < len(fields) {
				if v, okV := parseDeltaFloat(fields[idx]); okV {
					return v
				}
			}
			return 0.0
		}

		iLoad := getField("ILoad [A]")
		iBatt := getField("Ibatt [A]")
		iRect := getField("Irect [A]")
		pRect := getField("Prect [W]")
		pSys := getField("Psys [W]")
		soc := getField("State of Charge [%]")
		uSys := getField("Usys [V]")
		if uSys <= 0 {
			uSys = 54.0
		}

		loadW := pSys
		if loadW <= 0 && iLoad > 0 {
			loadW = round1(iLoad * uSys)
		}

		// Kirchhoff DC bus balance: Ipvc + Irect = ILoad + Ibatt => Ipvc = max(0, ILoad + Ibatt - Irect)
		iPvc := math.Max(0.0, iLoad+iBatt-iRect)
		pvW := round1(iPvc * uSys)

		// Dashboard convention: negative BatteryPowerW = charging (Ibatt > 0), positive = discharging (Ibatt < 0)
		batW := round1(-1.0 * iBatt * uSys)
		gridW := math.Max(0.0, pRect)
		if gridW == 0 && iRect > 0 {
			gridW = round1(iRect * uSys)
		}

		rows = append(rows, CSVTelemetryRow{
			Time:          tPoint,
			DeviceSN:      c.DeviceSN,
			Alias:         "Omoro Delta ORION",
			PvPowerW:      pvW,
			LoadPowerW:    loadW,
			BatterySoc:    soc,
			BatteryPowerW: batW,
			GridPowerW:    gridW,
		})
	}

	return rows
}
