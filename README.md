# hr-relay

<img src="docs/banner-good.jpeg">
I have an heart monitoring armband by COROS, that use via a simple html connecting to it via Google Chrome bluetooth BLE layer. But the armband had a bug that was ignored by Google Chrome up to now, but is not blocking with its version 157 released in 2026-11-11. Hr-relay is a simple workaround for this: it connects to the armband, ignoring the bug like the old Google Chrome, and re-emit it as a cleaned Bluetooh protocol that the new Chrome can use as it if was a proper armband. This can help other heart monitoring devices that may have a similar bug, and other browsers based on Chrome: Edge, Opera, Vivaldi, Samsung...

A tiny BLE heart-rate relay in Go. It connects to a Bluetooth heart-rate
monitor (chest strap, armband, watch) over a clean BlueZ stack and
**re-advertises itself as a plain, standard heart-rate belt**, forwarding every
measurement to whatever connects to it — typically a phone browser over Web
Bluetooth.

It exists because many cheap and mid-range heart-rate monitors are not clean
BLE peripherals: they stream proprietary telemetry on vendor characteristics
alongside the standard heart-rate data. Some phone Bluetooth stacks (notably
recent Chrome/Chromium on Android) choke on that extra traffic and never finish
subscribing. The relay sits in the middle and presents a single, textbook
`0x2A37` heart-rate characteristic — nothing else — so the buggy client only
ever sees a well-behaved device.

**This is not tied to any one app or any one strap.** Use it with any Web
Bluetooth web app (fitness apps, web players, dashboards) and any heart-rate
monitor that misbehaves when a phone connects to it directly.

## When you need it

Reach for the relay when a heart-rate monitor works fine with a dedicated app
or on a laptop, but a phone browser can connect and then hangs — usually
`startNotifications()` never resolves, or the heart rate never appears. Common
on budget straps that advertise vendor services (Nordic UART, "FitCast", etc.)
next to the standard Heart Rate service. If your strap already works in the
browser, you don't need this.

## How it works

```
[ HR strap ]  --BLE-->  hr-relay (Linux + BlueZ)  --BLE-->  phone browser
   (vendor noise)         cleans it up to a single            (sees a plain
                           standard 0x2A37 char               HR belt)
```

The relay is a BLE **central** to the strap and a BLE **peripheral** to the
phone. It forwards the raw Heart Rate Measurement bytes verbatim, so the data
is byte-for-byte the strap's own — zones, cadence, everything downstream works
unchanged.

## Build

Requires Go and a machine with a Bluetooth adapter (built and tested with BlueZ
5.85). Any Linux box with BLE works — a server, a Raspberry Pi, a laptop.

    go build -o hr-relay .

The release version lives in `main.go` (`version = "v1.2.0"`) and is shown by
`hr-relay -h` and in the HTTP snapshot. Override it for a test build with
`-ldflags "-X main.version=..."`.

## Usage

Start it (it advertises as **HR RELAY** by default), then in your web app pick
**HR RELAY** in the Bluetooth device chooser instead of the raw strap. The real
strap is usually not listed while the relay holds its link — that is expected.

1. Pick **HR RELAY** → the app subscribes and shows `--` (no heart rate yet).
2. Put the strap on and wear it. The relay's link comes up, it starts
   forwarding, and the heart rate appears live with no further action.

The `--` in step 1 is correct, not a failure: the relay forwards only real
measurements, so there is nothing to show until the strap is worn. It
reconnects to the strap automatically whenever it wakes up.

### Example: walkpadspeed

In [walkpadspeed](https://github.com/ColasNahaboo/walkpadspeed), tap the ❤ HR
box and pick **HR RELAY**. This is the setup the relay was first built and
validated for (see below), but any Web Bluetooth heart-rate consumer works the
same way.

## Flags

| flag | default | meaning |
|---|---|---|
| `-addr` | `D1:F9:A6:A2:FC:6D` | sensor address; empty to match by name prefix |
| `-name` | `COROS HEART RATE` | sensor advertised-name prefix (used when `-addr` is empty) |
| `-advertise-name` | `HR RELAY` | name shown in the phone's device chooser |
| `-retry-secs` | `5` | seconds between sensor reconnect attempts |
| `-stale-secs` | `300` | drop the sensor link after this long without data (0 disables) |
| `-watchdog-secs` | `600` | re-arm the BLE scan after this long with no scan result; the process exits only if the scan cannot be re-armed (the last-resort escape from a wedged BlueZ scan). `0` disables |
| `-deep-reset-secs` | `1200` | when the HTTP API is being polled and no advertisement has been seen for this long, power-cycle the Bluetooth adapter through BlueZ and restart (the escape from a controller-level wedge that a scan re-arm cannot fix). `0` disables |
| `-debug` | off | log every raw heart-rate notification |

Point it at your own strap with `-addr` (its MAC, from `bluetoothctl scan on`)
or `-name` (its advertised-name prefix). The defaults are the COROS strap this
was developed against.

## LAN HTTP API (optional)

The phone can also read the heart rate over Wi-Fi instead of the BLE hop
(which Chrome on Android drops after tens of seconds). Disabled by default;
enable it with an explicit LAN listen address:

    ./hr-relay -http 0.0.0.0:8890 -allow-any-bind

| flag / env | meaning |
|---|---|
| `-http` | listen address; must name a specific interface (refuses `0.0.0.0` unless `-allow-any-bind`) |
| `-http-origin` | optional comma-separated list of app origins allowed by CORS; when empty the requesting origin is echoed |
| `HR_RELAY_HTTP_TOKEN` | optional bearer token; when set, requests must carry it; never logged |

The examples, the systemd unit and the walkpadspeed client all use port
**8890**. It is not assigned to any common service; 8080 was dropped because
half the development servers in existence default to it.

Access control is by source address: only requests from the relay's own
/24 subnets (or loopback) are served — anything else gets `403`. On a home
LAN that is the natural boundary, so no token is required; set
`HR_RELAY_HTTP_TOKEN` as an extra gate if the network is less trusted.

One read-only endpoint:

    curl http://192.168.1.5:8890/api/v1/hr

    {"relayId":"3f9c1a2b","version":"v1.2.0","sensorConnected":true,
     "bpm":104,"sampleSeq":1234,"sampleAgeMs":250,
     "forwardErrors":0,"lastForwardOkMs":120}

`sampleSeq` increments on every upstream measurement (the client dedupes on
it); `relayId` changes when the process restarts so a client can reset its
dedupe; `bpm`/`sampleAgeMs` are `null` before the first sample;
`sensorConnected` reflects the strap subscription, not just the ACL.
walkpadspeed polls this once per second ("Connect over Wi-Fi" on the
Connections view). The /24 filter stops direct internet access, but never
port-forward the listener anyway — the feed is unauthenticated by default.

The relay logs rejected requests (with status and source address) and the
first successful request from each client, then throttles success lines to
one per five minutes so a 1 Hz poll does not flood the journal:

    journalctl --user -u hr-relay -f

### Phone cannot reach the API

The service being `active` only proves the process runs; a phone can be
blocked before its first request reaches the relay. Check in this order:

1. **Open the API directly on the phone**: `http://<relay-ip>:8890/api/v1/hr`.
   - JSON returned: network, Android and relay are fine; the remaining gate is
     the page's Local Network Access permission (next item).
   - `ERR_LOCAL_NETWORK_PERMISSION_MISSING`: Android itself blocked Chrome.
     Settings → Apps → Chrome → Permissions → Nearby devices → **Allow**.
   - Timeout: the phone is on another network/VLAN, or a VPN is capturing LAN
     traffic (disable it or allow local network access).
2. **Local Network Access** (Chrome/Edge 142+): an HTTPS page such as
   walkpad.fr may only read an `http://` LAN address after the "Look for and
   connect to any device on your local network" prompt is allowed, and the
   first fetch must come from the click. If it was denied, open the site
   controls (lock icon) → Permissions → Local network → **Allow**, reload,
   then reconnect.
3. **Use the IP, not a short name**: a phone using Private DNS may resolve
   `colas` at the ISP instead of the router. `10.0.0.2` always works.
4. **Same /24**: the API serves only sources in the relay's own /24 subnets.
   A phone on a guest VLAN gets `403`, visible in the journal as
   `HR API: ... -> 403`.

## Service

Runs as a systemd user service. If you only ever connect to the strap through
the relay (recommended when the direct path is broken), run it permanently:

    systemctl --user enable --now hr-relay   # run at boot and now
    systemctl --user disable --now hr-relay  # stand down and free the strap
    journalctl --user -u hr-relay -f
    systemctl --user restart hr-relay   # after code changes, or if advertising stalls

It needs no login session to stay up (systemd user lingering), and it survives
the strap sleeping: it keeps advertising and re-acquires the strap whenever it
wakes up. A quiet RF environment (strap off, no other BLE device around) no
longer restarts the process every ten minutes: the watchdog re-arms the BLE
scan and leaves the HTTP API and the advertisement running. It exits only if
the scan cannot be re-armed at all.

Some controller states are deeper than that (BlueZ says `Discovering: yes` but
delivers no advertisements at all, often with
`Bluetooth: hci0: Unexpected advertising set terminated event` in the kernel
log). When the app is actively polling and no advertisement has been seen for
`-deep-reset-secs`, the relay power-cycles the adapter through BlueZ and exits
so systemd re-registers the BLE service. This uses BlueZ's polkit permission
for the local user — it needs no root and no sudo rule. If a stricter policy
denies the property change, the log says `adapter power-cycle failed` and the
HTTP feed stays up.

### Surviving suspend/resume

If the relay host suspends (laptop lid, idle suspend), the BLE controller
power-cycles and the kernel silently kills the advertisement
(`Bluetooth: hci0: Unexpected advertising set terminated event`). The process
keeps running and its central side (scan/connect to the strap) recovers by
itself, but the peripheral side never re-advertises: the relay stays invisible
in the phone's device chooser even though everything looks "up".

The relay does not detect this itself, so pair it with a tiny resume watcher:
a systemd user service that listens for logind's resume signal
(`PrepareForSleep(false)`) and restarts the relay.

`~/.local/bin/hr-relay-resume-watch` (executable):

```bash
#!/usr/bin/env bash
# Watch logind for resume (PrepareForSleep(false)) and restart the BLE relay,
# whose advertisement dies silently across suspend/resume.
set -euo pipefail

SERVICE="${1:-hr-relay.service}"

watch_loop() {
    local awaiting=0
    stdbuf -oL dbus-monitor --system \
        "type='signal',interface='org.freedesktop.login1.Manager',member='PrepareForSleep'" 2>/dev/null |
        while IFS= read -r line; do
            if [[ "$line" == *"member=PrepareForSleep"* ]]; then
                awaiting=1
                continue
            fi
            if (( awaiting )) && [[ "$line" == *"boolean false"* ]]; then
                awaiting=0
                logger -t hr-relay-resume-watch "resume detected, restarting $SERVICE"
                systemctl --user restart "$SERVICE"
            fi
        done
}

while true; do
    watch_loop
    sleep 2
done
```

`~/.config/systemd/user/hr-relay-resume-watch.service`:

```ini
[Unit]
Description=BLE relay resume watcher (advertising dies across suspend)
After=hr-relay.service

[Service]
ExecStart=/home/YOU/.local/bin/hr-relay-resume-watch hr-relay.service
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
```

Then:

    systemctl --user daemon-reload
    systemctl --user enable --now hr-relay-resume-watch

You can verify it without suspending, by simulating the resume signal (it just
restarts the relay):

    dbus-send --system --type=signal /org/freedesktop/login1 \
        org.freedesktop.login1.Manager.PrepareForSleep boolean:false

(`gdbus monitor` does not see this signal for unprivileged users; `dbus-monitor`
in its fallback eavesdrop mode does.)

## Why it fixes the buggy-device case

Some straps stream notifications on vendor-service characteristics the phone
has no wrapper for. In affected Chromium builds each unexpected notification
throws inside the GATT layer and stalls the per-device queue, so the standard
characteristic's subscription write (the CCCD write) is never acknowledged and
`startNotifications()` hangs forever — even though the strap is perfectly
healthy and answers other stacks instantly.

The relay presents a single standard `0x2A37` characteristic and nothing else,
so the broken dispatch path is never exercised. Validated end-to-end on the
affected Chrome 157 build (2026-11-15): the phone's `startNotifications`
completes (`onDescriptorWrite status:0`) and live heart rate flows once the
strap is worn — the first method that worked reliably where direct connection,
Vivaldi and Edge all failed. A full trace of the underlying Chrome regression is
in
[walkpadspeed/docs/bugreport-google-chrome-v157.md](https://github.com/ColasNahaboo/walkpadspeed/blob/main/docs/bugreport-google-chrome-v157.md).

## Coexistence

The strap streams to exactly **one central at a time**: when the phone's
browser connects to the strap directly and subscribes, the strap stops
notifying the relay (and vice versa). With the relay running, its staleness
watchdog then drops and re-subscribes every ~60 s, which would rip the stream
away from a direct connection mid-workout. So run **either** the relay **or** a
direct app-to-strap connection, never both — and always pick **HR RELAY** in
the browser's device chooser, never the raw strap, while the relay runs.

## AI Co-Design Disclosure

![Co-Designed with AI](https://img.shields.io/badge/Co--Designed%20with-AI-blueviolet?style=flat-square&logo=openai)

This repository is developed by me, a human hobbyist in my personal time in close collaboration with various AI programming assistants. System architecture, logic design, and final reviews are handled by me, while code scaffolding, repetitive tasks, and standard styling are co-piloted by AI. AI contributions are commited under their model name, and can be quite verbose for tracability.

## License

MIT License - (c) 2026 Colas Nahaboo.
In a nutshell: do whatever you want with this, credit me if you please, but expect no warranty.

## History

- **v1.2.0** — fixed the wedged Bluetooth adapter/scan state: the relay
  re-arms the scan and, while the API is being polled, power-cycles the
  adapter automatically. The HTTP API moved to port 8890.
- **v1.1.0** — added the optional LAN HTTP snapshot API.
- **v1.0.0** — initial release: strap over BLE, re-advertised to the phone as
  a standard heart-rate belt.
