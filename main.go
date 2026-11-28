// hr-relay — BLE heart-rate relay.
//
// Central role: connects to a standard BLE heart-rate sensor (a COROS strap
// here) and subscribes to its Heart Rate Measurement characteristic.
// Peripheral role: advertises the standard Heart Rate service and forwards
// every measurement to any connected GATT client, e.g. Chrome's Web
// Bluetooth on the phone. The phone sees an ordinary heart-rate belt, so
// walkpadspeed needs no changes.
//
// Why it exists: Chrome's Web Bluetooth path to the strap can wedge — the
// link attaches instantly to a stale connection and startNotifications
// never completes — while other BLE stacks (this machine's BlueZ, nRF
// Connect on the phone) talk to the same strap fine. The relay moves the
// strap subscription to BlueZ here, and the phone only ever talks to this
// machine.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"tinygo.org/x/bluetooth"
)

// version is the release version, shown by -h and in the HTTP snapshot.
// Override at build time with -ldflags "-X main.version=...".
var version = "v1.2.0"

var adapter = bluetooth.DefaultAdapter

var (
	strapAddr = flag.String("addr", "D1:F9:A6:A2:FC:6D",
		"sensor address; empty to match by name prefix instead")
	strapName = flag.String("name", "COROS HEART RATE",
		"sensor advertised-name prefix (used when -addr is empty)")
	advName = flag.String("advertise-name", "HR RELAY",
		"name shown in the phone's device chooser")
	retrySecs = flag.Int("retry-secs", 5, "seconds between sensor reconnect attempts")
	staleSecs = flag.Int("stale-secs", 300,
		"drop the sensor link after this long without data (0 disables)")
	watchdogSecs = flag.Int("watchdog-secs", 600,
		"re-arm the BLE scan after this long with no scan result (0 disables; the process exits only if re-arming fails)")
	deepResetSecs = flag.Int("deep-reset-secs", 1200,
		"power-cycle the Bluetooth adapter and restart after this long with no scan result while the HTTP API is being polled (0 disables)")
	debug = flag.Bool("debug", false, "log every heart-rate notification")
)

func must(what string, err error) {
	if err != nil {
		log.Fatalf("fatal: %s: %v", what, err)
	}
}

// parseBPM extracts the heart rate from a Heart Rate Measurement payload:
// a flags byte, then a uint8 (or uint16, flags bit 0) bpm value.
func parseBPM(data []byte) int {
	if len(data) < 2 {
		return 0
	}
	if data[0]&0x01 != 0 {
		if len(data) < 3 {
			return 0
		}
		return int(data[1]) | int(data[2])<<8
	}
	return int(data[1])
}

type relay struct {
	mu              sync.Mutex
	hrm             *bluetooth.Characteristic // server-side characteristic to notify
	lastBeat        time.Time
	lastBPM         int
	sampleSeq       uint64 // increments on every upstream measurement
	sensorConnected bool   // true only while the subscribe/forward session is live
	lastForwardOk   time.Time
	forwardErrors   int
	lastAPI         time.Time // last served HTTP request; see apiActiveWithin
	progress        func()    // fed to the watchdog on every sensor beat
}

// noteAPI records that the HTTP feed was actually served. The watchdog only
// performs a deep Bluetooth reset when somebody is polling: an idle relay in a
// quiet room must not power-cycle the adapter forever.
func (r *relay) noteAPI() {
	r.mu.Lock()
	r.lastAPI = time.Now()
	r.mu.Unlock()
}

func (r *relay) apiActiveWithin(d time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.lastAPI.IsZero() && time.Since(r.lastAPI) <= d
}

// deepResetWanted reports whether the watchdog should power-cycle the
// adapter: a long scan silence, somebody actually polling, and no live strap
// subscription (a connected strap means the central link is fine).
func deepResetWanted(silentFor time.Duration, deepResetSecs int, apiActive, sensorUp bool) bool {
	if deepResetSecs <= 0 || !apiActive || sensorUp {
		return false
	}
	return silentFor > time.Duration(deepResetSecs)*time.Second
}

// snapshot copies the relay state for the HTTP API under the mutex.
func (r *relay) snapshot(relayId string) hrSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := hrSnapshot{
		RelayId:         relayId,
		Version:         version,
		SensorConnected: r.sensorConnected,
		SampleSeq:       r.sampleSeq,
		ForwardErrors:   r.forwardErrors,
	}
	if r.sampleSeq > 0 {
		bpm := r.lastBPM
		age := time.Since(r.lastBeat).Milliseconds()
		snap.BPM = &bpm
		snap.SampleAgeMs = &age
	}
	if !r.lastForwardOk.IsZero() {
		age := time.Since(r.lastForwardOk).Milliseconds()
		snap.LastForwardOkMs = &age
	}
	return snap
}

// onSensorData forwards one measurement to all connected clients (the
// phone's Chrome) and keeps the staleness watchdog fed.
func (r *relay) onSensorData(data []byte) {
	r.mu.Lock()
	r.lastBeat = time.Now()
	r.sampleSeq++
	bpm := parseBPM(data)
	changed := bpm != r.lastBPM
	r.lastBPM = bpm
	progress := r.progress
	r.mu.Unlock()

	if progress != nil {
		progress() // a live strap keeps the watchdog happy even while scanning is idle
	}

	if changed {
		log.Printf("HR %d bpm", bpm)
	}
	if *debug {
		log.Printf("HR raw % x", data)
	}
	if r.hrm != nil {
		if _, err := r.hrm.Write(data); err != nil {
			r.mu.Lock()
			r.forwardErrors++
			n := r.forwardErrors
			r.mu.Unlock()
			log.Printf("forwarding to clients failed (%d total): %v", n, err)
		} else {
			r.mu.Lock()
			r.lastForwardOk = time.Now()
			r.mu.Unlock()
		}
	}
}

// startPeripheral registers the standard Heart Rate service (0x180D); its
// measurement characteristic is what the phone's Chrome subscribes to.
func (r *relay) startPeripheral() {
	var hrm bluetooth.Characteristic
	must("register heart-rate service", adapter.AddService(&bluetooth.Service{
		UUID: bluetooth.ServiceUUIDHeartRate,
		Characteristics: []bluetooth.CharacteristicConfig{{
			Handle: &hrm,
			UUID:   bluetooth.CharacteristicUUIDHeartRateMeasurement,
			Value:  []byte{0, 0},
			Flags:  bluetooth.CharacteristicNotifyPermission | bluetooth.CharacteristicReadPermission,
		}},
	}))
	r.mu.Lock()
	r.hrm = &hrm
	r.mu.Unlock()
}

// startAdvertising makes the relay visible in the phone's device chooser.
// The Heart Rate service UUID in the payload is what Chrome's
// requestDevice({services: ['heart_rate']}) filter matches.
func (r *relay) startAdvertising() {
	adv := adapter.DefaultAdvertisement()
	must("configure advertisement", adv.Configure(bluetooth.AdvertisementOptions{
		LocalName:    *advName,
		ServiceUUIDs: []bluetooth.UUID{bluetooth.ServiceUUIDHeartRate},
	}))
	must("start advertisement", adv.Start())
	log.Printf("advertising as %q (heart-rate service 0x180D)", *advName)
}

// startScan starts one long-lived scan and never stops it. The BlueZ
// adapter.Scan call is not cancellable: the old per-attempt scan stopped on a
// timeout, the next Scan then raced the still-live previous one and failed
// with "Operation already in progress" forever (observed: 1140 retries and a
// 6 h stall on 2026-11-20). Scanning continuously removes the race entirely;
// matching advertisements are pushed to the returned channel.
func startScan(progress, scanStart func()) chan bluetooth.ScanResult {
	results := make(chan bluetooth.ScanResult, 16)
	go func() {
		for {
			scanStart()
			err := adapter.Scan(func(a *bluetooth.Adapter, res bluetooth.ScanResult) {
				progress() // any advertisement proves the scan loop is alive
				select {
				case results <- res:
				default:
				}
			})
			log.Printf("scan ended: %v — restarting scan in %ds", err, *retrySecs)
			time.Sleep(time.Duration(*retrySecs) * time.Second)
		}
	}()
	return results
}

// resolveSensor connects to a seen advertisement and resolves the Heart Rate
// Measurement characteristic.
func resolveSensor(res bluetooth.ScanResult) (bluetooth.Device, bluetooth.DeviceCharacteristic, error) {
	fail := func(err error) (bluetooth.Device, bluetooth.DeviceCharacteristic, error) {
		return bluetooth.Device{}, bluetooth.DeviceCharacteristic{}, err
	}

	log.Printf("sensor found: %s (%s, %d dBm)", res.LocalName(), res.Address.String(), res.RSSI)

	dev, err := adapter.Connect(res.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return fail(fmt.Errorf("connect: %w", err))
	}

	srvcs, err := dev.DiscoverServices([]bluetooth.UUID{bluetooth.ServiceUUIDHeartRate})
	if err != nil {
		dev.Disconnect()
		return fail(fmt.Errorf("discover services: %w", err))
	}
	if len(srvcs) == 0 {
		dev.Disconnect()
		return fail(fmt.Errorf("no heart-rate service"))
	}
	chars, err := srvcs[0].DiscoverCharacteristics([]bluetooth.UUID{bluetooth.CharacteristicUUIDHeartRateMeasurement})
	if err != nil {
		dev.Disconnect()
		return fail(fmt.Errorf("discover characteristics: %w", err))
	}
	if len(chars) == 0 {
		dev.Disconnect()
		return fail(fmt.Errorf("no heart-rate measurement characteristic"))
	}
	return dev, chars[0], nil
}

// forward subscribes to the sensor's notifications and blocks until the link
// goes bad (no data for staleSecs) or the subscription errors.
func (r *relay) forward(dev bluetooth.Device, char bluetooth.DeviceCharacteristic) error {
	r.mu.Lock()
	r.lastBeat = time.Now()
	r.lastBPM = 0
	r.mu.Unlock()

	if err := char.EnableNotifications(func(buf []byte) {
		r.onSensorData(buf)
	}); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	r.mu.Lock()
	r.sensorConnected = true
	r.mu.Unlock()
	log.Printf("subscribed to sensor heart-rate notifications")

	for {
		time.Sleep(time.Second)
		if *staleSecs <= 0 {
			continue
		}
		r.mu.Lock()
		last := r.lastBeat
		r.mu.Unlock()
		if time.Since(last) > time.Duration(*staleSecs)*time.Second {
			return fmt.Errorf("no heart-rate data for %s (strap off/asleep or link dead)",
				time.Since(last).Round(time.Second))
		}
	}
}

func matchSensor(res bluetooth.ScanResult) bool {
	if *strapAddr != "" {
		return res.Address.String() == strings.ToUpper(*strapAddr)
	}
	return strings.HasPrefix(res.LocalName(), *strapName)
}

func sensorLabel() string {
	if *strapAddr != "" {
		return *strapAddr
	}
	return "name " + *strapName
}

func main() {
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "hr-relay %s — BLE heart-rate relay\n\n", version)
		fmt.Fprintf(out, "Usage: %s [flags]\n\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	log.SetFlags(log.Ldate | log.Ltime)

	must("enable BLE stack", adapter.Enable())

	r := &relay{lastBeat: time.Now()}

	// Must be set before startAdvertising: the BlueZ backend only starts its
	// D-Bus signal loop when a handler is already registered, so without this
	// the relay is blind to the phone connecting or dropping.
	//
	// BlueZ also fires Connected=false property changes for devices merely
	// discovered while scanning, so only a drop of a client we saw connect is
	// a real disconnect.
	var clientMu sync.Mutex
	clients := map[string]bool{}
	adapter.SetConnectionStateHandler(func(dev bluetooth.Device, state bluetooth.ConnectionState) {
		addr := dev.Address.String()
		if *strapAddr != "" && addr == strings.ToUpper(*strapAddr) {
			// Our own central link to the strap — logging it as a "client"
			// made strap ACLs indistinguishable from phone ACLs.
			if !state.Connected {
				log.Printf("sensor link lost (ACL): %s", addr)
			}
			return
		}
		clientMu.Lock()
		defer clientMu.Unlock()
		if state.Connected {
			clients[addr] = true
			log.Printf("phone client connected: %s", addr)
			return
		}
		if !clients[addr] {
			return
		}
		delete(clients, addr)
		why := "disconnected"
		if state.Err != nil {
			why = state.Err.Error()
		}
		log.Printf("phone client disconnected: %s (%s)", addr, why)
	})

	r.startAdvertising()
	r.startPeripheral()

	httpCfg, err := loadHTTPConfig()
	if err != nil {
		log.Fatalf("HTTP config: %v", err)
	}
	if httpCfg != nil {
		startHTTP(r, httpCfg, newRelayId())
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("shutting down")
		os.Exit(0)
	}()

	var progressMu sync.Mutex
	lastProgress := time.Now()
	lastScanStart := time.Now()
	markProgress := func() {
		progressMu.Lock()
		lastProgress = time.Now()
		progressMu.Unlock()
	}
	markScanStart := func() {
		progressMu.Lock()
		lastScanStart = time.Now()
		progressMu.Unlock()
	}
	stalled := func() (time.Duration, time.Duration, bool) {
		progressMu.Lock()
		defer progressMu.Unlock()
		return time.Since(lastProgress), time.Since(lastScanStart),
			time.Since(lastProgress) > time.Duration(*watchdogSecs)*time.Second &&
				time.Since(lastScanStart) > time.Duration(*watchdogSecs)*time.Second
	}

	r.mu.Lock()
	r.progress = markProgress
	r.mu.Unlock()

	results := startScan(markProgress, markScanStart)

	if *watchdogSecs > 0 || *deepResetSecs > 0 {
		go func() {
			for {
				time.Sleep(30 * time.Second)
				p, s, bad := stalled()

				// Deeper escape: a plain scan re-arm does not reset the
				// controller's wedged LE state (observed 2026-11-28: the
				// adapter reported "Discovering: yes" but delivered zero
				// advertisements until Powered=false/true). Do that only when
				// somebody is actively polling the feed and the strap link is
				// down, so a quiet room does not churn the adapter forever.
				r.mu.Lock()
				sensorUp := r.sensorConnected
				r.mu.Unlock()
				if deepResetWanted(p, *deepResetSecs, r.apiActiveWithin(5*time.Minute), sensorUp) {
					log.Printf("watchdog: no scan result for %s while the API is being polled — power-cycling the Bluetooth adapter",
						p.Round(time.Second))
					if err := powerCycleAdapter(); err != nil {
						log.Printf("watchdog: adapter power-cycle failed: %v — will retry", err)
						time.Sleep(time.Minute)
						continue
					}
					log.Printf("watchdog: adapter power-cycled — restarting the process to re-register BLE")
					os.Exit(1)
				}

				if *watchdogSecs <= 0 || !bad {
					continue
				}
				// A quiet RF environment (strap off, no other BLE device
				// around) is indistinguishable from a wedged scan by results
				// alone. Re-arm the central scan instead of killing the
				// process: the phone stays connected over Wi-Fi and BLE
				// clients keep their advertisement the whole time. Only a
				// scan that refuses to come back is fatal.
				log.Printf("watchdog: no scan result for %s and no scan restart for %s — re-arming the scan",
					p.Round(time.Second), s.Round(time.Second))
				if err := adapter.StopScan(); err != nil {
					log.Printf("watchdog: StopScan: %v (will retry on the next check)", err)
					continue
				}
				rearmed := false
				for i := 0; i < 30; i++ {
					time.Sleep(time.Second)
					if _, _, stillBad := stalled(); !stillBad {
						log.Printf("watchdog: scan re-armed")
						rearmed = true
						break
					}
				}
				if !rearmed {
					log.Fatalf("watchdog: scan did not restart after re-arm — restarting process")
				}
			}
		}()
	}

	for {
		res := <-results
		markProgress()
		if !matchSensor(res) {
			continue
		}

		dev, char, err := resolveSensor(res)
		if err != nil {
			log.Printf("sensor not usable: %v — waiting for next advertisement", err)
			continue
		}
		log.Printf("sensor connected: %s", dev.Address.String())
		if err := r.forward(dev, char); err != nil {
			log.Printf("sensor link lost: %v — reconnecting", err)
		}
		r.mu.Lock()
		r.sensorConnected = false
		r.mu.Unlock()
		dev.Disconnect()
		time.Sleep(time.Duration(*retrySecs) * time.Second)
	}
}
