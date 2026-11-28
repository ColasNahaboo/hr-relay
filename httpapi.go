// Opt-in LAN HTTP API: a read-only JSON snapshot of the heart-rate feed so
// walkpadspeed can poll the strap over Wi-Fi instead of the unreliable
// phone-to-relay BLE hop (plans/001 + 002 in the walkpadspeed repo).
//
// Disabled unless -http is given an explicit listen address. Access control:
// only requests from the relay's own /24 subnets (or loopback) are served;
// HR_RELAY_HTTP_TOKEN is an optional extra gate on top. Never logs the token.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	httpAddr = flag.String("http", "",
		"enable the LAN HR API on this listen address (e.g. 0.0.0.0:8890); empty disables it")
	httpOrigin = flag.String("http-origin", "",
		"comma-separated app origins allowed by CORS (e.g. https://example.org); empty echoes the requesting origin")
	allowAnyBind = flag.Bool("allow-any-bind", false,
		"permit -http to bind all interfaces (requests are still filtered to the relay's /24 subnets)")
)

// httpConfig is validated once at startup; the handler never re-reads flags.
// lanFilter is injectable for tests; production uses the /24 source check.
type httpConfig struct {
	addr      string
	origin    string
	token     string
	lanFilter func(remoteAddr string) bool
}

func loadHTTPConfig() (*httpConfig, error) {
	if *httpAddr == "" {
		return nil, nil // disabled
	}
	host, _, err := net.SplitHostPort(*httpAddr)
	if err != nil {
		return nil, fmt.Errorf("-http: %w", err)
	}
	if !*allowAnyBind && (host == "0.0.0.0" || host == "::" || host == "") {
		return nil, errors.New("-http must name an explicit LAN address (use -allow-any-bind to bind all interfaces; the /24 source filter still applies)")
	}
	// Empty origin: echo the requesting origin. The /24 source filter is the
	// gate; CORS only stops other *pages* the user happens to have open from
	// reading the feed. Needed when the app's own origin is dynamic (served
	// from a LAN box whose IP changes).
	token := os.Getenv("HR_RELAY_HTTP_TOKEN") // optional extra gate
	return &httpConfig{
		addr:      *httpAddr,
		origin:    *httpOrigin,
		token:     token,
		lanFilter: func(ra string) bool { return sameLan(ra, lanSubnets()) },
	}, nil
}

// lanSubnets returns the /24 network of every non-loopback IPv4 interface
// address, plus loopback: the only sources the API serves.
func lanSubnets() []*net.IPNet {
	var nets []*net.IPNet
	ifaces, err := net.Interfaces()
	if err != nil {
		return nets
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipnet.IP.To4()
			if v4 == nil || v4.IsLoopback() {
				continue
			}
			_, subnet, err := net.ParseCIDR(fmt.Sprintf("%s/24", v4.String()))
			if err == nil {
				nets = append(nets, subnet)
			}
		}
	}
	return nets
}

// sameLan reports whether the request's source address is loopback or in one
// of the relay's /24 subnets.
func sameLan(remoteAddr string, nets []*net.IPNet) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// allowOrigin returns the Access-Control-Allow-Origin value for req, or ""
// when the request's origin is not allowed.
func (c *httpConfig) allowOrigin(req *http.Request) string {
	origin := req.Header.Get("Origin")
	if origin == "" {
		return ""
	}
	if c.origin == "" {
		return origin
	}
	for _, o := range strings.Split(c.origin, ",") {
		if strings.TrimSpace(o) == origin {
			return origin
		}
	}
	return ""
}

// newRelayId returns a random id, unique per process, so a client can tell a
// restarted relay (whose sampleSeq starts over) from a stalled one.
func newRelayId() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "ffffffff"
	}
	return hex.EncodeToString(b)
}

// hrSnapshot is the JSON body of GET /api/v1/hr.
type hrSnapshot struct {
	RelayId         string `json:"relayId"`
	Version         string `json:"version"`
	SensorConnected bool   `json:"sensorConnected"`
	BPM             *int   `json:"bpm"`
	SampleSeq       uint64 `json:"sampleSeq"`
	SampleAgeMs     *int64 `json:"sampleAgeMs"`
	ForwardErrors   int    `json:"forwardErrors"`
	LastForwardOkMs *int64 `json:"lastForwardOkMs"`
}

// apiLog rate-limits request logging: walkpadspeed polls at 1 Hz, so one
// journal line per request would bury the BLE events. The first request from
// each client is always logged, then at most once per interval; rejections
// (the phone on the wrong subnet, a missing token) are logged more eagerly.
type apiLogState struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

var apiLog = &apiLogState{seen: map[string]time.Time{}}

func (l *apiLogState) allow(key string, every time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if t, ok := l.seen[key]; ok && now.Sub(t) < every {
		return false
	}
	l.seen[key] = now
	return true
}

func sourceIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// statusWriter records the status code so the handler can log the outcome.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// hrHandler is the /api/v1/hr handler, factored out for tests.
func hrHandler(r *relay, cfg *httpConfig, relayId string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		w = rec
		defer func() {
			if req.Method == http.MethodOptions {
				return
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			key := fmt.Sprintf("%s:%d", sourceIP(req.RemoteAddr), status)
			if status == http.StatusOK {
				if apiLog.allow("ok:"+key, 5*time.Minute) {
					origin := req.Header.Get("Origin")
					if origin == "" {
						origin = "none"
					}
					log.Printf("HR API: serving %s for %s (origin %s)", req.RemoteAddr, req.Host, origin)
				}
			} else if apiLog.allow("err:"+key, time.Minute) {
				log.Printf("HR API: %s %s from %s -> %d", req.Method, req.URL.Path, req.RemoteAddr, status)
			}
		}()
		w.Header().Set("Vary", "Origin")
		if allow := cfg.allowOrigin(req); allow != "" {
			w.Header().Set("Access-Control-Allow-Origin", allow)
		}
		switch req.Method {
		case http.MethodOptions:
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodGet:
		default:
			w.Header().Set("Allow", "GET, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.lanFilter != nil && !cfg.lanFilter(req.RemoteAddr) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if cfg.token != "" {
			got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		r.noteAPI()
		snap := r.snapshot(relayId)
		body, err := json.Marshal(snap)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(body)
	}
}

// startHTTP serves the API on cfg.addr without blocking. A configured
// listener that cannot bind is fatal: advertising an API that is down is
// worse than no API.
func startHTTP(r *relay, cfg *httpConfig, relayId string) {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/hr", hrHandler(r, cfg, relayId))

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("HR API listening on http://%s/api/v1/hr (LAN /24 filter, origins %s)", cfg.addr, originLabel(cfg.origin))
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP listener failed: %v", err)
		}
	}()
}

func originLabel(o string) string {
	if o == "" {
		return "echo"
	}
	return o
}
