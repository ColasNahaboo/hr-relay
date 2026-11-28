package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newTestRelay() *relay {
	return &relay{lastBeat: time.Now()}
}

func feed(r *relay, bpm byte) {
	r.onSensorData([]byte{0x00, bpm})
}

func TestSnapshotFresh(t *testing.T) {
	r := newTestRelay()
	r.mu.Lock()
	r.sensorConnected = true
	r.mu.Unlock()
	feed(r, 104)

	snap := r.snapshot("abcd1234")
	if !snap.SensorConnected {
		t.Error("sensorConnected should be true")
	}
	if snap.BPM == nil || *snap.BPM != 104 {
		t.Errorf("bpm = %v, want 104", snap.BPM)
	}
	if snap.SampleSeq != 1 {
		t.Errorf("sampleSeq = %d, want 1", snap.SampleSeq)
	}
	if snap.SampleAgeMs == nil || *snap.SampleAgeMs > 1000 {
		t.Errorf("sampleAgeMs = %v, want fresh", snap.SampleAgeMs)
	}
	if snap.RelayId != "abcd1234" {
		t.Errorf("relayId = %q", snap.RelayId)
	}
}

func TestSnapshotNoSample(t *testing.T) {
	snap := newTestRelay().snapshot("id")
	if snap.BPM != nil || snap.SampleAgeMs != nil {
		t.Errorf("bpm/sampleAgeMs must be null before the first sample, got %v/%v", snap.BPM, snap.SampleAgeMs)
	}
	if snap.SampleSeq != 0 {
		t.Errorf("sampleSeq = %d, want 0", snap.SampleSeq)
	}
}

func TestSnapshotStale(t *testing.T) {
	r := newTestRelay()
	feed(r, 80)
	r.mu.Lock()
	r.lastBeat = time.Now().Add(-10 * time.Second)
	r.mu.Unlock()
	snap := r.snapshot("id")
	if snap.SampleAgeMs == nil || *snap.SampleAgeMs < 9000 {
		t.Errorf("sampleAgeMs = %v, want ~10000", snap.SampleAgeMs)
	}
}

func TestSeqMonotonicOnRepeatedBpm(t *testing.T) {
	r := newTestRelay()
	feed(r, 80)
	feed(r, 80)
	feed(r, 80)
	if got := r.snapshot("id").SampleSeq; got != 3 {
		t.Errorf("sampleSeq = %d, want 3 (must count every measurement)", got)
	}
}

func TestDeepResetWanted(t *testing.T) {
	cases := []struct {
		name   string
		silent time.Duration
		secs   int
		api    bool
		sensor bool
		want   bool
	}{
		{"disabled", time.Hour, 0, true, false, false},
		{"below threshold", 5 * time.Minute, 1200, true, false, false},
		{"idle API", time.Hour, 1200, false, false, false},
		{"sensor link up", time.Hour, 1200, true, true, false},
		{"trigger", time.Hour, 1200, true, false, true},
	}
	for _, c := range cases {
		if got := deepResetWanted(c.silent, c.secs, c.api, c.sensor); got != c.want {
			t.Errorf("%s: deepResetWanted = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAPIActivity(t *testing.T) {
	r := newTestRelay()
	if r.apiActiveWithin(time.Minute) {
		t.Error("API must be inactive before the first served request")
	}
	r.noteAPI()
	if !r.apiActiveWithin(time.Minute) {
		t.Error("API must be active after a served request")
	}
}

func TestForwardErrorsCounted(t *testing.T) {
	r := newTestRelay()
	r.mu.Lock()
	r.forwardErrors = 2
	r.mu.Unlock()
	if got := r.snapshot("id").ForwardErrors; got != 2 {
		t.Errorf("forwardErrors = %d, want 2", got)
	}
}

func newTestHandler(t *testing.T) (http.Handler, *relay) {
	t.Helper()
	r := newTestRelay()
	cfg := &httpConfig{addr: "127.0.0.1:0", origin: "https://app.example", token: "sekret",
		lanFilter: func(string) bool { return true }}
	return hrHandler(r, cfg, "abcd1234"), r
}

func doReq(h http.Handler, method string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/hr", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var auth = map[string]string{"Authorization": "Bearer sekret"}

func TestHandlerFreshJSON(t *testing.T) {
	h, r := newTestHandler(t)
	r.mu.Lock()
	r.sensorConnected = true
	r.mu.Unlock()
	feed(r, 97)

	rec := doReq(h, "GET", auth)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var snap hrSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if snap.BPM == nil || *snap.BPM != 97 || snap.SampleSeq != 1 || snap.RelayId != "abcd1234" {
		t.Errorf("snapshot = %+v", snap)
	}
}

func TestHandlerAuth(t *testing.T) {
	h, _ := newTestHandler(t)
	if rec := doReq(h, "GET", nil); rec.Code != 401 {
		t.Errorf("no token: status = %d, want 401", rec.Code)
	}
	if rec := doReq(h, "GET", map[string]string{"Authorization": "Bearer wrong-token"}); rec.Code != 401 {
		t.Errorf("wrong token: status = %d, want 401", rec.Code)
	}
}

func TestHandlerCORS(t *testing.T) {
	h, _ := newTestHandler(t)
	rec := doReq(h, "OPTIONS", map[string]string{
		"Origin":                        "https://app.example",
		"Access-Control-Request-Method": "GET",
	})
	if rec.Code != 204 {
		t.Fatalf("OPTIONS status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("ACAO = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") {
		t.Errorf("ACAH = %q", got)
	}

	rec = doReq(h, "GET", map[string]string{"Origin": "https://evil.example"})
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("wrong origin must get no ACAO, got %q", got)
	}
}

func TestHandlerMethod(t *testing.T) {
	h, _ := newTestHandler(t)
	if rec := doReq(h, "POST", auth); rec.Code != 405 {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestConfigDisabledByDefault(t *testing.T) {
	cfg, err := loadHTTPConfig()
	if err != nil || cfg != nil {
		t.Errorf("empty -http must disable, got cfg=%v err=%v", cfg, err)
	}
}

func TestConfigValidation(t *testing.T) {
	oldAddr, oldOrigin, oldToken := *httpAddr, *httpOrigin, os.Getenv("HR_RELAY_HTTP_TOKEN")
	defer func() {
		*httpAddr, *httpOrigin = oldAddr, oldOrigin
		os.Setenv("HR_RELAY_HTTP_TOKEN", oldToken)
	}()

	*httpAddr = "0.0.0.0:8890"
	os.Unsetenv("HR_RELAY_HTTP_TOKEN")
	if _, err := loadHTTPConfig(); err == nil || !strings.Contains(err.Error(), "explicit LAN address") {
		t.Errorf("all-interfaces bind must be refused, got %v", err)
	}

	*httpAddr = "192.168.1.5:8890"
	cfg, err := loadHTTPConfig()
	if err != nil || cfg == nil || cfg.token != "" {
		t.Errorf("missing token must be accepted (optional), got cfg=%v err=%v", cfg, err)
	}

	os.Setenv("HR_RELAY_HTTP_TOKEN", "sekret")
	cfg, err = loadHTTPConfig()
	if err != nil || cfg == nil || cfg.addr != "192.168.1.5:8890" {
		t.Errorf("empty origin (echo mode) must be accepted: cfg=%v err=%v", cfg, err)
	}

	*httpOrigin = "https://app.example, https://alt.example"
	cfg, err = loadHTTPConfig()
	if err != nil || cfg == nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.allowOrigin(httptest.NewRequest("GET", "/", nil)) != "" {
		t.Error("origin-less request must get no ACAO")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Origin", "https://alt.example")
	if cfg.allowOrigin(r) != "https://alt.example" {
		t.Errorf("listed origin must be echoed, got %q", cfg.allowOrigin(r))
	}
	r.Header.Set("Origin", "https://evil.example")
	if cfg.allowOrigin(r) != "" {
		t.Error("unlisted origin must get no ACAO")
	}
}

func TestConfigEchoOrigin(t *testing.T) {
	oldAddr, oldOrigin, oldToken := *httpAddr, *httpOrigin, os.Getenv("HR_RELAY_HTTP_TOKEN")
	defer func() {
		*httpAddr, *httpOrigin = oldAddr, oldOrigin
		os.Setenv("HR_RELAY_HTTP_TOKEN", oldToken)
	}()
	*httpAddr = "192.168.1.5:8890"
	*httpOrigin = ""
	os.Setenv("HR_RELAY_HTTP_TOKEN", "sekret")
	cfg, err := loadHTTPConfig()
	if err != nil || cfg == nil {
		t.Fatalf("echo mode rejected: %v", err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Origin", "https://any.lan.origin")
	if cfg.allowOrigin(r) != "https://any.lan.origin" {
		t.Errorf("echo mode must echo any origin, got %q", cfg.allowOrigin(r))
	}
}

func TestSameLan(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("192.168.1.0/24")
	nets := []*net.IPNet{subnet}
	cases := []struct {
		addr string
		want bool
	}{
		{"192.168.1.42:5555", true},
		{"192.168.2.42:5555", false},
		{"127.0.0.1:5555", true},
		{"::1:5555", false}, // malformed, must not panic
		{"10.0.0.5:1", false},
	}
	for _, c := range cases {
		if got := sameLan(c.addr, nets); got != c.want {
			t.Errorf("sameLan(%q) = %v, want %v", c.addr, got, c.want)
		}
	}
}

func TestHandlerLanFilter(t *testing.T) {
	r := newTestRelay()
	feed(r, 80)
	cfg := &httpConfig{addr: "x", lanFilter: func(ra string) bool { return sameLan(ra, lanSubnets()) }}
	h := hrHandler(r, cfg, "id")
	rec := doReq(h, "GET", nil)
	if rec.Code != 403 {
		t.Errorf("non-LAN httptest source must get 403, got %d", rec.Code)
	}
}

func TestHandlerNoToken(t *testing.T) {
	r := newTestRelay()
	feed(r, 80)
	cfg := &httpConfig{addr: "x", lanFilter: func(string) bool { return true }}
	h := hrHandler(r, cfg, "id")
	if rec := doReq(h, "GET", nil); rec.Code != 200 {
		t.Errorf("empty token config must accept unauthenticated requests, got %d", rec.Code)
	}
}
