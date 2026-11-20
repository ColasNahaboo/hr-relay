// Opt-in LAN HTTP API: a read-only JSON snapshot of the heart-rate feed so
// walkpadspeed can poll the strap over Wi-Fi instead of the unreliable
// phone-to-relay BLE hop (plans/001 + 002 in the walkpadspeed repo).
//
// Disabled unless -http is given an explicit listen address. Requires
// HR_RELAY_HTTP_TOKEN and -http-origin. Never logs the token.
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
	"time"
)

var (
	httpAddr = flag.String("http", "",
		"enable the LAN HR API on this explicit listen address (e.g. 192.168.1.5:8080); empty disables it")
	httpOrigin = flag.String("http-origin", "",
		"comma-separated app origins allowed by CORS (e.g. https://example.org); empty echoes the requesting origin (token still required)")
	allowAnyBind = flag.Bool("allow-any-bind", false,
		"permit -http to bind all interfaces (reviewed operator decision only)")
)

// httpConfig is validated once at startup; the handler never re-reads flags.
type httpConfig struct {
	addr   string
	origin string
	token  string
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
		return nil, errors.New("-http must name an explicit LAN address (refusing all-interfaces bind; use -allow-any-bind to override)")
	}
	token := os.Getenv("HR_RELAY_HTTP_TOKEN")
	if token == "" {
		return nil, errors.New("-http requires HR_RELAY_HTTP_TOKEN to be set")
	}
	// Empty origin: echo the requesting origin. The bearer token is the real
	// gate; CORS only stops other *pages* the user happens to have open from
	// reading the feed, and a browser never sends a cross-origin header the
	// user did not originate. Needed when the app's own origin is dynamic
	// (served from a LAN box whose IP changes).
	return &httpConfig{addr: *httpAddr, origin: *httpOrigin, token: token}, nil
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

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git rev-parse --short HEAD)".
var version = "dev"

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

// hrHandler is the /api/v1/hr handler, factored out for tests.
func hrHandler(r *relay, cfg *httpConfig, relayId string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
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
		got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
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
	log.Printf("HR API listening on http://%s/api/v1/hr (origin %s)", cfg.addr, cfg.origin)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP listener failed: %v", err)
		}
	}()
}
