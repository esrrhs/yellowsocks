# YellowSocks for Windows — Feature Guide


The Windows client is the same YellowSocks engine behind a desktop UI, a system
tray icon and an optional TUN capture driver. `config.yaml` has exactly the
format the CLI reads, and the statistics API is identical, so a setup can move
between the two freely. This guide walks through every feature of the app; the
CLI, the config format and the API endpoints themselves are documented in
[USAGE.md](USAGE.md).

- [Installation and layout](#installation-and-layout)
- [The window](#the-window)
- [Home](#home)
- [Connections](#connections)
- [Nodes](#nodes)
- [Logs](#logs)
- [Settings](#settings)
- [Statistics](#statistics)
- [About](#about)
- [System tray](#system-tray)
- [System proxy](#system-proxy)
- [TUN mode](#tun-mode)
- [Process attribution](#process-attribution)
- [The watchdog pair and updates](#the-watchdog-pair-and-updates)
- [Data files and logs](#data-files-and-logs)
- [Statistics API and dashboard](#statistics-api-and-dashboard)
- [Known limits](#known-limits)

## Installation and layout

`yellowsocks-gui.exe`, `yellowsocks-watchdog.exe`, `wintun.dll` and
`config.yaml` in one directory are a complete installation. Everything the app
writes — `settings.json`, `stats.json`, the log files — lands in the same
directory (portable mode). When that directory is read-only (Program Files, a
read-only USB stick) the per-user directory `%APPDATA%\YellowSocks` is used
instead, and a fresh portable directory adopts the data files from there once.

- **First launch** writes a commented `config.yaml` in the CLI format. Edit it
  from the Settings page, or with any text editor.
- **Single instance.** Starting the exe again does not open a second copy — the
  running window is brought to the front instead.
- **Closing the window** hides it to the tray; the engine keeps running. The
  tray icon is the way back in (left click or the menu item).
- **Launch at login** registers a scheduled task (`YellowSocks`) that starts
  the app at the highest available privileges with `--hidden`, so the window
  opens in the tray without a UAC prompt.
- **Elevation.** TUN mode needs administrator rights. Switching it on from an
  unelevated window asks for UAC once; on confirmation the app restarts as an
  elevated copy and brings the adapter up there (the engine starts again in
  the new process; saved settings carry over).

## The window

The sidebar lists **Home, Connections, Nodes, Logs, Settings, Statistics,
About** in that order.
Pages stay alive in the background: each one pauses its polling while hidden
and takes a fresh sample the moment it is shown, so switching tabs is instant
and the first paint is never stale.

The footer holds two persistent settings that apply to the whole app (tray
included):

- **Theme** — Follow (follow the OS), Dark, Light.
- **Language** — English only. The UI ships in English with no language
  switch.

The top-right button starts or stops the proxy engine (Start / Stop proxy,
with `Working…` while a start or stop is in flight). It turns red while the
engine is running. Engine failures are reported on the Home page, not here.

## Home

**Routing mode** — a segmented control picks how the engine decides:

| Mode | Behavior |
| --- | --- |
| Rules | Domestic direct, international proxied: rules, GeoIP and domain lists decide per destination (the default). |
| Global | Everything except LAN and loopback goes through the upstream. |
| Direct | Everything goes out directly, no proxy; useful to compare or to keep the port layout while bypassing. |

When the self-check has seen a working exit, a chip next to the mode shows
`Exit {latency} · {IP} · {country} · {city}` — the address your proxied traffic
actually leaves from, measured through the real path.

**Switches** — each is a read-back toggle (the app shows what the backend
confirms, not what was clicked):

| Switch | What it does |
| --- | --- |
| System transparent proxy | Registers the local HTTP/SOCKS endpoints in the Windows per-user proxy settings and refreshes WinINET, so browsers and WinINET apps use the proxy immediately. Registers nothing while TUN captures everything (see below). |
| Auto-connect | Start the engine with the app (including a launch-at-login start). |
| Launch at login | Registers/unregisters the elevated logon task. The OS registry is the source of truth; the switch reflects it. |
| TUN mode | Brings the capture adapter up (next to the switch: Bringing up… while starting, Auto-retrying… while the retry ladder runs, Failed, click retry after it gives up; the switch turns red on failure). |
| System proxy guard | Keeps the system proxy registration pointed at this app. While on, another program overwriting the registry is repaired within 30 seconds — which also means you cannot switch the system proxy off from the Windows settings page while it is enabled. Opt-in, off by default. |

Failed toggles raise a banner with the backend's error text instead of failing
silently.

**Metric cards** — Active connections (with the lifetime maximum as the gauge
ceiling, split into domestic / international), Upload rate and Download rate
(same split, ceiling = lifetime peak), Session upload, Session download,
Uptime.

**Traffic, last 30 minutes** — four curves: upload·domestic, upload·international
(dashed), download·domestic, download·international (dashed), one-second
resolution, kept across engine restarts for the window's lifetime.

## Connections

Three tabs, all polling once a second:

**Connections — live sessions.** Each row is one active proxied connection:

| Column | Content |
| --- | --- |
| Domain | The domain (recovered from the DNS hijack or sniffed from TLS SNI) with the port, and the connected address underneath. A bare address has no line underneath. |
| Client | The owning application (icon + exe name) when attribution succeeded, the client address otherwise. |
| Decision | direct / proxy, matching the routing decision for that connection. |
| Node | The upstream node that carried it (empty for direct connections). |
| Upload / Download | Live rate (primary) and the bytes this connection has carried so far. |
| Age | Time since the connection was accepted. |

Above the table: a search box (domain, client, process, node), All / Proxy /
Direct chips with per-filter counts, and `{n} / {m} rows` where `m` is the
engine's own active count — the returned list is capped, and the counter says
so instead of pretending the table holds everything.

**Every column sorts.** Click a header: text columns go A→Z first, numeric
columns largest-first, clicking the same header flips the direction, and the
active header shows ▴/▾. Rows with equal values keep a stable order, so the
one-second refresh never reshuffles the table under the cursor.

**Applications — per process.** One row per application with traffic: 7
sortable columns (Application, Upload, Download, Total, Domestic,
International, Connections). Domestic/International show that side's live
rates plus its cumulative bytes.

**Destinations — per destination.** Active connections grouped the same way the
Statistics page groups them (vendor table, then registrable domain, with a
pinned Unidentified addresses bucket for bare addresses), showing each
destination's live rates and carried bytes. Click a row to expand the member
hostnames (largest first, top 8 shown with a count of the rest). Sort chips
above the list order the rows by Name, Rate (the default, busiest first),
↑Upload, ↓Download or Total; the Unidentified addresses bucket stays pinned
last whatever the order.

## Nodes

The upstream list with priority-based failover: lower priority numbers win,
the engine preempts back to a better tier when a node recovers, and within one
tier higher bandwidth is preferred. SOCKS5 nodes dial directly with their own
credentials; SPP nodes speak the tunnel protocols of the CLI.

- **Add node / Save.** Save validates and writes the `nodes:` list into
  `config.yaml` (legacy flat `spp_*` keys are stripped); changes take effect
  on the next engine start. Save stays disabled until something changed.
- **Row contents.** Name (Unnamed node when blank), type chip (SOCKS5 server /
  SPP channel), address, a status: green dot with `{ms}` after a real SOCKS5
  handshake + HTTP GET probe (every 3 s), Unavailable when the probe fails,
  Pending probe before the first round.
- **Editing.** Click a row to expand the form: Name, Address; SOCKS5 adds Port,
  Username, Password (leave empty for no auth); SPP adds Protocol (tcp, udp,
  rudp, ricmp, kcp, quic, rhttp, rdns, pingtunnel) and Key; both share Priority
  and Bandwidth (Mbps). Validation errors name the offending node (node
  #{n}…).
- **Node traffic.** A table of per-node traffic: Node, Connections, Upload,
  Download, Last activity, with a Total footer row.

## Logs

The engine's log files, tailed live:

- Level filter All / INFO / WARN / ERROR / DEBUG, and a search box matching
  message, level and file name (case-insensitive).
- Up to 500 newest lines, re-read every second while the page is visible.
- Follow mode is implicit: the view sticks to the bottom while you are near
  it (< 40 px), scrolling up pauses following, scrolling back to the bottom
  resumes. Hovering a line shows the full raw entry.
- The footer names the log directory and the refresh cadence.

## Settings

The whole `config.yaml`, editable two ways: a **Form** view with per-section
tabs, and a **YAML source** editor (comments preserved). Both save to the same
file; the engine reads it on start or restart, and the page says so after
every save.

| Tab | Fields |
| --- | --- |
| Local listeners | Allow LAN access (single checkbox flipping the listen hosts between loopback and `0.0.0.0`), SOCKS5 / HTTP / DNS / DoH / DoT listen addresses, IPv6 egress. |
| DNS upstream | Direct DNS, remote DoH URL. |
| Routing | Direct domains, direct CIDRs, skip countries, GeoIP database, domestic domain list, GFW domain list. |
| Auth and TLS | Proxy username/password, DoT certificate and key. |
| API and statistics | API listen address, API token, read-only token, pprof switch, embedded dashboard switch, statistics file, history hours, log level. |

Form saves merge the active tab onto a freshly parsed YAML: keys you did not
touch — including ones this version does not know — survive, empty fields
delete their key, and each tab remembers whether it has unsaved edits (red
dot). Reload discards unsaved edits. YAML mode saves the editor text
verbatim, and parse errors are shown instead of written.

The upstream server list is not part of this page; it lives on **Nodes**.

## Statistics

Three tabs over the engine's lifetime record (`stats.json`, surviving reboots
and engine restarts):

- **History** — total traffic for domestic / international / combined, peak
  rate, average rate (over accumulated on-time) and peak concurrent
  connections, plus Reset to clear the permanent record.
- **By destination** — traffic grouped by destination, split domestic /
  international: each row shows share %, bytes and ↑/↓, expanding into the
  largest member domains.
- **By application** — traffic per application (TCP only: UDP carries no
  process information), with icons, share and ↑/↓.

## About

Version, git commit, build time and the runtime line (`os/arch · go version`),
plus a button to the GitHub project page.

## System tray

The tray mirrors the dashboard, refreshed once a second from the same state
the window reads — it cannot disagree with the window:

- Two disabled status lines: the current `↓ rate  ↑ rate` and the active
  connection count.
- Show main window (a left click on the icon does the same), Start/Stop proxy,
  System transparent proxy, TUN mode toggles, the routing mode as a checked
  submenu (Rules/Global/Direct), and Quit.
- The tooltip carries the live rates, and the exit address once the self-check
  has seen one — "is my traffic leaving from where the rules promise" is
  answerable without opening the window.
- The menu is English, like the window: the UI ships in English only, so no
  language switch is involved.
- Quit takes the watchdog down with it (`watchdog.stop`) so the mutual-restart
  pair exits together instead of the guard resurrecting the app.
- The icon is removed on exit; if Windows leaves a ghost behind (it disappears
  when the pointer crosses it), that is Explorer's icon cache, not a running
  app. A tray health watchdog pings the tray's message loop every 5 s, asks
  the shell whether the icon slot still exists and re-adds the icon when the
  shell dropped it (a logon-time race: the registration can happen before
  Explorer owns the taskbar), and writes the goroutine stacks to
  `tray-hang-*.log` if the loop itself stops answering. A tray window that
  never appears at all is caught by the self-check below.

## System proxy

The System transparent proxy switch writes the Windows per-user WinINET registration:
`ProxyServer` with the local HTTP endpoint (as `http=` and `https=`) and the
SOCKS endpoint, a bypass list covering loopback, RFC1918 ranges and Windows'
`<local>` marker, `ProxyEnable=1`, followed by an `InternetSetOption` refresh
so running applications pick it up without a re-login.

- The registration is undone on quit, and is withdrawn while TUN mode is up
  (the capture already covers every application; keeping both would only
  double-apply). The **intent** is remembered, so leaving TUN restores the
  registration.
- While the System proxy guard is on, the app re-checks the registration every 30 s and
  puts it back if another program changed it. Off by default: while it is on,
  Windows' own proxy switch looks broken because it gets repaired.
- Stale registrations are recognized by content (`ProxyServer` pointing at our
  ports), so a crash that left it behind is cleaned up on the next start.

## TUN mode

TUN mode captures **all** system traffic through a Wintun adapter, so games,
launchers and CLI tools that ignore the system proxy are proxied too.

- **How it works.** tun2socks creates the adapter and forwards every captured
  flow into the engine's own SOCKS5 inbound — the same path a manually
  configured application would take. All routing decisions (rules, GeoIP,
  per-node failover) stay in the engine.
- **Names, not addresses.** Proxied domains are answered from the fake-ip pool
  `198.18.0.0/15`; when the application connects to that address, the engine
  recovers the domain and forwards *the name* to the upstream SOCKS5, which
  resolves it remotely. DNS pollution and IP blocking stop mattering. Domestic
  traffic keeps real addresses and stays direct.
- **Preconditions.** Administrator rights (one UAC prompt from an unelevated
  window), `wintun.dll` next to the exe, and the engine running.
- **No port-53 race.** The DNS hijack answers `:53` queries in-process for
  domains that resolve through the adapter, so no packet ever leaves for the
  wire.

Safety nets, in engagement order:

| Layer | What it covers |
| --- | --- |
| Pipeline probe | An HTTPS fetch through the full capture path right after bring-up, then every 15 s. Three consecutive failures roll the adapter back, returning the machine to its own default route. |
| International probe | Resolves a proxied name (must come back as a fake-ip) and connects to it. Failures are reported, never rolled back: a dead upstream must not take the working domestic path down with it. |
| Bring-up guard | If a bring-up is still unfinished after 120 s (hung wintun call, stuck route transaction), an independent goroutine unwinds the routing state; a bring-up that sees that happen winds itself back instead of finalising on top of it. |
| Lock-free forced teardown | A stuck bring-up holds the state lock; disable, the guard and shutdown all fall back to a path that never takes that lock and re-discovers the adapter from the OS. |
| Auto-retry ladder | A failed bring-up is retried automatically (4 attempts, 5 s doubling backoff, capped), then handed to the chip's manual retry. |
| DNS take-over journal | Replaced resolver lists are journaled to `tun-dns-state.json` before being touched and deleted after being restored; a leftover file from a crash or power loss is replayed by the next bring-up. |
| Process-bound adapter | The adapter is a SwDevice owned by the process, so it — and its routes — disappear with a hard crash even if none of the above ran. |

While TUN is up the system proxy registration is withdrawn (see above); both
can be requested at once, and the app resolves it in TUN's favour.

## Process attribution

The Client column and the Applications tab resolve connections to the Windows
process that opened them (executable name and icon, read locally — nothing
leaves the machine):

- **System proxy path:** the owner of the loopback client socket is the
  application, directly.
- **TUN path:** the application's socket addressed to the same endpoint whose
  source is the TUN adapter's own address is the owner. Several sockets or
  several helper processes of one executable collapse into one answer; two
  *different* applications on the same endpoint are genuinely ambiguous and
  stay blank instead of guessing.
- Young sessions are re-attributed every 2 s (up to 30 s) when the first
  attempt missed — a throttled downloader's short-lived connections usually
  resolve on the first retry.
- UDP associations carry no per-flow session and are not attributed; the
  Applications tab is therefore TCP-only. Attribution is Windows-only.

## The watchdog pair and updates

`yellowsocks-watchdog.exe` is the guard half of a mutual-restart pair: it
holds its own mutex and restarts the GUI if the app disappears without saying
goodbye (a crash, a kill), taking care not to resurrect it after an intended
exit (`watchdog.stop` marker) or during an update handover.

Updates are done in place:

1. Replace `yellowsocks-gui.exe` (rename the running file, copy the new one)
   and `yellowsocks-watchdog.exe` the same way.
2. Drop an empty `restart.request` next to them. The running app spawns the
   replacement (which waits for the instance claim), writes the stop marker,
   exits; the replacement starts a fresh guard.

`instance.state` records the current instance for the guard. Logs of both
processes land in the same directory; nothing is written to the registry
except the opt-in launch-at-login task and the system proxy keys described
above.

### Self-check and automatic restart

The guard only sees a process that is gone. A wedged one it cannot see, so the
app checks itself every 10 seconds while it runs:

- the window content sends a heartbeat every 5 seconds — a *visible* window
  that stays silent for a minute is a wedged WebView, which is what "the page
  stopped updating" looks like from the inside;
- the main window thread and the tray loop must answer a `WM_NULL` probe;
  silence means a blocked message loop (the icon stays on screen, clicks go
  nowhere).

Trouble has to persist over four consecutive rounds before anything happens (a
little over 40 seconds for the thread probes, around 90 seconds for a silent
window). A round where the check goroutine itself was not scheduled on time — a
sleeping or thrashing machine — resets the count instead of counting as
trouble, so suspension is never mistaken for a hang. When the check fires, the
app writes `restart.request`: the same handover an update uses, so the guard
stays up and the replacement waits for a clean teardown. Attempts are journaled
to `selfcheck-restarts.log`; after 3 restarts within 15 minutes the app stops
restarting itself and says so in the log, so a broken installation cannot
boot-loop.

## Data files and logs

Everything lives in the data directory (next to the exe, or
`%APPDATA%\YellowSocks`):

| File | Purpose |
| --- | --- |
| `config.yaml` | The engine configuration, identical in format to the CLI's. |
| `settings.json` | UI/launcher state: system proxy and guard intent, TUN intent, auto-start, launch-at-login, routing mode, persisted language (English only). |
| `stats.json` | The permanent traffic record behind the Statistics page. |
| `yellowsocks-gui_{LEVEL}_{date}.log` | Application log (INFO/WARN/ERROR files, one set per day). |
| `yellowsocks-gui.stderr` | Raw tun2socks output (flow-level debug lines). |
| `tun-dns-state.json` | DNS take-over journal; transient, crash recovery only. |
| `instance.state` | Current instance id for the watchdog pair. |
| `selfcheck-restarts.log` | Timestamps of recent self-check restarts; keeps a wedged installation out of a boot loop. |
| `tray-hang-*.log` | Goroutine dump written by the tray watchdog if the tray stops answering. |

## Statistics API and dashboard

The engine serves the same statistics API as the CLI on `api_listen`
(default `127.0.0.1:9090`): JSON status, overview, live connections, traffic,
domains, routes, DNS, errors, nodes and a snapshot endpoint, plus the embedded
HTML dashboard when `api_dashboard` is on. Endpoints, tokens and the pprof
switch are documented in [USAGE.md](USAGE.md#statistics-api). The GUI consumes
the same data through direct Go calls; the API is there for scripts and other
machines on the LAN (listen address and tokens are editable on the Settings
page).

## Known limits

- Process attribution covers TCP only and is Windows-only; UDP relays have no
  per-flow session.
- Connections that existed before TUN came up keep their physical source
  address; attribution still works through the fallback scan, but sockets that
  predate both TUN and the proxy cannot be attributed.
- The statistics tables show active sessions (capped); the lifetime tables on
  the Statistics page are the complete record.
- TUN mode needs the Wintun driver shipped as `wintun.dll`; without
  administrator rights it cannot be enabled.
