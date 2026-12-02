# YellowSocks GUI

Windows / macOS desktop GUI client (Clash Verge style), built on
[Wails v2](https://wails.io), embedding the `core/` proxy engine from the
repository root directly (single process, single binary, no sidecar).

## Features

- **Engine management**: start/stop (Home page button, tray menu, auto-connect option)
- **Upstream protocols**: every SPP protocol (tcp/udp/rudp/ricmp/kcp/quic/rhttp/rdns),
  pingtunnel, and `spp_proto: "socks5"` to dial any SOCKS5 server directly (a core
  engine capability the CLI supports too)
- **System transparent proxy**: one click points system traffic at the local proxy
  (Windows registry + WinINET refresh, macOS networksetup); restored automatically
  when the engine stops or the app exits; leftovers from a hard kill are cleaned up
  on the next start
- **Launch at login** (Windows): registers an HKCU Run key and starts hidden to the
  tray with `--hidden` after login; together with "auto-connect" + "system proxy"
  this gives a transparent proxy at boot. If the exe moves, the registered path is
  corrected on the next start
- **TUN mode** (Windows): Clash Verge style global transparent proxy — wintun virtual
  adapter + tun2socks v2 (gVisor) userspace stack takes over all system traffic, so
  applications that ignore the system proxy (Firefox and friends) work with zero
  configuration; DNS on port 53 is hijacked to the engine's smart-split DNS; routing
  and statistics behave exactly as in system proxy mode (domestic direct /
  international proxied / permanent totals). Enabling needs one UAC elevation
  restart (implementation details below under "TUN mode implementation details")
- **Portable single file** (Windows): copy `yellowsocks-gui.exe` alone into any
  writable directory and run it; config.yaml / settings.json / stats.json / logs all
  land next to the exe; when that directory is read-only (Program Files, a signed
  .app bundle) the app falls back to the user directory and migrates the old data
  once (never overwriting existing files)
- **Settings page**: a form covering every CLI config item (upstream / listeners /
  DNS / routing / auth / API / statistics) plus YAML source mode, fully
  interchangeable with the CLI's config.yaml
- **Live statistics**: active connections, up/down rates and totals, 30-minute
  traffic chart (1 s polling)
- **System tray**: show main window / start-stop / system proxy switch / quit;
  closing the window minimizes to the tray

### TUN mode implementation details (Windows, `tun_windows.go`)

- Adapter `YellowSocks` (fixed GUID, reused persistently), addresses
  `198.18.0.1/30` + `fdfe:dcba:9876::1/126`, MTU 1500; wintun.dll is embedded in
  the exe and extracted next to it when enabled
- Routes: `0.0.0.0/1 + 128.0.0.0/1` (IPv6: `::/1 + 8000::/1`) go to TUN with the
  TUN address itself as next hop; upstream server IPs get a `/32` physical-gateway
  exception; the adapter DNS is set to the **peer address** `198.18.0.2` (packets
  for the local address never reach the adapter, which breaks the hijack — a trap
  we have already hit)
- Loop prevention: `core/netdial` binds every direct dial the engine makes
  (TCP/UDP, direct DNS, DoH, upstream) to the physical adapter with `IP_UNICAST_IF`
- Traffic pipeline: TUN → gVisor → custom Handler → port 53 hijacked to the
  engine's DNS listener, remaining TCP through the engine's SOCKS5 inbound
  CONNECT, UDP through UDP ASSOCIATE → the engine routes and accounts as usual
- Elevation: a full elevated restart (ShellExecute runas + a file handshake to
  confirm liveness; if the old instance sees no confirmation within 30 seconds it
  gives up); `EnableFrontendEvents()` distinguishes the GUI from a non-Wails
  environment
- Known limits: Firefox DoH bypassing the hijack falls back to GeoIP; launch at
  login + TUN raises a UAC prompt at logon; a hard kill leaves `/1` route remnants
  that are cleared the next time TUN is enabled; macOS is not wired up

## Stack

- **Desktop shell**: Wails v2.17.1 (WebView2 on Windows, WKWebView on macOS)
- **Frontend**: Vue 3 + TypeScript + Vite (no component library, hand-written styles)
- **System tray**: [energye/systray](https://github.com/energye/systray)
  (Wails v2 ships no tray; this community fork is designed to coexist with other UI
  frameworks)
- **Engine**: `github.com/esrrhs/yellowsocks/core` (referenced through `replace ../`
  against this repository's root module)

## Layout

```
guiapp/               # shared binding layer (this directory): app/tray/system proxy/launch at login/portable mode/frontend
├── app.go            # binding layer: engine start/stop/statistics/config IO, exposed to frontend JS
├── tray.go           # tray menu (show/start/stop/quit)
├── sysproxy*.go      # system transparent proxy (win registry / mac networksetup)
├── autostart_*.go    # launch at login (win Run key; unsupported elsewhere, returns an error)
├── portable.go       # portable mode: data files follow the exe + bootstrap Boot()
├── app_test.go       # binding-layer unit tests (config round-trip, engine start/stop, stats persistence)
└── frontend/         # Vue3 + TS frontend
    └── src/views/    # Home (status/stats/totals/traffic chart) Settings (YAML editing) About

windows/              # Windows shell project: main.go + wails.json + icons/manifest
macos/                # macOS shell project: main.go + wails.json + Info.plist
cli/                  # CLI
```

The frontend is authored in windows/frontend; after changes run
`bash scripts/sync-frontend.sh` to sync it to macos/frontend.

## Development

Requirements: Go 1.27+, Node 20+, Wails CLI
(`go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.1`).

```bash
cd windows    # or macos
wails dev                      # hot-reload development (frontend changes apply instantly)
wails build -webview2 embed    # production build (Windows embeds the WebView2 bootstrapper)
```

Artifacts land in `gui/build/bin/`: `yellowsocks-gui.exe` on Windows,
`yellowsocks-gui.app` on macOS.

## Configuration

The GUI's `config.yaml` has exactly the CLI's format and the two can be copied
between each other. Data files live in one of two modes:

- **Portable mode** (exe directory writable, the default for the single-file
  Windows distribution): everything is stored next to the exe;
- **Fallback mode** (exe directory read-only): stored in `%APPDATA%/YellowSocks/`
  or `~/Library/Application Support/YellowSocks/`.

The first launch writes a default config; traffic statistics go to `stats.json` in
the same directory by default (overridable with `stats_file` in the config). When
an installed build switches to portable mode, the old user-directory data is
migrated automatically.

Note: the engine always starts a DNS server, listening on `127.0.0.1:1053` by
default (port 53 needs root on macOS).

## Known limits

- macOS tray coexistence with the Wails event loop depends on energye/systray's
  darwin implementation; CI only verifies compilation and runtime behavior still
  needs validation on real hardware.
- macOS builds are unsigned and need a right-click open under Gatekeeper
  (`xattr -cr`); signing and notarization are planned for a later iteration.
- Closing the window minimizes to the tray; a real exit goes through "Quit" in the
  tray menu.
- Launch at login is Windows-only for now; macOS will use a LaunchAgent later.
- The binding tools generated by `wails build` / `wails generate module` compile
  with `-tags bindings`, where guiapp's `Boot()` is a no-op (otherwise the portable
  mode chdir would take the binding tool out of the project directory and binding
  generation would fail silently).
