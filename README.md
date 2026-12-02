# yellowsocks

> **Disclaimer.** This project is intended only for network protocol research, weak-network connectivity testing, and diagnostics in environments you are authorized to operate. Do not use it in any way that violates local laws or regulations, bypasses billing systems, or accesses networks without authorization. The authors accept no liability for misuse.
>
> **No bundled nodes or third-party rule sets.** yellowsocks ships with no proxy nodes, no subscription import, and no bundled GeoIP database. Any external rule list, GeoIP database, or third-party component you choose to load is a *Third-party project, not audited or maintained by this repo*.


[<img src="https://img.shields.io/github/license/esrrhs/yellowsocks">](https://github.com/esrrhs/yellowsocks)
[<img src="https://img.shields.io/github/languages/top/esrrhs/yellowsocks">](https://github.com/esrrhs/yellowsocks)
[<img src="https://img.shields.io/github/v/release/esrrhs/yellowsocks">](https://github.com/esrrhs/yellowsocks/releases)
[<img src="https://img.shields.io/github/downloads/esrrhs/yellowsocks/total">](https://github.com/esrrhs/yellowsocks/releases)
[<img src="https://img.shields.io/github/actions/workflow/status/esrrhs/yellowsocks/go.yml?branch=master">](https://github.com/esrrhs/yellowsocks/actions)
[![codecov](https://codecov.io/gh/esrrhs/yellowsocks/graph/badge.svg)](https://codecov.io/gh/esrrhs/yellowsocks)

DNS, DoH, DoT, SOCKS5 and HTTP proxy. Domestic domains and private addresses go
direct; everything else is forwarded to a remote
[SPP](https://github.com/esrrhs/spp) or
[pingtunnel](https://github.com/esrrhs/pingtunnel) server, with domain, CIDR
and GeoIP routing rules. Ships as Windows and macOS desktop apps and a Linux
CLI over the same engine.

## Windows GUI

![YellowSocks on Windows](windows/screenshot-home.png)

- **One window for everything**: live connections, upload and download rates
  with dials showing how close each sits to its all-time peak, routing modes,
  and a 30-minute chart split domestic/foreign.
- **System proxy** toggled with a guard that restores the previous setting when
  the engine stops; **TUN mode** captures games and CLI tools that ignore the
  system proxy through a Wintun adapter and fake-ip DNS.
- **Tray and background**: start/stop, proxy, TUN and routing mode from the
  menu; the window closes to the tray.
- **Mutual restart**: a companion `yellowsocks-watchdog.exe` runs beside the
  app; if either process exits, the other brings it back within seconds. An
  update restarts both together so each binary is replaced, while a TUN
  handover keeps the guard alive.
- **Portable**: `yellowsocks-gui.exe`, `wintun.dll` and `config.yaml` in one
  folder; settings, logs and statistics stay beside them.

## macOS GUI

![YellowSocks on macOS](macos/screenshot-home.png)

- **Menu-bar app**: no Dock icon, and closing the window only hides it; click
  the status item to bring the window back.
- **TUN mode** through a `utun` adapter with fake-ip DNS captures apps that
  ignore the system proxy. A privileged helper is installed once, so later
  starts do not ask for the administrator password again.
- **One window for everything**: live connections with per-process names and
  icons, rates, routing modes, the 30-minute domestic/foreign chart, a system
  proxy guard, and per-node traffic and probes on the nodes page.
- **Tray and background**: start/stop, proxy, TUN and routing mode from the
  menu; launch at login, single instance, and a watchdog that restarts the app
  within seconds if it disappears.
- **Shared engine and UI** with the Windows client; settings, logs and
  statistics live in `~/Library/Application Support/YellowSocks`.

## CLI

Headless relay for Linux. Copy `config.example.yaml` to `config.yaml`, set the
upstream server, then:

```bash
sudo ./yellowsocks-cli -config config.yaml
```

Or pass the server on the command line:

```bash
sudo ./yellowsocks-cli -spp-server "your_spp_server:8888" -spp-proto tcp -spp-key "123456"
```

It serves DNS (`:53`), DoH (`:8053`), SOCKS5 (`:1080`) and HTTP (`:8080`) locally;
port 53 and ICMP upstreams need root. Configuration, the full flag list, the
statistics API and the dashboard are in [USAGE.md](USAGE.md).
