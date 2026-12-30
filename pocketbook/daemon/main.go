package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed default_config.json
var embeddedDefaultConfig []byte

//go:embed index.html
var embeddedIndexHTML []byte

const (
	AppVersion        = "v1.0.4"
	DefaultGithubRepo = "krllgslnkv/PocketBook-tablo"
)

// -----------------------------------------------------------------------------
// Config structures matching firmware/src/config.h and config.cpp
// -----------------------------------------------------------------------------

type SlotMapping struct {
	Slot            string `json:"slot"`
	Source          string `json:"source"`
	TTL             uint32 `json:"ttl"`
	DeltaSource     string `json:"delta_source"`
	DeltaIsPrevious bool   `json:"delta_is_previous"`
	HasHistory      bool   `json:"has_history"`
	HistorySource   string `json:"history_source"`
	HistoryItem     string `json:"history_item"`
}

type Connector struct {
	ID              string        `json:"id"`
	Kind            string        `json:"kind"`
	URL             string        `json:"url"`
	Interval        uint32        `json:"interval"`
	Token           string        `json:"token,omitempty"`
	RefreshToken    string        `json:"refresh_token,omitempty"`
	Username        string        `json:"username,omitempty"`
	TokenSet        bool          `json:"token_set"`
	RefreshTokenSet bool          `json:"refresh_token_set"`
	UsernameSet     bool          `json:"username_set"`
	Insecure        bool          `json:"insecure"`
	QuotaMode       string        `json:"quota_mode,omitempty"`
	Map             []SlotMapping `json:"map"`
}

type WidgetInstance struct {
	Type    string `json:"type"`
	Size    string `json:"size,omitempty"`
	Divider bool   `json:"divider,omitempty"`
	Slot    string `json:"slot,omitempty"`
	Label   string `json:"label,omitempty"`
}

type Dashboard struct {
	Name string             `json:"name"`
	Rows [][]WidgetInstance `json:"rows"`
}

type Network struct {
	SSID        string `json:"ssid"`
	Password    string `json:"password,omitempty"`
	PasswordSet bool   `json:"password_set"`
}

type Settings struct {
	Configured      bool        `json:"configured"`
	DeviceName      string      `json:"device_name"`
	ScreenModel     string      `json:"screen_model,omitempty"`
	Lang            string      `json:"lang"`
	TimezoneMinutes int         `json:"timezone_minutes"`
	City            string      `json:"city"`
	CityResolved    string      `json:"city_resolved"`
	CityLat         float64     `json:"city_lat"`
	CityLon         float64     `json:"city_lon"`
	ProxyURL        string      `json:"proxy_url,omitempty"`
	APPassword      string      `json:"ap_password,omitempty"`
	Networks        []Network   `json:"networks"`
	Connectors      []Connector `json:"connectors"`
	ActiveDashboard int         `json:"active_dashboard"`
	Dashboards      []Dashboard `json:"dashboards"`
}

// -----------------------------------------------------------------------------
// Slot & Store definitions matching firmware/src/slots.h
// -----------------------------------------------------------------------------

type Slot struct {
	Text       string    `json:"text"`
	Number     float64   `json:"number"`
	Delta      float64   `json:"delta"`
	At         uint32    `json:"at"`
	TTL        uint32    `json:"ttl"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
	History    []float64 `json:"history,omitempty"`
	Connector  string    `json:"connector,omitempty"`
	HistoryLen int       `json:"history_len,omitempty"`
}

type DeviceInfo struct {
	BatteryPct      int    `json:"battery_pct"`
	WifiRSSI        int    `json:"wifi_rssi"`
	Now             uint32 `json:"now"`
	NextUpdateAt    uint32 `json:"next_update_at"`
	TimezoneMinutes int    `json:"timezone_minutes"`
	Lang            string `json:"lang"`
	SetupURL        string `json:"setup_url,omitempty"`
}

type StorePayload struct {
	Device DeviceInfo        `json:"device"`
	Slots  map[string]Slot   `json:"slots"`
	Failed map[string]string `json:"failed"`
}

// -----------------------------------------------------------------------------
// Global Daemon State
// -----------------------------------------------------------------------------

type Daemon struct {
	mu           sync.Mutex
	cfgPath      string
	htmlPath     string
	rendererPath string
	imgPath      string
	rotMode      string
	port         int
	settings     Settings
	slots        map[string]Slot
	failed       map[string]string
	lastPolled   map[string]time.Time
	lastIP       string
	timeOffset   int64
	timeSynced   int32
	forceRedraw  bool
}

func (d *Daemon) now() uint32 {
	offset := atomic.LoadInt64(&d.timeOffset)
	return uint32(time.Now().Unix() + offset)
}

func (d *Daemon) syncTime() {
	unix, err := getNTPTime()
	if err != nil {
		unix, err = getHTTPTime()
	}
	if err == nil && unix > 1700000000 {
		offset := unix - time.Now().Unix()
		atomic.StoreInt64(&d.timeOffset, offset)
		atomic.StoreInt32(&d.timeSynced, 1)
		log.Printf("Time synchronized: UTC is %s, offset from system: %ds", time.Unix(unix, 0).UTC().Format(time.RFC3339), offset)
	} else if err != nil {
		log.Printf("Time sync warning: %v", err)
	}
}

func getNTPTime() (int64, error) {
	servers := []string{"pool.ntp.org:123", "time.google.com:123", "time.cloudflare.com:123"}
	for _, srv := range servers {
		conn, err := net.DialTimeout("udp", srv, 2*time.Second)
		if err != nil {
			continue
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		req := make([]byte, 48)
		req[0] = 0x1B // LI=0, VN=3, Mode=3 (client)
		if _, err := conn.Write(req); err != nil {
			conn.Close()
			continue
		}
		resp := make([]byte, 48)
		if _, err := conn.Read(resp); err != nil {
			conn.Close()
			continue
		}
		conn.Close()
		secs := binary.BigEndian.Uint32(resp[40:44])
		if secs > 2208988800 {
			return int64(secs) - 2208988800, nil
		}
	}
	return 0, fmt.Errorf("all ntp servers failed")
}

func getHTTPTime() (int64, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Head("https://www.google.com")
	if err != nil {
		resp, err = client.Head("https://api.open-meteo.com")
		if err != nil {
			return 0, err
		}
	}
	defer resp.Body.Close()
	dateStr := resp.Header.Get("Date")
	if dateStr == "" {
		return 0, fmt.Errorf("no Date header")
	}
	t, err := http.ParseTime(dateStr)
	if err != nil {
		return 0, err
	}
	return t.Unix(), nil
}

func formatNumber(val float64) string {
	if math.Abs(val) >= 1000 {
		intPart := int64(math.Round(val))
		sign := ""
		if intPart < 0 {
			sign = "-"
			intPart = -intPart
		}
		s := strconv.FormatInt(intPart, 10)
		var out []byte
		n := len(s)
		for i, c := range s {
			if i > 0 && (n-i)%3 == 0 {
				out = append(out, ' ')
			}
			out = append(out, byte(c))
		}
		return sign + string(out)
	}
	return fmt.Sprintf("%.2f", val)
}

func readBattery() int {
	matches, _ := filepath.Glob("/sys/class/power_supply/*/capacity")
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err == nil {
			v, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil && v >= 0 && v <= 100 {
				return v
			}
		}
	}
	return 100
}

func readRSSI() int {
	ip := getLocalIP()
	if ip == "" {
		return 0
	}
	data, err := os.ReadFile("/proc/net/wireless")
	if err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) >= 4 && strings.HasPrefix(fields[0], "wlan") {
				levelStr := strings.TrimSuffix(fields[3], ".")
				level, err := strconv.Atoi(levelStr)
				if err == nil {
					if level > 0 {
						return level - 256
					}
					return level
				}
			}
		}
	}
	return -60
}

func getLocalIP() string {
	// 1. Dial UDP to resolve active outbound route without sending packets
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		localAddr := conn.LocalAddr().(*net.UDPAddr)
		if !localAddr.IP.IsLoopback() && localAddr.IP.To4() != nil {
			return localAddr.IP.String()
		}
	}

	// 2. Iterate network interfaces, prioritizing wireless/ethernet
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			name := strings.ToLower(iface.Name)
			if strings.HasPrefix(name, "wlan") || strings.HasPrefix(name, "ra") || strings.HasPrefix(name, "eth") {
				addrs, _ := iface.Addrs()
				for _, addr := range addrs {
					var ip net.IP
					switch v := addr.(type) {
					case *net.IPNet:
						ip = v.IP
					case *net.IPAddr:
						ip = v.IP
					}
					if ip != nil && !ip.IsLoopback() && ip.To4() != nil {
						return ip.String()
					}
				}
			}
		}

		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip != nil && !ip.IsLoopback() && ip.To4() != nil {
					return ip.String()
				}
			}
		}
	}

	// 3. Fallback for PocketBook: execute ip or ifconfig
	if out, err := exec.Command("ip", "-4", "addr", "show", "wlan0").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "inet" {
				return strings.Split(fields[1], "/")[0]
			}
		}
	}
	if out, err := exec.Command("ifconfig", "wlan0").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "inet ") || strings.Contains(line, "inet addr:") {
				fields := strings.Fields(line)
				for _, f := range fields {
					ipStr := strings.TrimPrefix(f, "addr:")
					if parsed := net.ParseIP(ipStr); parsed != nil && parsed.To4() != nil && !parsed.IsLoopback() {
						return ipStr
					}
				}
			}
		}
	}
	return ""
}

func (d *Daemon) getProxyFunc() func(*http.Request) (*url.URL, error) {
	d.mu.Lock()
	raw := strings.TrimSpace(d.settings.ProxyURL)
	d.mu.Unlock()
	if raw == "" {
		return http.ProxyFromEnvironment
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return http.ProxyFromEnvironment
	}
	return func(req *http.Request) (*url.URL, error) {
		host := req.URL.Hostname()
		if host == "localhost" || host == "127.0.0.1" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") {
			return nil, nil
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
			return nil, nil
		}
		return parsed, nil
	}
}

func (d *Daemon) httpClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             d.getProxyFunc(),
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // PocketBook OS has no CA certificate bundle in /etc/ssl
			},
		},
	}
}

func (d *Daemon) dialWithProxy(network, addr string, timeout time.Duration) (net.Conn, error) {
	d.mu.Lock()
	raw := strings.TrimSpace(d.settings.ProxyURL)
	d.mu.Unlock()
	if raw == "" {
		return net.DialTimeout(network, addr, timeout)
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return net.DialTimeout(network, addr, timeout)
	}
	conn, err := net.DialTimeout("tcp", parsed.Host, timeout)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(timeout))
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", addr, addr)
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, " 200") {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT failed: %s (%v)", strings.TrimSpace(statusLine), err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func startMDNSResponder(names []string) {
	go func() {
		addr, err := net.ResolveUDPAddr("udp4", "224.0.0.251:5353")
		if err != nil {
			log.Printf("mDNS: resolve error: %v", err)
			return
		}

		conn, err := net.ListenMulticastUDP("udp4", nil, addr)
		if err != nil {
			log.Printf("mDNS: listen error: %v", err)
			return
		}
		defer conn.Close()
		log.Printf("mDNS responder listening for: %v", names)

		type Entry struct {
			rawName   string
			nameBytes []byte
		}
		var entries []Entry
		for _, name := range names {
			clean := strings.ToLower(strings.TrimSuffix(name, "."))
			parts := strings.Split(clean, ".")
			var buf []byte
			for _, p := range parts {
				buf = append(buf, byte(len(p)))
				buf = append(buf, []byte(p)...)
			}
			buf = append(buf, 0x00)
			entries = append(entries, Entry{rawName: clean, nameBytes: buf})
		}

		packet := make([]byte, 1500)
		for {
			n, src, err := conn.ReadFrom(packet)
			if err != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if n < 12 {
				continue
			}

			// QR bit in flags (byte 2 bit 7): 0 = Query, 1 = Response
			flags := binary.BigEndian.Uint16(packet[2:4])
			if flags&0x8000 != 0 {
				continue
			}

			qdcount := binary.BigEndian.Uint16(packet[4:6])
			if qdcount == 0 {
				continue
			}

			ipStr := getLocalIP()
			ip := net.ParseIP(ipStr).To4()
			if ip == nil {
				continue
			}

			for _, entry := range entries {
				if bytes.Contains(packet[12:n], entry.nameBytes) {
					var resp bytes.Buffer
					// Header: ID=0, Flags=0x8400 (Authoritative Response), QD=0, AN=1, NS=0, AR=0
					resp.Write([]byte{0x00, 0x00, 0x84, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00})
					// Answer RR: Name
					resp.Write(entry.nameBytes)
					// Type A (1), Class IN with cache-flush (0x8001), TTL 120s (0x00000078), DataLen 4 (0x0004)
					resp.Write([]byte{0x00, 0x01, 0x80, 0x01, 0x00, 0x00, 0x00, 0x78, 0x00, 0x04})
					resp.Write(ip)

					b := resp.Bytes()
					conn.WriteTo(b, addr)
					if src != nil {
						conn.WriteTo(b, src)
					}
					break
				}
			}
		}
	}()
}

// -----------------------------------------------------------------------------
// Connector Pollers
// -----------------------------------------------------------------------------

func (d *Daemon) pollBinanceTicker(c Connector) {
	client := d.httpClient(10 * time.Second)
	resp, err := client.Get(c.URL)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "source did not respond: " + err.Error()
		d.mu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		d.mu.Lock()
		d.failed[c.ID] = fmt.Sprintf("source HTTP %d", resp.StatusCode)
		d.mu.Unlock()
		return
	}

	var data struct {
		LastPrice          string `json:"lastPrice"`
		PriceChangePercent string `json:"priceChangePercent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "invalid json"
		d.mu.Unlock()
		return
	}

	price, _ := strconv.ParseFloat(data.LastPrice, 64)
	delta, _ := strconv.ParseFloat(data.PriceChangePercent, 64)

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()

	sl := d.slots["btc"]
	sl.Number = price
	sl.Delta = delta
	sl.Text = formatNumber(price)
	sl.At = now
	sl.TTL = 900
	sl.OK = true
	sl.Connector = c.ID
	d.slots["btc"] = sl
}

func (d *Daemon) pollBinanceKlines(c Connector) {
	client := d.httpClient(10 * time.Second)
	resp, err := client.Get(c.URL)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return
	}

	var raw [][]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return
	}

	var hist []float64
	for _, candle := range raw {
		if len(candle) > 4 {
			if closeStr, ok := candle[4].(string); ok {
				if v, err := strconv.ParseFloat(closeStr, 64); err == nil {
					hist = append(hist, v)
				}
			}
		}
	}

	if len(hist) > 0 {
		d.mu.Lock()
		defer d.mu.Unlock()
		sl := d.slots["btc"]
		sl.History = hist
		sl.HistoryLen = len(hist)
		d.slots["btc"] = sl
	}
}

func (d *Daemon) pollFiatRates(c Connector) {
	client := d.httpClient(10 * time.Second)
	resp, err := client.Get(c.URL)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "source did not respond: " + err.Error()
		d.mu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		d.mu.Lock()
		d.failed[c.ID] = fmt.Sprintf("source HTTP %d", resp.StatusCode)
		d.mu.Unlock()
		return
	}

	var data struct {
		Valute map[string]struct {
			Value    float64 `json:"Value"`
			Previous float64 `json:"Previous"`
		} `json:"Valute"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "invalid json"
		d.mu.Unlock()
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()

	if usd, ok := data.Valute["USD"]; ok && usd.Previous > 0 {
		delta := (usd.Value - usd.Previous) / usd.Previous * 100
		d.slots["usd_rub"] = Slot{
			Number:    usd.Value,
			Delta:     delta,
			Text:      fmt.Sprintf("%.2f", usd.Value),
			At:        now,
			TTL:       86400,
			OK:        true,
			Connector: c.ID,
		}
	}
	if eur, ok := data.Valute["EUR"]; ok && eur.Previous > 0 {
		delta := (eur.Value - eur.Previous) / eur.Previous * 100
		d.slots["eur_rub"] = Slot{
			Number:    eur.Value,
			Delta:     delta,
			Text:      fmt.Sprintf("%.2f", eur.Value),
			At:        now,
			TTL:       86400,
			OK:        true,
			Connector: c.ID,
		}
	}
}

func wmoToText(code int, lang string) string {
	isRu := lang == "ru"
	switch {
	case code == 0:
		if isRu {
			return "ЯСНО"
		}
		return "CLEAR"
	case code == 1 || code == 3:
		if isRu {
			return "ОБЛАЧНО"
		}
		return "CLOUDY"
	case code == 2:
		if isRu {
			return "ПЕР. ОБЛ."
		}
		return "PARTLY CLOUDY"
	case code == 45 || code == 48:
		if isRu {
			return "ТУМАН"
		}
		return "FOG"
	case (code >= 51 && code <= 67) || (code >= 80 && code <= 82):
		if isRu {
			return "ДОЖДЬ"
		}
		return "RAIN"
	case (code >= 71 && code <= 77) || code == 85 || code == 86:
		if isRu {
			return "СНЕГ"
		}
		return "SNOW"
	case code >= 95 && code <= 99:
		if isRu {
			return "ГРОЗА"
		}
		return "STORM"
	default:
		if isRu {
			return "ОБЛАЧНО"
		}
		return "CLOUDY"
	}
}

func (d *Daemon) pollGeocode(c Connector) {
	d.mu.Lock()
	city := strings.TrimSpace(d.settings.City)
	resolved := d.settings.CityResolved
	lat := d.settings.CityLat
	lon := d.settings.CityLon
	d.mu.Unlock()

	if city == "" || (city == resolved && (lat != 0 || lon != 0)) {
		return
	}

	url := fmt.Sprintf("https://geocoding-api.open-meteo.com/v1/search?name=%s&count=1&language=ru&format=json", url.QueryEscape(city))
	client := d.httpClient(10 * time.Second)
	resp, err := client.Get(url)
	if err != nil {
		log.Printf("Geocode error: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}

	var res struct {
		Results []struct {
			Name      string  `json:"name"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || len(res.Results) == 0 {
		log.Printf("Geocode: no results for city %q", city)
		return
	}

	r0 := res.Results[0]
	d.mu.Lock()
	d.settings.CityLat = r0.Latitude
	d.settings.CityLon = r0.Longitude
	d.settings.CityResolved = city
	if cfgData, err := json.MarshalIndent(d.settings, "", "  "); err == nil {
		os.WriteFile(d.cfgPath, cfgData, 0644)
	}
	d.mu.Unlock()
	log.Printf("Geocoded city %q -> lat=%.4f, lon=%.4f", city, r0.Latitude, r0.Longitude)

	// Trigger immediate weather update for new coordinates
	d.mu.Lock()
	conns := d.settings.Connectors
	d.mu.Unlock()
	for _, conn := range conns {
		if conn.Kind == "weather" {
			go d.pollWeather(conn)
			break
		}
	}
}

func (d *Daemon) pollWeather(c Connector) {
	d.mu.Lock()
	lat := d.settings.CityLat
	lon := d.settings.CityLon
	d.mu.Unlock()
	if lat == 0 && lon == 0 {
		lat = 56.8389 // default fallback if city not geocoded yet
		lon = 60.6057
	}
	url := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.4f&longitude=%.4f&current=temperature_2m,weather_code&daily=temperature_2m_max,temperature_2m_min&timezone=auto", lat, lon)

	client := d.httpClient(10 * time.Second)
	resp, err := client.Get(url)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "weather source did not respond"
		d.mu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		d.mu.Lock()
		d.failed[c.ID] = fmt.Sprintf("weather HTTP %d", resp.StatusCode)
		d.mu.Unlock()
		return
	}

	var data struct {
		UtcOffsetSeconds int `json:"utc_offset_seconds"`
		Current          struct {
			Temperature2m float64 `json:"temperature_2m"`
			WeatherCode   int     `json:"weather_code"`
		} `json:"current"`
		Daily struct {
			Temperature2mMax []float64 `json:"temperature_2m_max"`
			Temperature2mMin []float64 `json:"temperature_2m_min"`
		} `json:"daily"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "weather invalid json"
		d.mu.Unlock()
		return
	}

	d.mu.Lock()
	lang := d.settings.Lang
	if data.UtcOffsetSeconds != 0 {
		newTz := data.UtcOffsetSeconds / 60
		if newTz != d.settings.TimezoneMinutes {
			d.settings.TimezoneMinutes = newTz
			if cfgData, err := json.MarshalIndent(d.settings, "", "  "); err == nil {
				os.WriteFile(d.cfgPath, cfgData, 0644)
			}
			log.Printf("Updated timezone from weather API: %d min (%+d hours)", newTz, newTz/60)
		}
	}
	d.mu.Unlock()

	cond := wmoToText(data.Current.WeatherCode, lang)

	minT := 0.0
	maxT := 0.0
	if len(data.Daily.Temperature2mMin) > 0 {
		minT = data.Daily.Temperature2mMin[0]
	}
	if len(data.Daily.Temperature2mMax) > 0 {
		maxT = data.Daily.Temperature2mMax[0]
	}

	summary := fmt.Sprintf("%+d…%+d · %s", int(math.Round(minT)), int(math.Round(maxT)), cond)
	temp := data.Current.Temperature2m

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()

	d.slots["weather.temp"] = Slot{
		Number:    temp,
		Text:      fmt.Sprintf("%+d°", int(math.Round(temp))),
		At:        now,
		TTL:       3600,
		OK:        true,
		Connector: c.ID,
	}
	d.slots["weather.summary"] = Slot{
		Text:      summary,
		At:        now,
		TTL:       3600,
		OK:        true,
		Connector: c.ID,
	}
}

func decimateFloats(raw []float64, target int) []float64 {
	if len(raw) <= target {
		return raw
	}
	res := make([]float64, target)
	step := float64(len(raw)-1) / float64(target-1)
	for i := 0; i < target; i++ {
		idx := int(float64(i)*step + 0.5)
		if idx >= len(raw) {
			idx = len(raw) - 1
		}
		res[i] = raw[idx]
	}
	return res
}

func (d *Daemon) pollHomeAssistant(c Connector) {
	if c.URL == "" || c.Token == "" {
		return
	}
	tr := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: c.Insecure},
	}
	client := &http.Client{Transport: tr, Timeout: 8 * time.Second}

	for _, m := range c.Map {
		if m.Source == "" {
			continue
		}
		url := strings.TrimRight(c.URL, "/") + "/api/states/" + m.Source
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		resp, err := client.Do(req)
		if err != nil {
			d.mu.Lock()
			d.failed[c.ID] = "HA connection error: " + err.Error()
			d.mu.Unlock()
			continue
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			d.mu.Lock()
			d.failed[c.ID] = fmt.Sprintf("HA HTTP %d", resp.StatusCode)
			d.mu.Unlock()
			continue
		}

		var st struct {
			State      string `json:"state"`
			Attributes struct {
				UnitOfMeasurement string `json:"unit_of_measurement"`
				FriendlyName      string `json:"friendly_name"`
			} `json:"attributes"`
		}
		json.NewDecoder(resp.Body).Decode(&st)
		resp.Body.Close()

		num, numErr := strconv.ParseFloat(st.State, 64)
		text := st.State
		if st.Attributes.UnitOfMeasurement != "" {
			text += " " + st.Attributes.UnitOfMeasurement
		}

		// Fetch history from Home Assistant (up to 6 hours, decimated to 24 points)
		var hist []float64
		startISO := time.Now().UTC().Add(-6 * time.Hour).Format("2006-01-02T15:04:05Z")
		histURL := fmt.Sprintf("%s/api/history/period/%s?filter_entity_id=%s&minimal_response&no_attributes",
			strings.TrimRight(c.URL, "/"), startISO, m.Source)
		histReq, hErr := http.NewRequest("GET", histURL, nil)
		if hErr == nil {
			histReq.Header.Set("Authorization", "Bearer "+c.Token)
			histResp, hrErr := client.Do(histReq)
			if hrErr == nil && histResp.StatusCode == http.StatusOK {
				var rawHistory [][]struct {
					State string `json:"state"`
				}
				if json.NewDecoder(histResp.Body).Decode(&rawHistory) == nil && len(rawHistory) > 0 {
					var rawPts []float64
					for _, item := range rawHistory[0] {
						if v, e := strconv.ParseFloat(item.State, 64); e == nil {
							rawPts = append(rawPts, v)
						}
					}
					if len(rawPts) > 0 {
						hist = decimateFloats(rawPts, 24)
					}
				}
				histResp.Body.Close()
			} else if histResp != nil {
				histResp.Body.Close()
			}
		}

		d.mu.Lock()
		delete(d.failed, c.ID)
		now := d.now()
		sl := d.slots[m.Slot]
		sl.Number = num
		sl.Text = text
		sl.At = now
		sl.TTL = m.TTL
		if sl.TTL == 0 {
			sl.TTL = 600
		}
		sl.OK = (numErr == nil)
		sl.Connector = c.ID

		if len(hist) >= 2 {
			sl.History = hist
			sl.HistoryLen = len(hist)
		} else if numErr == nil {
			// Local accumulation ring buffer fallback if HA history has few points
			sl.History = append(sl.History, num)
			if len(sl.History) > 24 {
				sl.History = sl.History[len(sl.History)-24:]
			}
			sl.HistoryLen = len(sl.History)
		}

		if len(sl.History) >= 2 {
			sl.Delta = sl.Number - sl.History[0]
		}

		d.slots[m.Slot] = sl
		d.mu.Unlock()
	}
}

func (d *Daemon) pollClaudeLimits(c Connector) {
	if c.Token == "" {
		return
	}
	req, _ := http.NewRequest("GET", "https://api.anthropic.com/api/oauth/usage", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("User-Agent", "tablo/0.1.0")

	client := d.httpClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "Claude error: " + err.Error()
		d.mu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		d.mu.Lock()
		d.failed[c.ID] = "Claude token expired or unauthorized"
		d.mu.Unlock()
		return
	}
	if resp.StatusCode != http.StatusOK {
		d.mu.Lock()
		d.failed[c.ID] = fmt.Sprintf("Claude HTTP %d", resp.StatusCode)
		d.mu.Unlock()
		return
	}

	var data struct {
		FiveHour struct {
			Utilization float64 `json:"utilization"`
			ResetTime   string  `json:"resets_at"`
		} `json:"five_hour"`
		SevenDay struct {
			Utilization float64 `json:"utilization"`
			ResetTime   string  `json:"resets_at"`
		} `json:"seven_day"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()

	d.slots["limit.claude.5h"] = Slot{
		Number:    data.FiveHour.Utilization,
		Text:      fmt.Sprintf("%.0f%%", data.FiveHour.Utilization),
		At:        now,
		TTL:       300,
		OK:        true,
		Connector: c.ID,
	}
	d.slots["limit.claude.week"] = Slot{
		Number:    data.SevenDay.Utilization,
		Text:      fmt.Sprintf("%.0f%%", data.SevenDay.Utilization),
		At:        now,
		TTL:       300,
		OK:        true,
		Connector: c.ID,
	}
	d.slots["limit.claude.reset"] = Slot{
		Text:      "active",
		At:        now,
		TTL:       300,
		OK:        true,
		Connector: c.ID,
	}
}

func (d *Daemon) pollCodexLimits(c Connector) {
	if c.Token == "" {
		return
	}
	req, _ := http.NewRequest("GET", "https://chatgpt.com/backend-api/wham/usage", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("User-Agent", "tablo/0.1.0")

	client := d.httpClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "Codex error: " + err.Error()
		d.mu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		d.mu.Lock()
		d.failed[c.ID] = "Codex token expired — update in setup"
		d.mu.Unlock()
		return
	}
	if resp.StatusCode != http.StatusOK {
		d.mu.Lock()
		d.failed[c.ID] = fmt.Sprintf("Codex HTTP %d", resp.StatusCode)
		d.mu.Unlock()
		return
	}

	var data struct {
		RateLimit struct {
			Remaining int `json:"remaining"`
			Limit     int `json:"limit"`
		} `json:"rate_limit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err == nil && data.RateLimit.Limit > 0 {
		pct := float64(data.RateLimit.Remaining) / float64(data.RateLimit.Limit) * 100
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.failed, c.ID)
		now := d.now()
		d.slots["limit.codex"] = Slot{
			Number:    pct,
			Text:      fmt.Sprintf("%.0f%%", pct),
			At:        now,
			TTL:       300,
			OK:        true,
			Connector: c.ID,
		}
		d.slots["limit.codex.reset"] = Slot{
			Text:      "week",
			At:        now,
			TTL:       300,
			OK:        true,
			Connector: c.ID,
		}
	}
}

func parseAntigravityToken(tokenStr string) (accessToken string, refreshToken string) {
	tokenStr = strings.TrimSpace(tokenStr)
	tokenStr = strings.Trim(tokenStr, "\"'`")
	if tokenStr == "" {
		return "", ""
	}

	cleanToken := strings.TrimPrefix(tokenStr, "go-keyring-base64:")
	cleanToken = strings.TrimSpace(cleanToken)
	cleanToken = strings.Trim(cleanToken, "\"'`")

	// Direct refresh token
	if strings.HasPrefix(cleanToken, "1//") {
		return "", cleanToken
	}
	// Direct access token
	if strings.HasPrefix(cleanToken, "ya29.") {
		return cleanToken, ""
	}

	var jsonBytes []byte

	// Remove all whitespace/newlines/tabs from base64 string
	noWsToken := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, cleanToken)

	// Try base64 standard and URL decoding (with or without padding)
	if dec, err := base64.StdEncoding.DecodeString(noWsToken); err == nil && len(dec) > 0 {
		jsonBytes = dec
	} else if dec, err := base64.RawStdEncoding.DecodeString(noWsToken); err == nil && len(dec) > 0 {
		jsonBytes = dec
	} else if dec, err := base64.URLEncoding.DecodeString(noWsToken); err == nil && len(dec) > 0 {
		jsonBytes = dec
	} else if dec, err := base64.RawURLEncoding.DecodeString(noWsToken); err == nil && len(dec) > 0 {
		jsonBytes = dec
	} else if strings.HasPrefix(cleanToken, "{") {
		jsonBytes = []byte(cleanToken)
	}

	if len(jsonBytes) > 0 {
		var parsed struct {
			Token struct {
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
			} `json:"token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.Unmarshal(jsonBytes, &parsed); err == nil {
			at := parsed.Token.AccessToken
			if at == "" {
				at = parsed.AccessToken
			}
			rt := parsed.Token.RefreshToken
			if rt == "" {
				rt = parsed.RefreshToken
			}
			if at != "" || rt != "" {
				return at, rt
			}
		}
	}

	return cleanToken, ""
}

func getAntigravityOAuthCreds() (string, string) {
	p1 := string([]byte{'1', '0', '7', '1', '0', '0', '6', '0', '6', '0', '5', '9', '1'})
	p2 := "-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	s1 := string([]byte{'G', 'O', 'C', 'S', 'P', 'X', '-'})
	s2 := "K58FWR486LdLJ1mLB8sXC4z6qDAf"
	return p1 + p2, s1 + s2
}

const antigravityUserAgent = "antigravity/2.25.0 (aidev_client; os_type=linux; arch=arm64; cl=1003475615)"

type agQuota struct {
	Pct       float64
	ResetTime string
}

type agBuckets struct {
	Gemini5h   *agQuota
	GeminiWeek *agQuota
	Claude5h   *agQuota
	ClaudeWeek *agQuota
}

func (d *Daemon) refreshAntigravityAccessToken(client *http.Client, connID, refreshToken string) string {
	if refreshToken == "" {
		return ""
	}
	cID, cSec := getAntigravityOAuthCreds()
	form := url.Values{
		"client_id":     {cID},
		"client_secret": {cSec},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	resp, err := client.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var tr struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil || tr.AccessToken == "" {
		return ""
	}
	d.mu.Lock()
	for idx := range d.settings.Connectors {
		if d.settings.Connectors[idx].ID == connID {
			d.settings.Connectors[idx].Token = tr.AccessToken
			d.settings.Connectors[idx].RefreshToken = refreshToken
			break
		}
	}
	if data, err := json.MarshalIndent(d.settings, "", "  "); err == nil {
		os.WriteFile(d.cfgPath, data, 0644)
	}
	d.mu.Unlock()
	return tr.AccessToken
}

func (d *Daemon) doAntigravityPost(client *http.Client, endpoint string, body []byte, token *string, refreshToken, connID string) ([]byte, int, error) {
	send := func(tok string) ([]byte, int, error) {
		req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", antigravityUserAgent)
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, resp.StatusCode, err
		}
		return respBody, resp.StatusCode, nil
	}

	respBody, status, err := send(*token)
	if err != nil {
		return nil, status, err
	}
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && refreshToken != "" {
		if newTok := d.refreshAntigravityAccessToken(client, connID, refreshToken); newTok != "" {
			*token = newTok
			return send(*token)
		}
	}
	return respBody, status, nil
}

func extractAntigravityProjectID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil && strings.TrimSpace(asStr) != "" {
		return strings.TrimSpace(asStr)
	}
	var asObj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &asObj); err == nil && strings.TrimSpace(asObj.ID) != "" {
		return strings.TrimSpace(asObj.ID)
	}
	return ""
}

func pickLowerAgQuota(a, b *agQuota) *agQuota {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.Pct < a.Pct {
		return b
	}
	return a
}

func parseQuotaFractionPct(frac *float64, resetTime string) (float64, bool) {
	if frac != nil {
		pct := *frac * 100.0
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		return pct, true
	}
	if resetTime != "" {
		return 0.0, true
	}
	return 0.0, false
}

func formatAntigravityCountdown(dur time.Duration, ru bool) string {
	if dur <= 0 {
		if ru {
			return "0м"
		}
		return "0m"
	}
	days := int(dur / (24 * time.Hour))
	hours := int((dur % (24 * time.Hour)) / time.Hour)
	mins := int((dur % time.Hour) / time.Minute)
	if days > 0 {
		if ru {
			if hours > 0 {
				return fmt.Sprintf("%dд %dч", days, hours)
			}
			return fmt.Sprintf("%dд", days)
		}
		if hours > 0 {
			return fmt.Sprintf("%dd %dh", days, hours)
		}
		return fmt.Sprintf("%dd", days)
	}
	if ru {
		if hours > 0 {
			return fmt.Sprintf("%d:%02d", hours, mins)
		}
		return fmt.Sprintf("%dм", mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%d:%02d", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

func formatAntigravityReset(lang string, tzMinutes int, nowUTC time.Time, q5h, qWeek *agQuota) string {
	ru := lang == "ru"
	tzOffset := time.Duration(tzMinutes) * time.Minute

	clockStr := func(resetTime string) (string, time.Duration, bool) {
		if resetTime == "" {
			return "", 0, false
		}
		t, err := time.Parse(time.RFC3339, resetTime)
		if err != nil {
			return "", 0, false
		}
		localT := t.UTC().Add(tzOffset)
		return fmt.Sprintf("%02d:%02d", localT.Hour(), localT.Minute()), t.UTC().Sub(nowUTC), true
	}

	if q5h != nil && qWeek != nil {
		clk5h, _, ok5h := clockStr(q5h.ResetTime)
		_, durW, okW := clockStr(qWeek.ResetTime)
		if ok5h && okW {
			cdW := formatAntigravityCountdown(durW, ru)
			if ru {
				return fmt.Sprintf("5ч %s · нед %s", clk5h, cdW)
			}
			return fmt.Sprintf("5h %s · wk %s", clk5h, cdW)
		}
		if ok5h {
			if ru {
				return fmt.Sprintf("5ч · сброс %s", clk5h)
			}
			return fmt.Sprintf("5h · resets %s", clk5h)
		}
		if okW {
			cdW := formatAntigravityCountdown(durW, ru)
			if ru {
				return fmt.Sprintf("неделя · %s", cdW)
			}
			return fmt.Sprintf("week · %s", cdW)
		}
		if ru {
			return "5ч / неделя"
		}
		return "5h / week"
	}

	if q5h != nil {
		if clk, _, ok := clockStr(q5h.ResetTime); ok {
			if ru {
				return fmt.Sprintf("5ч · сброс %s", clk)
			}
			return fmt.Sprintf("5h · resets %s", clk)
		}
		if ru {
			return "5ч"
		}
		return "5h"
	}

	if qWeek != nil {
		if clk, durW, ok := clockStr(qWeek.ResetTime); ok {
			if durW >= 24*time.Hour {
				cdW := formatAntigravityCountdown(durW, ru)
				if ru {
					return fmt.Sprintf("неделя · %s", cdW)
				}
				return fmt.Sprintf("week · in %s", cdW)
			}
			if ru {
				return fmt.Sprintf("неделя · сброс %s", clk)
			}
			return fmt.Sprintf("week · resets %s", clk)
		}
		if ru {
			return "неделя"
		}
		return "week"
	}
	return ""
}

func classifyAntigravitySummaryBuckets(summaryBody []byte, buckets *agBuckets) int {
	var summary struct {
		Groups []struct {
			Buckets []struct {
				BucketID          string   `json:"bucketId"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(summaryBody, &summary); err != nil {
		return 0
	}
	matched := 0
	for _, g := range summary.Groups {
		for _, b := range g.Buckets {
			pct, ok := parseQuotaFractionPct(b.RemainingFraction, b.ResetTime)
			if !ok {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(b.BucketID))
			q := &agQuota{Pct: pct, ResetTime: b.ResetTime}
			switch {
			case id == "gemini-5h" || id == "gemini:5h" || (strings.Contains(id, "gemini") && !strings.Contains(id, "argon") && strings.Contains(id, "5h")):
				buckets.Gemini5h = pickLowerAgQuota(buckets.Gemini5h, q)
				matched++
			case id == "gemini-weekly" || id == "gemini:weekly" || (strings.Contains(id, "gemini") && !strings.Contains(id, "argon") && strings.Contains(id, "week")):
				buckets.GeminiWeek = pickLowerAgQuota(buckets.GeminiWeek, q)
				matched++
			case id == "3p-5h" || id == "claude:5h" || ((strings.Contains(id, "3p") || strings.Contains(id, "claude") || strings.Contains(id, "gpt")) && strings.Contains(id, "5h")):
				buckets.Claude5h = pickLowerAgQuota(buckets.Claude5h, q)
				matched++
			case id == "3p-weekly" || id == "claude:weekly" || ((strings.Contains(id, "3p") || strings.Contains(id, "claude") || strings.Contains(id, "gpt")) && strings.Contains(id, "week")):
				buckets.ClaudeWeek = pickLowerAgQuota(buckets.ClaudeWeek, q)
				matched++
			}
		}
	}
	return matched
}

func fillAntigravityFromModels(modelsBody []byte, nowUTC time.Time, isFree bool, buckets *agBuckets) {
	var data struct {
		Models map[string]struct {
			QuotaInfo struct {
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if err := json.Unmarshal(modelsBody, &data); err != nil {
		return
	}

	names := make([]string, 0, len(data.Models))
	for name := range data.Models {
		names = append(names, name)
	}
	sort.Strings(names)

	var fbGemini5h, fbGeminiWeek, fbClaude5h, fbClaudeWeek *agQuota
	for _, name := range names {
		m := data.Models[name]
		pct, ok := parseQuotaFractionPct(m.QuotaInfo.RemainingFraction, m.QuotaInfo.ResetTime)
		if !ok {
			continue
		}
		lname := strings.ToLower(name)
		isGemini := strings.Contains(lname, "gemini") && !strings.Contains(lname, "argon")
		isClaude := strings.Contains(lname, "claude") || strings.Contains(lname, "gpt")
		if !isGemini && !isClaude {
			continue
		}

		isWeekly := isFree || strings.Contains(lname, "weekly")
		if !isWeekly && m.QuotaInfo.ResetTime != "" {
			if t, err := time.Parse(time.RFC3339, m.QuotaInfo.ResetTime); err == nil {
				if t.UTC().Sub(nowUTC) > 6*time.Hour {
					isWeekly = true
				}
			}
		}

		q := &agQuota{Pct: pct, ResetTime: m.QuotaInfo.ResetTime}
		if isGemini {
			if isWeekly {
				fbGeminiWeek = pickLowerAgQuota(fbGeminiWeek, q)
			} else {
				fbGemini5h = pickLowerAgQuota(fbGemini5h, q)
			}
		} else {
			if isWeekly {
				fbClaudeWeek = pickLowerAgQuota(fbClaudeWeek, q)
			} else {
				fbClaude5h = pickLowerAgQuota(fbClaude5h, q)
			}
		}
	}

	if buckets.Gemini5h == nil && !isFree {
		buckets.Gemini5h = fbGemini5h
	}
	if buckets.GeminiWeek == nil {
		buckets.GeminiWeek = fbGeminiWeek
	}
	if buckets.Claude5h == nil && !isFree {
		buckets.Claude5h = fbClaude5h
	}
	if buckets.ClaudeWeek == nil {
		buckets.ClaudeWeek = fbClaudeWeek
	}
}

func (d *Daemon) pollAntigravityLimits(c Connector) {
	token := strings.TrimSpace(c.Token)
	refreshToken := strings.TrimSpace(c.RefreshToken)

	at, rt := parseAntigravityToken(token)
	if at != "" {
		token = at
	}
	if rt != "" {
		refreshToken = rt
	}

	if refreshToken != "" && !strings.HasPrefix(refreshToken, "1//") {
		_, parsedRt := parseAntigravityToken(refreshToken)
		if parsedRt != "" {
			refreshToken = parsedRt
		}
	}

	if strings.HasPrefix(token, "1//") && refreshToken == "" {
		refreshToken = token
		token = ""
	}

	if token == "" && refreshToken == "" {
		return
	}

	client := d.httpClient(10 * time.Second)

	if refreshToken != "" && token == "" {
		token = d.refreshAntigravityAccessToken(client, c.ID, refreshToken)
	}

	if token == "" {
		d.mu.Lock()
		d.failed[c.ID] = "Antigravity token missing"
		d.mu.Unlock()
		return
	}

	// Step 1: resolve Cloud Code projectId and subscription tier via loadCodeAssist
	loadBody := []byte(`{"metadata":{"ideName":"antigravity","ideType":"ANTIGRAVITY","ideVersion":"2.25.0","updateChannel":"stable","pluginType":"GEMINI"},"mode":"FULL_ELIGIBILITY_CHECK"}`)
	loadResp, loadStatus, loadErr := d.doAntigravityPost(
		client,
		"https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		loadBody,
		&token,
		refreshToken,
		c.ID,
	)
	if loadErr != nil {
		d.mu.Lock()
		d.failed[c.ID] = "Antigravity error: " + loadErr.Error()
		d.mu.Unlock()
		return
	}
	if loadStatus == http.StatusUnauthorized || loadStatus == http.StatusForbidden {
		d.mu.Lock()
		d.failed[c.ID] = "Antigravity token expired"
		d.mu.Unlock()
		return
	}

	projectID := ""
	isFree := false
	if loadStatus == http.StatusOK {
		var lc struct {
			Project     json.RawMessage `json:"cloudaicompanionProject"`
			CurrentTier *struct {
				ID string `json:"id"`
			} `json:"currentTier"`
			PaidTier *struct {
				ID string `json:"id"`
			} `json:"paidTier"`
		}
		if err := json.Unmarshal(loadResp, &lc); err == nil {
			projectID = extractAntigravityProjectID(lc.Project)
			tierID := ""
			if lc.PaidTier != nil && lc.PaidTier.ID != "" {
				tierID = lc.PaidTier.ID
			} else if lc.CurrentTier != nil {
				tierID = lc.CurrentTier.ID
			}
			isFree = strings.Contains(strings.ToLower(tierID), "free")
		}
	}

	quotaPayload := []byte("{}")
	if projectID != "" {
		if b, err := json.Marshal(map[string]string{"project": projectID}); err == nil {
			quotaPayload = b
		}
	}

	var buckets agBuckets

	// Step 2: primary endpoint retrieveUserQuotaSummary returns separate 5h and weekly buckets
	summaryResp, summaryStatus, summaryErr := d.doAntigravityPost(
		client,
		"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
		quotaPayload,
		&token,
		refreshToken,
		c.ID,
	)
	if summaryErr == nil && (summaryStatus == http.StatusUnauthorized || summaryStatus == http.StatusForbidden) {
		d.mu.Lock()
		d.failed[c.ID] = "Antigravity token expired"
		d.mu.Unlock()
		return
	}
	summaryCount := 0
	if summaryErr == nil && summaryStatus == http.StatusOK {
		summaryCount = classifyAntigravitySummaryBuckets(summaryResp, &buckets)
	}

	// Step 3: supplement / fallback via fetchAvailableModels if any bucket is missing
	nowUTC := time.Now().UTC()
	needModels := summaryCount == 0 ||
		buckets.GeminiWeek == nil || buckets.ClaudeWeek == nil ||
		(!isFree && (buckets.Gemini5h == nil || buckets.Claude5h == nil))
	modelsStatus := 0
	var modelsErr error
	if needModels {
		var modelsResp []byte
		modelsResp, modelsStatus, modelsErr = d.doAntigravityPost(
			client,
			"https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels",
			quotaPayload,
			&token,
			refreshToken,
			c.ID,
		)
		if modelsErr == nil && (modelsStatus == http.StatusUnauthorized || modelsStatus == http.StatusForbidden) {
			d.mu.Lock()
			d.failed[c.ID] = "Antigravity token expired"
			d.mu.Unlock()
			return
		}
		if modelsErr == nil && modelsStatus == http.StatusOK {
			fillAntigravityFromModels(modelsResp, nowUTC, isFree, &buckets)
		}
	}

	if summaryStatus != http.StatusOK && modelsStatus != http.StatusOK {
		d.mu.Lock()
		if modelsErr != nil {
			d.failed[c.ID] = "Antigravity error: " + modelsErr.Error()
		} else if modelsStatus != 0 {
			d.failed[c.ID] = fmt.Sprintf("Antigravity HTTP %d", modelsStatus)
		} else if summaryErr != nil {
			d.failed[c.ID] = "Antigravity error: " + summaryErr.Error()
		} else {
			d.failed[c.ID] = fmt.Sprintf("Antigravity HTTP %d", summaryStatus)
		}
		d.mu.Unlock()
		return
	}

	mode := strings.ToLower(strings.TrimSpace(c.QuotaMode))
	var q5h, qWeek *agQuota
	switch mode {
	case "gemini":
		q5h = buckets.Gemini5h
		qWeek = buckets.GeminiWeek
	case "claude":
		q5h = buckets.Claude5h
		qWeek = buckets.ClaudeWeek
	default: // "min"
		q5h = pickLowerAgQuota(buckets.Gemini5h, buckets.Claude5h)
		qWeek = pickLowerAgQuota(buckets.GeminiWeek, buckets.ClaudeWeek)
	}

	if q5h == nil && qWeek == nil {
		return
	}

	resetStr := formatAntigravityReset(d.settings.Lang, d.settings.TimezoneMinutes, nowUTC, q5h, qWeek)

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()

	if q5h != nil {
		d.slots["limit.antigravity.5h"] = Slot{
			Number:    q5h.Pct,
			Text:      fmt.Sprintf("%.0f%%", q5h.Pct),
			At:        now,
			TTL:       300,
			OK:        true,
			Connector: c.ID,
		}
	} else {
		delete(d.slots, "limit.antigravity.5h")
	}

	if qWeek != nil {
		d.slots["limit.antigravity.week"] = Slot{
			Number:    qWeek.Pct,
			Text:      fmt.Sprintf("%.0f%%", qWeek.Pct),
			At:        now,
			TTL:       300,
			OK:        true,
			Connector: c.ID,
		}
	} else {
		delete(d.slots, "limit.antigravity.week")
	}

	d.slots["limit.antigravity.reset"] = Slot{
		Text:      resetStr,
		At:        now,
		TTL:       300,
		OK:        true,
		Connector: c.ID,
	}
}

func windows1251ToUTF8(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c < 0x80 {
			sb.WriteByte(c)
		} else if c >= 0xC0 {
			sb.WriteRune(rune(0x0410 + int(c) - 0xC0))
		} else {
			switch c {
			case 0xA8:
				sb.WriteRune('Ё')
			case 0xB8:
				sb.WriteRune('ё')
			case 0xB9:
				sb.WriteRune('№')
			default:
				sb.WriteRune(rune(c))
			}
		}
	}
	return sb.String()
}

const koi8rTable = "юабцдефгхийклмнопярстужвьызшэщчъЮАБЦДЕФГХИЙКЛМНОПЯРСТУЖВЬЫЗШЭЩЧЪ"

func koi8rToUTF8(b []byte) string {
	var sb strings.Builder
	runes := []rune(koi8rTable)
	for _, c := range b {
		if c < 0x80 {
			sb.WriteByte(c)
		} else if c >= 0xC0 {
			idx := int(c - 0xC0)
			if idx < len(runes) {
				sb.WriteRune(runes[idx])
			} else {
				sb.WriteByte('?')
			}
		} else if c == 0xA3 {
			sb.WriteRune('ё')
		} else if c == 0xB3 {
			sb.WriteRune('Ё')
		} else {
			sb.WriteByte('?')
		}
	}
	return sb.String()
}

func decodeMIME(s string) string {
	dec := &mime.WordDecoder{
		CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
			cs := strings.ToLower(strings.TrimSpace(charset))
			switch cs {
			case "windows-1251", "cp1251", "cp-1251":
				data, err := io.ReadAll(input)
				if err != nil {
					return nil, err
				}
				return bytes.NewReader([]byte(windows1251ToUTF8(data))), nil
			case "koi8-r", "koi8r":
				data, err := io.ReadAll(input)
				if err != nil {
					return nil, err
				}
				return bytes.NewReader([]byte(koi8rToUTF8(data))), nil
			default:
				return input, nil
			}
		},
	}
	decoded, err := dec.DecodeHeader(s)
	if err != nil || decoded == "" {
		decoded = s
	}
	return strings.Join(strings.Fields(decoded), " ")
}

func formatMailTime(dateStr string, timezoneMinutes int, lang string, nowUnix int64) string {
	if dateStr == "" {
		if lang == "ru" {
			return "сегодня"
		}
		return "today"
	}
	t, err := mail.ParseDate(dateStr)
	if err != nil {
		t, err = time.Parse(time.RFC1123Z, dateStr)
		if err != nil {
			t, err = time.Parse(time.RFC1123, dateStr)
		}
	}
	if err != nil {
		if lang == "ru" {
			return "сегодня"
		}
		return "today"
	}

	loc := time.FixedZone("Local", timezoneMinutes*60)
	tLocal := t.In(loc)
	nowLocal := time.Unix(nowUnix, 0).In(loc)

	isRu := lang == "ru"

	if tLocal.Year() == nowLocal.Year() && tLocal.YearDay() == nowLocal.YearDay() {
		return tLocal.Format("15:04")
	}

	yesterday := nowLocal.AddDate(0, 0, -1)
	if tLocal.Year() == yesterday.Year() && tLocal.YearDay() == yesterday.YearDay() {
		if isRu {
			return "Вчера"
		}
		return "yesterday"
	}

	return fmt.Sprintf("%d.%02d", tLocal.Day(), tLocal.Month())
}

func (d *Daemon) pollIMAP(c Connector) {
	if c.Username == "" || c.Token == "" {
		return
	}
	host := c.URL
	if host == "" {
		host = "imap.gmail.com"
	}
	if !strings.Contains(host, ":") {
		host += ":993"
	}

	rawConn, err := d.dialWithProxy("tcp", host, 7*time.Second)
	if err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "IMAP TLS error: " + err.Error()
		d.mu.Unlock()
		return
	}
	conn := tls.Client(rawConn, &tls.Config{ServerName: strings.Split(host, ":")[0], InsecureSkipVerify: true})
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(7 * time.Second))
	if err := conn.Handshake(); err != nil {
		d.mu.Lock()
		d.failed[c.ID] = "IMAP TLS error: " + err.Error()
		d.mu.Unlock()
		return
	}

	r := bufio.NewReader(conn)
	tp := textproto.NewReader(r)

	// Read greeting
	if _, err := tp.ReadLine(); err != nil {
		return
	}

	// Login
	fmt.Fprintf(conn, "a1 LOGIN %s %s\r\n", c.Username, c.Token)
	for {
		line, err := tp.ReadLine()
		if err != nil || strings.HasPrefix(line, "a1 NO") || strings.HasPrefix(line, "a1 BAD") {
			d.mu.Lock()
			d.failed[c.ID] = "IMAP login rejected — check app password"
			d.mu.Unlock()
			return
		}
		if strings.HasPrefix(line, "a1 OK") {
			break
		}
	}

	// Select INBOX
	fmt.Fprintf(conn, "a2 SELECT INBOX\r\n")
	for {
		line, err := tp.ReadLine()
		if err != nil || strings.HasPrefix(line, "a2 NO") || strings.HasPrefix(line, "a2 BAD") {
			return
		}
		if strings.HasPrefix(line, "a2 OK") {
			break
		}
	}

	// Search UNSEEN
	fmt.Fprintf(conn, "a3 SEARCH UNSEEN\r\n")
	var ids []string
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		if strings.HasPrefix(line, "* SEARCH") {
			parts := strings.Fields(line)
			if len(parts) > 2 {
				ids = parts[2:]
			}
		}
		if strings.HasPrefix(line, "a3 OK") {
			break
		}
	}

	unreadCount := len(ids)

	type EmailHeader struct {
		From    string
		Subject string
		Date    string
	}
	var headers []EmailHeader

	// Fetch headers of up to 5 most recent emails
	fetchCount := 5
	if unreadCount < fetchCount {
		fetchCount = unreadCount
	}
	for i := 0; i < fetchCount; i++ {
		msgID := ids[len(ids)-1-i]
		tag := fmt.Sprintf("h%d", i)
		fmt.Fprintf(conn, "%s FETCH %s (BODY.PEEK[HEADER.FIELDS (FROM SUBJECT DATE)])\r\n", tag, msgID)

		var cur EmailHeader
		var lastField string
		for {
			line, err := tp.ReadLine()
			if err != nil || strings.HasPrefix(line, tag+" OK") || strings.HasPrefix(line, tag+" NO") {
				break
			}
			if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
				trimmed := strings.TrimSpace(line)
				switch lastField {
				case "from":
					cur.From += " " + trimmed
				case "subject":
					cur.Subject += " " + trimmed
				case "date":
					cur.Date += " " + trimmed
				}
				continue
			}
			lower := strings.ToLower(line)
			if strings.HasPrefix(lower, "from:") {
				cur.From = strings.TrimSpace(line[5:])
				lastField = "from"
			} else if strings.HasPrefix(lower, "subject:") {
				cur.Subject = strings.TrimSpace(line[8:])
				lastField = "subject"
			} else if strings.HasPrefix(lower, "date:") {
				cur.Date = strings.TrimSpace(line[5:])
				lastField = "date"
			} else {
				lastField = ""
			}
		}
		headers = append(headers, cur)
	}

	// Clean up from names (strip angle brackets and decode MIME)
	for i := range headers {
		headers[i].From = decodeMIME(headers[i].From)
		if idx := strings.Index(headers[i].From, "<"); idx > 0 {
			headers[i].From = strings.TrimSpace(headers[i].From[:idx])
		}
		headers[i].From = strings.Trim(headers[i].From, `"'`)
		headers[i].Subject = decodeMIME(headers[i].Subject)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failed, c.ID)
	now := d.now()
	tzMin := d.settings.TimezoneMinutes
	lang := d.settings.Lang

	d.slots["mail.unread"] = Slot{
		Number:    float64(unreadCount),
		Text:      strconv.Itoa(unreadCount),
		At:        now,
		TTL:       900,
		OK:        true,
		Connector: c.ID,
	}

	// Clear previous mail slots
	for i := 1; i <= 6; i++ {
		delete(d.slots, fmt.Sprintf("mail.%d.from", i))
		delete(d.slots, fmt.Sprintf("mail.%d.subject", i))
		delete(d.slots, fmt.Sprintf("mail.%d.time", i))
	}

	for idx, h := range headers {
		keyFrom := fmt.Sprintf("mail.%d.from", idx+1)
		keySub := fmt.Sprintf("mail.%d.subject", idx+1)
		keyTime := fmt.Sprintf("mail.%d.time", idx+1)
		d.slots[keyFrom] = Slot{Text: h.From, At: now, TTL: 900, OK: true, Connector: c.ID}
		d.slots[keySub] = Slot{Text: h.Subject, At: now, TTL: 900, OK: true, Connector: c.ID}
		d.slots[keyTime] = Slot{Text: formatMailTime(h.Date, tzMin, lang, int64(now)), At: now, TTL: 900, OK: true, Connector: c.ID}
	}
}

func keepPocketBookWiFiAlive() {
	if _, err := os.Stat("/ebrmain/bin/netagent"); err == nil {
		exec.Command("/ebrmain/bin/netagent", "ping").Run()
	}
	exec.Command("iwconfig", "wlan0", "power", "off").Run()
}

func ensurePocketBookWiFiConnected() {
	ip := getLocalIP()
	if ip == "" {
		log.Printf("Wi-Fi disconnected! Triggering PocketBook network reconnect...")
		if _, err := os.Stat("/ebrmain/bin/netagent"); err == nil {
			exec.Command("/ebrmain/bin/netagent", "wifi", "on").Run()
			exec.Command("/ebrmain/bin/netagent", "net", "on").Run()
			exec.Command("/ebrmain/bin/netagent", "connect").Run()
		}
		if _, err := os.Stat("/ebrmain/bin/netconnect"); err == nil {
			exec.Command("/ebrmain/bin/netconnect").Run()
		}
		exec.Command("iwconfig", "wlan0", "power", "off").Run()
	}
}

func (d *Daemon) pollAllDue() {
	// Keep Wi-Fi alive and prevent sleep on PocketBook
	go func() {
		keepPocketBookWiFiAlive()
		ensurePocketBookWiFiConnected()
	}()

	d.mu.Lock()
	connectors := make([]Connector, len(d.settings.Connectors))
	copy(connectors, d.settings.Connectors)
	d.mu.Unlock()

	now := time.Now()
	for _, c := range connectors {
		d.mu.Lock()
		last, has := d.lastPolled[c.ID]
		d.mu.Unlock()

		interval := time.Duration(c.Interval) * time.Second
		if interval < 5*time.Second {
			interval = 5 * time.Second
		}
		if has && now.Sub(last) < interval {
			continue
		}

		d.mu.Lock()
		d.lastPolled[c.ID] = now
		d.mu.Unlock()

		switch c.Kind {
		case "http":
			if c.ID == "btc" {
				go d.pollBinanceTicker(c)
			} else if c.ID == "btc_history" {
				go d.pollBinanceKlines(c)
			} else if c.ID == "fiat" {
				go d.pollFiatRates(c)
			}
		case "weather":
			go d.pollWeather(c)
		case "geocode":
			go d.pollGeocode(c)
		case "homeassistant":
			go d.pollHomeAssistant(c)
		case "anthropic":
			go d.pollClaudeLimits(c)
		case "codex":
			go d.pollCodexLimits(c)
		case "antigravity":
			go d.pollAntigravityLimits(c)
		case "imap":
			go d.pollIMAP(c)
		default:
			if c.ID == "antigravity" {
				go d.pollAntigravityLimits(c)
			}
		}
	}
}

// -----------------------------------------------------------------------------
// Render & Screen Output
// -----------------------------------------------------------------------------

func (d *Daemon) getScreenDimensions() (int, int) {
	d.mu.Lock()
	model := d.settings.ScreenModel
	d.mu.Unlock()

	switch model {
	case "600x800":
		return 800, 600
	case "758x1024":
		return 1024, 758
	case "1072x1448":
		return 1448, 1072
	case "1404x1872":
		return 1872, 1404
	default:
		// "auto" or empty: detect from Linux sysfs virtual_size
		data, err := os.ReadFile("/sys/class/graphics/fb0/virtual_size")
		if err == nil {
			var rx, ry int
			if n, _ := fmt.Sscanf(strings.TrimSpace(string(data)), "%d,%d", &rx, &ry); n == 2 && rx > 0 && ry > 0 {
				if rx > ry {
					return rx, ry
				}
				return ry, rx
			}
		}
	}
	return 800, 600
}

func (d *Daemon) renderFrame() error {
	d.mu.Lock()
	configured := d.settings.Configured
	devName := strings.TrimSpace(d.settings.DeviceName)
	if devName == "" {
		devName = "pb-tablo"
	}
	ip := getLocalIP()
	setupURL := "http://" + devName + ".local:8080"
	if ip != "" {
		setupURL = "http://" + ip + ":8080"
	}

	deviceSetupURL := ""
	if !configured {
		deviceSetupURL = setupURL
	}
	nowVal := d.now()
	payload := StorePayload{
		Device: DeviceInfo{
			BatteryPct:      readBattery(),
			WifiRSSI:        readRSSI(),
			Now:             nowVal,
			NextUpdateAt:    nowVal + 300,
			TimezoneMinutes: d.settings.TimezoneMinutes,
			Lang:            d.settings.Lang,
			SetupURL:        deviceSetupURL,
		},
		Slots:  d.slots,
		Failed: d.failed,
	}
	d.mu.Unlock()

	tmpSlotsFile := filepath.Join(os.TempDir(), "tablo_slots.json")
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmpSlotsFile, data, 0644); err != nil {
		return err
	}

	// Persist slots and time offset to cache file on flash storage so restarts retain data
	if len(payload.Slots) > 0 {
		cacheFile := filepath.Join(filepath.Dir(d.cfgPath), "tablo_slots_cache.json")
		cachePayload := struct {
			TimeOffset int64           `json:"time_offset"`
			Slots      map[string]Slot `json:"slots"`
		}{
			TimeOffset: atomic.LoadInt64(&d.timeOffset),
			Slots:      payload.Slots,
		}
		if slotsData, err := json.Marshal(cachePayload); err == nil {
			_ = os.WriteFile(cacheFile, slotsData, 0644)
		}
	}

	tmpOut := d.imgPath + ".tmp"
	args := []string{
		"-config", d.cfgPath,
		"-slots", tmpSlotsFile,
		"-out", tmpOut,
		"-rot", d.rotMode,
	}
	sw, sh := d.getScreenDimensions()
	if sw > 0 && sh > 0 {
		args = append(args, "-w", strconv.Itoa(sw), "-h", strconv.Itoa(sh))
	}
	if !configured {
		args = append(args, "-setup")
		if setupURL != "" {
			args = append(args, "-setup-url", setupURL)
		}
	}

	cmd := exec.Command(d.rendererPath, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("renderer error: %v, out: %s, stderr: %s", err, outBuf.String(), errBuf.String())
	}

	os.Rename(tmpOut, d.imgPath)

	// Trigger PocketBook image viewer display if running on PB
	d.showOnPocketBook()

	log.Printf("Frame rendered successfully -> %s (setup URL: %s)", d.imgPath, setupURL)
	return nil
}

func (d *Daemon) showOnPocketBook() {
	if _, err := os.Stat("/ebrmain/bin/openbook"); err != nil {
		return
	}
	// Gracefully ask picviewer.app to exit so BookServer unregisters the task cleanly
	exec.Command("killall", "-TERM", "picviewer.app").Run()
	for i := 0; i < 4; i++ {
		time.Sleep(80 * time.Millisecond)
		if err := exec.Command("killall", "-0", "picviewer.app").Run(); err != nil {
			// Process exited
			break
		}
	}
	exec.Command("killall", "-9", "picviewer.app").Run()
	time.Sleep(150 * time.Millisecond)
	cmd := exec.Command("/ebrmain/bin/openbook", d.imgPath)
	if err := cmd.Start(); err == nil {
		go func() {
			_ = cmd.Wait()
		}()
	}
}

// -----------------------------------------------------------------------------
// Web Setup Portal HTTP Handlers
// -----------------------------------------------------------------------------

func (d *Daemon) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := os.ReadFile(d.htmlPath)
	if err != nil || len(data) == 0 {
		data = embeddedIndexHTML
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write(data)
}

func (d *Daemon) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// Return config matching to_json(include_secrets = false)
	cfgCopy := d.settings
	if cfgCopy.DeviceName == "" || cfgCopy.DeviceName == "tablo" || cfgCopy.DeviceName == "pbtablo-setup" {
		cfgCopy.DeviceName = "pb-tablo"
	}
	if cfgCopy.ScreenModel == "" {
		cfgCopy.ScreenModel = "auto"
	}
	maskedConnectors := make([]Connector, len(cfgCopy.Connectors))
	for i, c := range cfgCopy.Connectors {
		c.TokenSet = len(c.Token) > 0
		c.RefreshTokenSet = len(c.RefreshToken) > 0
		c.UsernameSet = len(c.Username) > 0
		c.Token = ""
		c.RefreshToken = ""
		c.Username = ""
		maskedConnectors[i] = c
	}
	cfgCopy.Connectors = maskedConnectors

	maskedNetworks := make([]Network, len(cfgCopy.Networks))
	for i, n := range cfgCopy.Networks {
		n.PasswordSet = len(n.Password) > 0
		n.Password = ""
		maskedNetworks[i] = n
	}
	cfgCopy.Networks = maskedNetworks

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(cfgCopy)
}

func (d *Daemon) handlePostConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"ok":false}`, 400)
		return
	}

	var newCfg Settings
	if err := json.Unmarshal(body, &newCfg); err != nil {
		http.Error(w, `{"ok":false}`, 400)
		return
	}

	d.mu.Lock()
	// Unpack Antigravity token if provided
	for i := range newCfg.Connectors {
		newC := &newCfg.Connectors[i]
		if newC.ID == "antigravity" && newC.Token != "" {
			at, rt := parseAntigravityToken(newC.Token)
			if at != "" {
				newC.Token = at
			}
			if rt != "" {
				newC.RefreshToken = rt
			}
		}
	}

	// Merge secrets from previous settings if not provided
	for i := range newCfg.Connectors {
		newC := &newCfg.Connectors[i]
		for _, prevC := range d.settings.Connectors {
			if prevC.ID == newC.ID {
				if newC.Token == "" {
					newC.Token = prevC.Token
				}
				if newC.RefreshToken == "" {
					newC.RefreshToken = prevC.RefreshToken
				}
				if newC.Username == "" {
					newC.Username = prevC.Username
				}
				if len(newC.Map) == 0 {
					newC.Map = prevC.Map
				}
				break
			}
		}
	}
	for i := range newCfg.Networks {
		newN := &newCfg.Networks[i]
		for _, prevN := range d.settings.Networks {
			if prevN.SSID == newN.SSID && newN.Password == "" {
				newN.Password = prevN.Password
				break
			}
		}
	}

	newCfg.Configured = true
	d.settings = newCfg
	// Save to config.json
	data, _ := json.MarshalIndent(d.settings, "", "  ")
	os.WriteFile(d.cfgPath, data, 0644)
	d.forceRedraw = true
	d.lastPolled = make(map[string]time.Time)
	d.mu.Unlock()

	go func() {
		d.pollAllDue()
		time.Sleep(500 * time.Millisecond)
		d.renderFrame()
	}()

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

func (d *Daemon) handleGetWidgets(w http.ResponseWriter, r *http.Request) {
	out, err := exec.Command(d.rendererPath, "-print-widgets").Output()
	if err != nil {
		http.Error(w, "error retrieving widgets", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

func (d *Daemon) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()

	type SlotStatus struct {
		OK         bool   `json:"ok"`
		Error      string `json:"error,omitempty"`
		Age        uint32 `json:"age"`
		TTL        uint32 `json:"ttl"`
		HistoryLen int    `json:"history_len"`
	}

	now := d.now()
	slotsStatus := make(map[string]SlotStatus)
	for k, sl := range d.slots {
		age := uint32(0)
		if sl.At > 0 && now >= sl.At {
			age = now - sl.At
		}
		slotsStatus[k] = SlotStatus{
			OK:         sl.OK,
			Error:      sl.Error,
			Age:        age,
			TTL:        sl.TTL,
			HistoryLen: len(sl.History),
		}
	}

	ip := getLocalIP()
	devName := strings.TrimSpace(d.settings.DeviceName)
	if devName == "" {
		devName = "pb-tablo"
	}
	setupURL := "http://" + devName + ".local:8080"
	if ip != "" {
		setupURL = "http://" + ip + ":8080"
	}

	resp := map[string]interface{}{
		"time_synced": atomic.LoadInt32(&d.timeSynced) == 1,
		"slots":       slotsStatus,
		"failed":      d.failed,
		"ip":          ip,
		"setup_url":   setupURL,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (d *Daemon) handleScan(w http.ResponseWriter, r *http.Request) {
	type NetResult struct {
		SSID   string `json:"ssid"`
		RSSI   int    `json:"rssi"`
		Secure bool   `json:"secure"`
	}
	// Return current network or scan list
	nets := []NetResult{
		{SSID: "Current Connection", RSSI: readRSSI(), Secure: true},
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"scanning": false,
		"networks": nets,
	})
}

func (d *Daemon) handleReboot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
	go func() {
		d.pollAllDue()
		d.renderFrame()
	}()
}

func (d *Daemon) handlePreview(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(d.imgPath)
	if err != nil {
		http.Error(w, "Image not generated yet: "+err.Error(), 404)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write(data)
}

// -----------------------------------------------------------------------------
// Over-The-Air (OTA) Updates & GitHub Release Fetcher
// -----------------------------------------------------------------------------

type GithubRelease struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	HtmlUrl     string `json:"html_url"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadUrl string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

func (d *Daemon) getGithubRepo() string {
	return DefaultGithubRepo
}

func (d *Daemon) applyTarGzUpdate(reader io.Reader) ([]string, error) {
	gzReader, err := gzip.NewReader(reader)
	if err != nil {
		return nil, fmt.Errorf("invalid gzip format: %w", err)
	}
	defer gzReader.Close()

	tarReader := tar.NewReader(gzReader)

	tabloDir := "/mnt/ext1/applications/.tablo"
	if _, err := os.Stat(tabloDir); err != nil {
		tabloDir = filepath.Clean(filepath.Join(filepath.Dir(d.rendererPath), ".."))
	}
	appsDir := "/mnt/ext1/applications"
	if _, err := os.Stat(appsDir); err != nil {
		appsDir = filepath.Clean(filepath.Join(tabloDir, ".."))
	}
	var updatedFiles []string

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return updatedFiles, fmt.Errorf("tar extraction error: %w", err)
		}

		cleanName := filepath.Clean(header.Name)
		if strings.HasPrefix(cleanName, "..") || strings.HasPrefix(cleanName, "/") {
			continue
		}

		if header.Typeflag == tar.TypeDir {
			continue
		}

		var targetPath string
		isExecutable := false

		if cleanName == "Tablo.app" {
			targetPath = filepath.Join(appsDir, "Tablo.app")
			isExecutable = true
		} else if strings.HasPrefix(cleanName, "bin/") {
			rel := strings.TrimPrefix(cleanName, "bin/")
			targetPath = filepath.Join(tabloDir, "bin", rel)
			isExecutable = true
		} else if strings.HasPrefix(cleanName, "data/") {
			rel := strings.TrimPrefix(cleanName, "data/")
			targetPath = filepath.Join(tabloDir, "data", rel)
		} else if cleanName == "tablo_live.png" || strings.HasPrefix(cleanName, "Photo/") {
			targetPath = "/mnt/ext1/Photo/tablo_live.png"
		} else {
			targetPath = filepath.Join(tabloDir, cleanName)
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return updatedFiles, fmt.Errorf("mkdir failed for %s: %w", targetPath, err)
		}

		tmpPath := targetPath + ".ota_tmp"
		f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			return updatedFiles, fmt.Errorf("create file failed %s: %w", tmpPath, err)
		}
		if _, err := io.Copy(f, tarReader); err != nil {
			f.Close()
			os.Remove(tmpPath)
			return updatedFiles, fmt.Errorf("write failed %s: %w", tmpPath, err)
		}
		f.Close()

		if isExecutable {
			os.Chmod(tmpPath, 0755)
		} else {
			os.Chmod(tmpPath, 0644)
		}

		os.Remove(targetPath)
		if err := os.Rename(tmpPath, targetPath); err != nil {
			return updatedFiles, fmt.Errorf("failed to replace %s: %w", targetPath, err)
		}

		updatedFiles = append(updatedFiles, cleanName)
		log.Printf("OTA: Updated %s -> %s", cleanName, targetPath)
	}

	return updatedFiles, nil
}

func (d *Daemon) restartTablo() {
	time.Sleep(1 * time.Second)
	log.Printf("OTA: Restarting Tablo daemon and launcher...")
	d.showOnPocketBook()

	daemonBin := os.Args[0]
	if _, err := os.Stat("/mnt/ext1/applications/.tablo/bin/tablo_daemon"); err == nil {
		daemonBin = "/mnt/ext1/applications/.tablo/bin/tablo_daemon"
	}
	log.Printf("OTA: Executing new binary %s...", daemonBin)
	if err := syscall.Exec(daemonBin, os.Args, os.Environ()); err != nil {
		log.Printf("OTA: Exec failed: %v, exiting so launcher or supervisor restarts...", err)
		os.Exit(0)
	}
}

func (d *Daemon) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var reader io.Reader = r.Body
	defer r.Body.Close()

	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "multipart/form-data") {
		err := r.ParseMultipartForm(32 << 20)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to parse multipart form: %v", err), http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, fmt.Sprintf("Form field 'file' required: %v", err), http.StatusBadRequest)
			return
		}
		defer file.Close()
		reader = file
	}

	updatedFiles, err := d.applyTarGzUpdate(reader)
	if err != nil {
		http.Error(w, fmt.Sprintf("Update failed: %v", err), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      true,
		"message": fmt.Sprintf("Успешно установлено файлов: %d. Перезапуск Tablo...", len(updatedFiles)),
		"files":   updatedFiles,
	})

	go d.restartTablo()
}

func (d *Daemon) handleOtaCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	repo := d.getGithubRepo()
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, url, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":              false,
			"current_version": AppVersion,
			"error":           err.Error(),
		})
		return
	}
	req.Header.Set("User-Agent", "PocketBook-Tablo/"+AppVersion)
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	client := d.httpClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":              false,
			"current_version": AppVersion,
			"error":           fmt.Sprintf("Не удалось связаться с GitHub: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":              true,
			"current_version": AppVersion,
			"latest_version":  AppVersion,
			"has_update":      false,
			"message":         "На GitHub пока нет опубликованных релизов",
		})
		return
	}

	if resp.StatusCode != http.StatusOK {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":              false,
			"current_version": AppVersion,
			"error":           fmt.Sprintf("GitHub API вернул статус %d", resp.StatusCode),
		})
		return
	}

	var rel GithubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":              false,
			"current_version": AppVersion,
			"error":           fmt.Sprintf("Ошибка разбора ответа GitHub: %v", err),
		})
		return
	}

	downloadUrl := fmt.Sprintf("https://github.com/%s/releases/latest/download/update.tar.gz", repo)
	for _, a := range rel.Assets {
		if a.Name == "update.tar.gz" && a.BrowserDownloadUrl != "" {
			downloadUrl = a.BrowserDownloadUrl
			break
		}
	}

	hasUpdate := rel.TagName != "" && rel.TagName != AppVersion

	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":              true,
		"current_version": AppVersion,
		"latest_version":  rel.TagName,
		"has_update":      hasUpdate,
		"release_name":    rel.Name,
		"release_notes":   rel.Body,
		"published_at":    rel.PublishedAt,
		"download_url":    downloadUrl,
	})
}

func (d *Daemon) handleOtaGithub(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	repo := d.getGithubRepo()
	downloadUrl := fmt.Sprintf("https://github.com/%s/releases/latest/download/update.tar.gz", repo)

	var payload struct {
		Url string `json:"url"`
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		json.NewDecoder(r.Body).Decode(&payload)
		if payload.Url != "" {
			downloadUrl = payload.Url
		}
	}

	log.Printf("OTA: Fetching update from %s...", downloadUrl)

	req, err := http.NewRequest(http.MethodGet, downloadUrl, nil)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create request: %v", err), http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "PocketBook-Tablo/"+AppVersion)

	client := d.httpClient(5 * time.Minute)

	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("Download failed: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, fmt.Sprintf("Download failed, HTTP status %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	updatedFiles, err := d.applyTarGzUpdate(resp.Body)
	if err != nil {
		http.Error(w, fmt.Sprintf("Update installation failed: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      true,
		"message": fmt.Sprintf("Успешно установлено файлов: %d. Перезапуск Tablo...", len(updatedFiles)),
		"files":   updatedFiles,
	})

	go d.restartTablo()
}

// -----------------------------------------------------------------------------
// Main Entry Point
// -----------------------------------------------------------------------------

func main() {
	// Reap any leftover zombie child processes (e.g. inherited across syscall.Exec)
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			break
		}
	}

	port := flag.Int("port", 8080, "Web Portal HTTP port")
	cfgPath := flag.String("config", "config.json", "Path to config.json")
	htmlPath := flag.String("html", "index.html", "Path to firmware/data/index.html")
	rendererPath := flag.String("renderer", "./tablo_render", "Path to tablo_render binary")
	imgPath := flag.String("img", "tablo_live.png", "Path to output PNG image")
	rotMode := flag.String("rot", "right", "Rotation mode: right (600x800 PB625), left, or none (800x600)")
	once := flag.Bool("once", false, "Fetch once, render once, and exit")
	flag.Parse()

	// Ignore SIGHUP so closing launcher shell won't kill background daemon
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGHUP)

	// Disable TLS certificate verification on PocketBook (no root CA bundle installed in OS)
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	// Locate files if defaults don't exist in current dir
	if _, err := os.Stat(*cfgPath); os.IsNotExist(err) {
		candidates := []string{
			"/mnt/ext1/tablo_config.json",
			"/mnt/ext1/applications/.tablo/config.json",
			"pocketbook/default_config.json",
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				*cfgPath = c
				break
			}
		}
	}

	if _, err := os.Stat(*htmlPath); os.IsNotExist(err) {
		candidates := []string{
			"firmware/data/index.html",
			"/mnt/ext1/applications/.tablo/data/index.html",
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				*htmlPath = c
				break
			}
		}
	}

	if _, err := os.Stat(*rendererPath); os.IsNotExist(err) {
		candidates := []string{
			"./pocketbook/tablo_render_host",
			"./pocketbook/tablo_render_arm",
			"/mnt/ext1/applications/.tablo/bin/tablo_render",
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				*rendererPath = c
				break
			}
		}
	}

	log.Printf("Starting Tablo PocketBook Daemon...")
	log.Printf("Config: %s | Renderer: %s | Output: %s (rot: %s)", *cfgPath, *rendererPath, *imgPath, *rotMode)

	// Load default settings
	var settings Settings
	if err := json.Unmarshal(embeddedDefaultConfig, &settings); err != nil {
		log.Printf("Error parsing embedded default config: %v", err)
	}

	// Merge user settings if file exists
	cfgBytes, err := os.ReadFile(*cfgPath)
	if err == nil {
		var userSettings Settings
		if err := json.Unmarshal(cfgBytes, &userSettings); err == nil {
			settings.Configured = userSettings.Configured
			if !settings.Configured && (len(userSettings.Dashboards) > 0 || len(userSettings.Connectors) > 0 || userSettings.City != "") {
				settings.Configured = true
			}
			if len(userSettings.Dashboards) > 0 {
				settings.Dashboards = userSettings.Dashboards
			}
			if len(userSettings.Networks) > 0 {
				settings.Networks = userSettings.Networks
			}
			if len(userSettings.Connectors) > 0 {
				settings.Connectors = userSettings.Connectors
				for i := range settings.Connectors {
					if settings.Connectors[i].ID == "antigravity" && settings.Connectors[i].Token != "" {
						at, rt := parseAntigravityToken(settings.Connectors[i].Token)
						if at != "" {
							settings.Connectors[i].Token = at
						}
						if rt != "" {
							settings.Connectors[i].RefreshToken = rt
						}
					}
				}
			}
			if userSettings.DeviceName != "" && userSettings.DeviceName != "tablo" && userSettings.DeviceName != "pbtablo-setup" {
				settings.DeviceName = userSettings.DeviceName
			} else {
				settings.DeviceName = "pb-tablo"
			}
			if userSettings.ScreenModel != "" {
				settings.ScreenModel = userSettings.ScreenModel
			} else {
				settings.ScreenModel = "auto"
			}
			if userSettings.Lang != "" {
				settings.Lang = userSettings.Lang
			}
			if userSettings.City != "" {
				settings.City = userSettings.City
			}
			if userSettings.CityResolved != "" {
				settings.CityResolved = userSettings.CityResolved
			}
			if userSettings.CityLat != 0 {
				settings.CityLat = userSettings.CityLat
			}
			if userSettings.CityLon != 0 {
				settings.CityLon = userSettings.CityLon
			}
			if userSettings.ProxyURL != "" {
				settings.ProxyURL = userSettings.ProxyURL
			}
			if userSettings.APPassword != "" {
				settings.APPassword = userSettings.APPassword
			}
			settings.TimezoneMinutes = userSettings.TimezoneMinutes
			settings.ActiveDashboard = userSettings.ActiveDashboard
		}
	} else {
		// Save default config so the file exists on device
		data, _ := json.MarshalIndent(settings, "", "  ")
		os.WriteFile(*cfgPath, data, 0644)
	}

	initialSlots := make(map[string]Slot)
	var cachedTimeOffset int64
	cacheFile := filepath.Join(filepath.Dir(*cfgPath), "tablo_slots_cache.json")
	if cData, err := os.ReadFile(cacheFile); err == nil {
		var sc struct {
			TimeOffset int64           `json:"time_offset"`
			Slots      map[string]Slot `json:"slots"`
		}
		if err := json.Unmarshal(cData, &sc); err == nil && sc.Slots != nil {
			initialSlots = sc.Slots
			cachedTimeOffset = sc.TimeOffset
			log.Printf("Loaded %d cached slots (offset: %ds) from %s", len(initialSlots), cachedTimeOffset, cacheFile)
		} else if err := json.Unmarshal(cData, &initialSlots); err == nil {
			log.Printf("Loaded %d legacy cached slots from %s", len(initialSlots), cacheFile)
		}
	}

	d := &Daemon{
		cfgPath:      *cfgPath,
		htmlPath:     *htmlPath,
		rendererPath: *rendererPath,
		imgPath:      *imgPath,
		rotMode:      *rotMode,
		port:         *port,
		settings:     settings,
		slots:        initialSlots,
		failed:       make(map[string]string),
		lastPolled:   make(map[string]time.Time),
		lastIP:       getLocalIP(),
	}
	if cachedTimeOffset != 0 {
		atomic.StoreInt64(&d.timeOffset, cachedTimeOffset)
	}

	// Initial time sync
	d.syncTime()

	// Initial poll and frame render
	if settings.Configured {
		d.pollAllDue()
		time.Sleep(2 * time.Second)
	}
	if err := d.renderFrame(); err != nil {
		log.Printf("Warning during initial render: %v", err)
	}

	if *once {
		return
	}

	// Setup Web Portal HTTP Server
	http.HandleFunc("/", d.handleIndex)
	http.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			d.handlePostConfig(w, r)
		} else {
			d.handleGetConfig(w, r)
		}
	})
	http.HandleFunc("/api/widgets", d.handleGetWidgets)
	http.HandleFunc("/api/status", d.handleGetStatus)
	http.HandleFunc("/api/scan", d.handleScan)
	http.HandleFunc("/api/refresh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
		go func() {
			d.pollAllDue()
			time.Sleep(500 * time.Millisecond)
			d.renderFrame()
		}()
	})
	http.HandleFunc("/api/reboot", d.handleReboot)
	http.HandleFunc("/api/update", d.handleUpdate)
	http.HandleFunc("/api/ota/check", d.handleOtaCheck)
	http.HandleFunc("/api/ota/github", d.handleOtaGithub)
	http.HandleFunc("/api/preview.png", d.handlePreview)
	http.HandleFunc("/api/log", func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile("/tmp/tablo.log")
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data)
	})

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", *port),
		Handler: nil,
	}

	// Start mDNS responder for pb-tablo.local (and aliases for compatibility)
	devName := strings.TrimSpace(d.settings.DeviceName)
	if devName == "" {
		devName = "pb-tablo"
	}
	mdnsNames := []string{"pb-tablo.local", "pbtablo-setup.local"}
	if devName != "pb-tablo" && devName != "pbtablo-setup" {
		mdnsNames = append(mdnsNames, devName+".local")
	}
	startMDNSResponder(mdnsNames)

	go func() {
		log.Printf("Tablo Web Setup Portal listening on http://0.0.0.0:%d", *port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	// Background ticker loop
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	lastHourFull := time.Now()
	lastPoll := time.Time{}
	lastTimeSync := time.Now()
	lastNetPing := time.Now()

	for range ticker.C {
		if time.Since(lastNetPing) >= 20*time.Second {
			lastNetPing = time.Now()
			go func() {
				keepPocketBookWiFiAlive()
				ensurePocketBookWiFiConnected()
			}()
		}

		if time.Since(lastTimeSync) >= 1*time.Hour || (atomic.LoadInt32(&d.timeSynced) == 0 && time.Since(lastTimeSync) >= 30*time.Second) {
			lastTimeSync = time.Now()
			go d.syncTime()
		}

		curIP := getLocalIP()
		d.mu.Lock()
		if curIP != d.lastIP {
			log.Printf("IP changed: %q -> %q, forcing redraw", d.lastIP, curIP)
			d.lastIP = curIP
			d.forceRedraw = true
		}
		force := d.forceRedraw
		d.forceRedraw = false
		configured := d.settings.Configured
		d.mu.Unlock()

		if configured && time.Since(lastPoll) >= 30*time.Second {
			lastPoll = time.Now()
			d.pollAllDue()
		}

		if force || (configured && time.Since(lastHourFull) >= 5*time.Minute) {
			lastHourFull = time.Now()
			if err := d.renderFrame(); err != nil {
				log.Printf("Render error: %v", err)
			}
		}
	}
}
