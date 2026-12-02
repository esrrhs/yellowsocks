# dashboard

The relay operations dashboard. **One HTML file, no build, no dependencies, no
external requests** — no CDN, no web fonts, no chart library — so it can be
served straight from the binary or deployed on its own.

![Dashboard · light](screenshot-light.png)

Dark theme:

![Dashboard · dark](screenshot-dark.png)

## Three ways to use it

1. **Alongside the service**: with `api_dashboard: true` (on by default for the
   CLI), `http://<api_listen>/` is this page.

2. **Deployed separately** (page on machine A, API on machine B): copy
   `index.html` to any static host

   ```bash
   curl -sL https://raw.githubusercontent.com/esrrhs/yellowsocks/master/dashboard/index.html \
     -o /var/www/yellowsocks/index.html
   ```

   Then open it, click "Settings" in the top right and fill in machine B's address
   and token. Machine B must allow this origin through `api_origins` for CORS.

3. **Opened locally**: double-click the file and fill in the API address (this
   works under file:// too).

## Keeping the token out of the page source

Pointing the page straight at machine B with the token in the browser means
anyone who gets the page source plus the browser's localStorage can read it out.
The sturdier approach is to have the page use relative paths only, with nginx on
machine A reverse-proxying `/api/` to B and injecting the token server-side; see
"Deploying the page away from the relay" in the repository root README.

## URL parameters

```
?server=http://10.0.0.2:9090   # API address, empty = same origin
&token=xxx                     # stored into localStorage automatically
&theme=light|dark|auto         # theme
```

## Interaction cheat sheet

- `◐` in the header switches light/dark; Settings offers "Follow system".
- Traffic chart: the legend turns upload/download off individually; `30m/1h/6h/24h`
  switches the time range; hovering shows crosshair readouts.
- Active connections: click a header to sort by protocol/route/age/up/down; the
  input box on the right filters by domain or client.
- Settings → "Export snapshot" downloads a complete JSON; "Reset statistics" needs
  the admin token.
