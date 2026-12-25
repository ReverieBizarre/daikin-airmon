package device

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"airmon/internal/msgpack"
)

// MetricValue holds a single sensor reading and its validity flag.
type MetricValue struct {
	Value float64 `json:"value"`
	Valid bool    `json:"valid"`
}

// DeviceSnapshot represents one poll result from the Daikin air sensor.
type DeviceSnapshot struct {
	Timestamp                  int64       `json:"ts"`
	DeviceID                   string      `json:"device_id"`
	HardwareModel              string      `json:"hardware_model"`
	PMSensor                   string      `json:"pm_sensor"`
	Version                    string      `json:"version"`
	SSID                       string      `json:"ssid"`
	IP                         string      `json:"ip"`
	RSSI                       int         `json:"rssi"`
	RSSIValid                  bool        `json:"rssi_valid"`
	FormaldehydePresent        bool        `json:"formaldehyde_present"`
	CO2WarmupSecondsRemaining  int         `json:"co2_warmup_seconds_remaining"`
	Temperature                MetricValue `json:"temperature"`
	Humidity                   MetricValue `json:"humidity"`
	PM25                       MetricValue `json:"pm25"`
	PM10                       MetricValue `json:"pm10"`
	CO2                        MetricValue `json:"co2"`
	TVOC                       MetricValue `json:"tvoc"`
	HCHO                       MetricValue `json:"hcho"`
}

// Client communicates with the Daikin sensor over HTTP MessagePack.
type Client struct {
	httpClient *http.Client
	reqSeq     atomic.Uint64
}

// NewClient creates a new device HTTP client.
// DisableKeepAlives is enabled because ESP32 single-threaded HTTP servers can stall on idle keep-alive sockets.
func NewClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	tr := &http.Transport{
		DisableKeepAlives: true,
		Proxy:             nil, // Direct LAN access without system HTTP proxy interference
		DialContext: (&net.Dialer{
			Timeout: 3 * time.Second,
		}).DialContext,
	}
	return &Client{
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: tr,
		},
	}
}

// FetchStatus queries POST http://<host>/api/v1/command with action "status.get".
func (c *Client) FetchStatus(ctx context.Context, host string) (*DeviceSnapshot, error) {
	reqID := fmt.Sprintf("am_%d", c.reqSeq.Add(1))
	payload, err := msgpack.Marshal(map[string]any{
		"request_id": reqID,
		"action":     "status.get",
		"params":     map[string]any{},
	})
	if err != nil {
		return nil, err
	}

	url := fmt.Sprintf("http://%s/api/v1/command", host)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Accept", "application/msgpack")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("device HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	raw, err := msgpack.Unmarshal(body)
	if err != nil {
		return nil, err
	}
	root, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected root type %T", raw)
	}
	if code, _ := asString(root["code"]); code != "ok" {
		msg, _ := asString(root["message"])
		return nil, fmt.Errorf("device error code=%q msg=%q", code, msg)
	}
	data, ok := root["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("missing data map")
	}

	snap := &DeviceSnapshot{
		Timestamp:                 time.Now().Unix(),
		DeviceID:                  strField(data, "device_id"),
		HardwareModel:             strField(data, "hardware_model"),
		PMSensor:                  strField(data, "pm_sensor"),
		Version:                   strField(data, "version"),
		SSID:                      strField(data, "ssid"),
		IP:                        strField(data, "ip"),
		FormaldehydePresent:       boolField(data, "formaldehyde_present"),
		CO2WarmupSecondsRemaining: int(intField(data, "co2_warmup_seconds_remaining")),
	}
	if rssi, ok := numField(data, "rssi"); ok {
		snap.RSSI = int(rssi)
		snap.RSSIValid = true
	}

	if sensors, ok := data["sensors"].(map[string]any); ok {
		snap.Temperature = extractSensor(sensors, "temperature")
		snap.Humidity = extractSensor(sensors, "humidity")
		snap.PM25 = extractSensor(sensors, "pm25")
		snap.PM10 = extractSensor(sensors, "pm10")
		snap.CO2 = extractSensor(sensors, "co2")
		snap.TVOC = extractSensor(sensors, "tvoc")
		snap.HCHO = extractSensor(sensors, "formaldehyde")
		if !snap.HCHO.Valid {
			snap.HCHO = extractSensor(sensors, "hcho")
		}
	}
	return snap, nil
}

// FetchInfo queries GET http://<host>/api/v1/info and returns device_id and hardware_model.
func (c *Client) FetchInfo(ctx context.Context, host string) (deviceID, hardwareModel string, err error) {
	url := fmt.Sprintf("http://%s/api/v1/info", host)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/msgpack")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return "", "", err
	}
	raw, err := msgpack.Unmarshal(body)
	if err != nil {
		return "", "", err
	}
	root, ok := raw.(map[string]any)
	if !ok {
		return "", "", fmt.Errorf("unexpected root")
	}
	data, ok := root["data"].(map[string]any)
	if !ok {
		return "", "", fmt.Errorf("missing data")
	}
	return strField(data, "device_id"), strField(data, "hardware_model"), nil
}

func extractSensor(sensors map[string]any, key string) MetricValue {
	entry, ok := sensors[key].(map[string]any)
	if !ok {
		return MetricValue{}
	}
	if !boolField(entry, "valid") || !boolField(entry, "received") {
		return MetricValue{}
	}
	val, ok := numField(entry, "value")
	if !ok {
		return MetricValue{}
	}
	return MetricValue{Value: val, Valid: true}
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func intField(m map[string]any, key string) int64 {
	v, ok := numField(m, key)
	if !ok {
		return 0
	}
	return int64(v)
}

func numField(m map[string]any, key string) (float64, bool) {
	switch x := m[key].(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case int:
		return float64(x), true
	default:
		return 0, false
	}
}
