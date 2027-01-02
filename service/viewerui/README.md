# viewerui

Server-rendered house dashboard (vertical slice): floors → rooms → a room's
live properties, linked devices with On/Off switches, and one
camera's WHEP stream. Same architecture as `../adminui` - `html/template` +
htmx, no JS SPA, no grpc-web - and it shares that UI's building blocks via
`../lib` (`hub`, `houseview`, `htmxutil`, `webassets`) rather than copying
them. Standalone binary/image, separate from adminui.

## Running

```sh
bazel run //service/viewerui   # reads viewerui.yaml from /etc/house, $HOME/.config/house, or .
```

See `viewerui.example.yaml`. `viewerui.house_addr` is a running `housed`;
`viewerui.bridge_facade_addr` defaults to it (set it only if the facade runs
as a separate `bridgefacaded`). Optional mTLS via `viewerui.tls.*`, same keys
as `adminui.tls.*`.

## Routes

| Route | Behavior |
|---|---|
| `GET /` | Redirects to the building's overview if there's exactly one, else lists them |
| `GET /buildings/{id}/overview` | Landing page: a headline ("All quiet" or "N things need you", with each alert listed, an offline EV charger included; a polite live region, so a screen reader announces a new one), an inside / outside / power strip, PINNED devices, what's playing and any EV charger that is charging, and the rooms grouped by floor (each with a motion dot, its temperature and how many lights are on; a room opens its own page, a floor heading opens the floor). House, status and climate (with each thermostat's setpoint) are in a "Climate & status" section that starts open and can be folded |
| `GET /buildings/{id}/overview/events` | SSE for the overview: debounced re-render of the body, plus the exterior-motion camera popup |
| `GET /rooms/{id}/popup` | Camera overlay for a room (every linked camera); 204 if it has none |
| `GET /buildings/{id}` | Floor list + room list for the first floor (`?floor=`, `?room=` preselect) |
| `GET /buildings/{id}/floors/{floor_id}` | htmx swap of the floor/room panel |
| `GET /rooms/{id}` | htmx detail pane: Properties grid, devices, VIEW CAMERA if a Camera is linked (a direct browser hit redirects to the full page) |
| `GET /rooms/{id}/camera/{device_id}` | `<video>` + inline WHEP negotiation against `Camera.media_stream.state.url` |
| `POST /devices/{id}/commands` | `on=true\|false` (OnOff) `colour=#rrggbb` or `colour_temp=<kelvin>` (Colour, in the form the light takes: RGB or hue/saturation; both checked against the device's own attributes), or `brightness=0-100` (BrightnessAbsolute, the dimmer slider) → `ExecuteCommand` → swaps the device row. Requires the `HX-Request` header (CSRF guard); other values are a 400 |
| `POST /devices/{id}/pin` | `pinned=true\|false`: pin or unpin a device on the overview. Only devices with something to control can be pinned (not cameras). Answers with the device's row from a room page, or the whole PINNED box when made from the overview. Requires `HX-Request` |
| `GET /devices/{id}/sheet` | A pinned device's bottom sheet (its row, room and position buttons). Needs the overview as `HX-Current-URL`, else 400 |
| `POST /buildings/{id}/pins/{device_id}/move` | `dir=up\|down`: move a pinned device one place; answers with the whole PINNED box. 404 if the device isn't pinned, 400 for another `dir`. Requires `HX-Request` |
| `GET /devices/{id}/sparklines` | Charts for the device's numeric readings over `?range=24h\|7d\|30d` (default 24h); 404 unless `metrics_addr` is set, 400 for another range |
| `GET /buildings/{id}/trends` | The Trends tab: the whole-house charts on a page of their own; 404 unless `metrics_addr` is set |
| `GET /buildings/{id}/cameras` | The Cameras tab: a tile per camera linked to a room, with a still picture that refreshes every 30s; motion rooms first |
| `GET /devices/{id}/still` | One picture from a camera's StillImage trait (`BridgeService.GetStillImage`), `?h=` pixels tall (default 360, at most 1080). 404 for a device that isn't a camera with a still trait, 502 if the bridge returns a non-image type or more than 2 MiB |
| `GET /rooms/{id}/camera/{device_id}/live` | The overlay the Cameras tab opens: one camera's WHEP player (same relay as the motion popup); 404 unless the camera is linked to the room |
| `GET /buildings/{id}/overview/trends` | The TRENDS box's charts (the Trends page loads it): whole-house charts over `?range=24h\|7d\|30d` (default 24h); 404 unless `metrics_addr` is set, 400 for another range |
| `GET /buildings/{id}/events` | SSE: `HouseService.StreamHouseUpdates` (occupancy dots, open room's grid, event log) + `BridgeService.StreamUpdates` (device rows) |

## Navigation

Every full page (not the building picker, and not the htmx fragments such as the camera view or popup) carries a tab bar: Home (the overview),
Rooms (floors and rooms), Cameras and, when `metrics_addr` is set, Trends. It is a bar
along the bottom of a phone and a left rail from 700px up. The tab bar is the only
way between Home and Rooms: the old "Floors & rooms" / "Overview" header links are gone.

## Cameras

The Cameras tab lists every camera linked to a room. Each tile shows a still
picture and opens a live player when tapped.

- **Stills, not streams.** Tiles are pictures from `GetStillImage` (a camera
  with the `StillImage` trait; today the Frigate bridge implements it), so the
  page never holds many live WebRTC sessions open at once. Pictures reload every
  30s while the page is visible, each loaded off screen first so a tile doesn't
  flash empty. A camera with no still trait shows a name-only tile, and a
  picture that fails to load is hidden.
- **Live.** A tap fetches the single-camera overlay into the page's
  `#popup-slot` and plays through the same same-origin WHEP relay as the motion
  popup. A camera that reports no usable stream has a disabled tile.
- **Motion first.** A camera whose room reports occupied (the signal behind the
  floor motion dots) sorts first and is outlined, then cameras by room and name.
  The order is set when the page loads.
- **Only linked cameras.** A camera not linked to a room isn't listed: its
  stream is relayed through its room. A camera linked to two rooms is listed once.
- **Still types and size.** The bridge names the picture's MIME type, so only
  jpeg, png, webp and gif are relayed (parameters and case are ignored);
  anything else, or a picture over 2 MiB, is a 502 and is logged with the device
  id. The route only serves a device that is a camera with the still trait.
- **Load on the bridge.** Each open Cameras tab asks for every tile's picture
  every 30s, with no server-side cache shared between tabs: a wall of tablets
  multiplies the captures. Responses are `private, max-age=15`, so a tile's
  off-screen preload and the swap that follows are one fetch.
- **Overlay focus.** A tapped tile's overlay takes focus and keeps Tab inside
  it; closing (✕, Escape) stops the stream and returns focus to the tile.

## Overview and exterior-motion popup

- **Exterior** is an explicit flag on a Floor (`Floor.exterior`, set in
  adminui's floor form or `housecli -exterior`), not inferred from names. Motion
  starting (room occupied false -> true) in any room of an exterior floor
  opens the camera overlay on the overview. It stays while any exterior room
  has motion and closes 30s after the last one goes quiet; the close button (✕) closes it.
  It only fires while the overview page is open.
- **Deploy order.** `UpdateFloor` replaces a floor wholesale, so an adminui
  built before `Floor.exterior` existed will silently clear the flag when
  anyone saves a floor. Deploy `housed`, then adminui and viewerui together,
  and don't edit floors in an old adminui.
- **Overview refresh cost.** Any device change re-renders the overview
  (floors + rooms + devices fetched), coalesced to at most one render per tab
  per 5s.
- **`weather_psk` travels in cleartext** unless `weather_tls` is on; put it in
  the secrets file (`!secret`) rather than the yaml.
- **Total power** sums `Room.Properties.power_draw_w`, so it covers metered
  devices only - not the whole-house draw.
- **Climate has Interior and Exterior sub-headings.** Interior is the room
  average temp, average humidity, the worst CO2/VOC/radon room, and each
  thermostat's set point. Exterior is weather-server's newest reading (temp
  and feels-like, conditions, humidity, wind, rain today, UV, pressure). Set
  `viewerui.weather_addr` (plaintext gRPC, or `weather_tls: true` for the nginx
  front on :443, verified against
  `weather_ca_file` or the system roots - its cert is from the house CA, so
  point it at `tls.ca_file`; plus `weather_psk` if the
  server has `WEATHER_PSK`); unset, or a reading older than 15 minutes, shows one
  placeholder tile saying why. The proto is vendored at
  `api/weather/v1/weather.proto` - weather-server stays the source of truth.

## Colour lights

A light that can be controlled in colour gets a labelled **Colour** swatch in its row and sheet (tap it for the phone's or browser's own colour picker), and one that also has a colour-temperature range gets a **Warm / Cool** slider. The server asks the device which form it takes, so an RGB light (zwave) is sent RGB and a hue/saturation light (Hue bulbs through zigbee2mqtt, nanoleaf) is sent hue and saturation; a request outside the device's range, or for a device with no colour control, is a 400. The picker chooses a colour at full brightness: the brightness slider stays the way to dim.

## Pinned devices

The overview shows a PINNED box, right under the headline and the inside / outside / power strip: the devices you use every day, as a grid of
tiles, so they don't need a trip through floor -> room. Tap ☆ beside a device in
any room to pin it and ★ to unpin.

- **A tile.** Its name and a short state ("On · 70%", "Closed", "▶ title"). A
  tap does the obvious thing: toggles a light or switch, plays or pauses a
  speaker. A long press, or the ⋯ button, opens the device's full controls in a
  bottom sheet. A device with no obvious single action (a garage door, a dimmer,
  a standing-desk preset) has no ⋯: the tile itself opens the sheet.
- **The sheet.** The device's normal row (toggle, dimmer, media, volume,
  presets, PIN form) plus its room and **Earlier** / **Later** buttons to
  reorder (no drag and drop: it doesn't work well on a phone). ✕, the backdrop
  and Escape close it and focus returns to the tile. It lives in the page's
  `#popup-slot`, so a motion popup that opens while it is up replaces it. Unpinning from inside the sheet closes it (the server sends an `HX-Trigger: closeSheet`).
- **No custom keypad.** The garage door's PIN is the ordinary numeric password
  field in the sheet, so the phone's own keypad and password manager work.

- **Shared, and stored here.** There is no user identity, so the list is
  global to this viewerui: every phone and tablet sees the same pins in the
  same order. It is a viewerui-only setting, so it is not stored with the device
  or in housed. It lives in this service's own config file as
  `viewerui.pinned_devices` (a list of device IDs, in display order), written
  back with `configutil.PersistValue`, the way the bridges persist a learned
  value. That patches just that one key, so `!secret` references (such as
  `door_pin_hash`) are left alone and no resolved secret is ever written into
  the file.
- **Config sync.** `viewerui.yaml` is tracked in house-config, and
  `deploy.sh --sync-config` overwrites the host's copy with the repo's, which
  would reset the pins to whatever is committed. Run `pull-config.sh` first (or
  commit the list) before syncing config.
- **The config file must be writable** by the container, and so must its
  directory: `PersistValue` writes a temp file beside it and renames it over the
  file (falling back to an in-place write for a single-file Docker bind mount).
  A change that can't be saved is not applied, and the box says so.
- **A pin whose device is gone is kept.** A device missing from the house (its
  bridge is down, or it was deleted) isn't shown, but stays in the list so it
  comes back with the device. Moving a row steps over hidden pins. To drop one
  for good, remove its ID from `pinned_devices`.
- **Live.** The PINNED box is outside the overview's debounced re-render (so a
  slider being dragged isn't reset): each pinned device's tile is pushed on its
  own when the device changes. An open sheet is not pushed to: its own commands
  answer with the new row, but a change made elsewhere while it is open shows
  after closing and reopening it. If the pinned set changes (a pin, unpin or move
  from another tab or phone, noticed on the stream's 20s heartbeat) or a pinned
  device that was missing at load reappears, the whole box is pushed instead.
  A room label is read when the box is drawn, so relinking a device to another
  room shows up on the next such redraw or reload.
- **Safety.** The sheet holds the same row as the room page, so the garage door
  still asks for its PIN, and a door tile never sends a door command on a tap
  (a test asserts this). Pinning only changes where a control is shown.

## Reading history (sparklines)

Set `viewerui.metrics_addr` to metricsd's `MetricsService` (its `listen_port`,
17050 by default) and each device with numeric readings gets a third row under
its readings row: one small chart per reading, with a 24h / 7d / 30d toggle. Every chart is shown at once as its own card, and the one range selector at the top drives all of them (a device's own readings row keeps compact tabs instead).
Unset, the row isn't rendered and `/devices/{id}/sparklines` is a 404.

- **Which readings.** Only numeric ones (`houseview.Reading.Metric` is set:
  temperature, humidity, CO2, power, battery %, ...); text and bool readings
  have none. The metric to read is derived from the device on the server, never
  from the request.
- **One chart at a time.** A device with many readings (an air sensor has
  seven) lists them as tabs and shows only the selected chart; hovering,
  focusing or tapping a tab selects it, and the first starts selected and
  highlighted. The pick survives switching 24h / 7d / 30d. The overview's
  TRENDS box works the same way. The charts are all in the response and
  switched client-side (a few lines in `layout.html`), so hovering costs no
  request.
- **Lazy and cached.** The row loads once when it scrolls into view
  (`hx-trigger="intersect once"`, so a hidden DETAILS row costs nothing), one
  request per device. Each `(device, metric, range)` is cached for 60s; failed
  lookups are not cached. A chart whose history can't be read says so rather
  than failing the row.
- **Not in the live push.** The SSE push swaps only the device row and readings
  cell, so a push never resets the range you picked.
- **Time axis.** Each chart spans the whole window, so a metric recorded for
  only a few hours sits at the right edge instead of stretching to fill it. 30d
  reads the hourly rollup, which lags by about an hour and only reaches back to
  when the rollup began.
- **TLS.** Dialed with the same mTLS identity as the house dial.
  `metrics_server_name` overrides the name checked against metricsd's cert for
  this connection (`tls.server_name` names housed); empty uses the host in
  `metrics_addr`, which on h031 means mapping `metricsd.h031.house.internal` to
  loopback via `extra_hosts`, as for housed.

### Trends

With `metrics_addr` set, the Trends tab (`/buildings/{id}/trends`) shows a TRENDS box: interior temperature and humidity (mean), CO2 / VOC / radon (worst
sensor), house power, and one power chart per EV charger, with the same 24h / 7d /
30d toggle.

- **Rebuilt, not read.** housed's room aggregation keeps no history, so each
  chart is built from the member devices' recorded series, merged by metricsd
  (`GetSeries` `device_ids` + `combine`: MEAN, MAX or SUM). It follows the same
  devices as its tile but not housed's per-room strategies, so the two are close
  rather than identical; the box says so.
- **Which devices.** Derived from the live snapshot on the server, never from
  the request. Climate charts use devices outside exterior floors that report
  the metric; house power sums every device recording `power.power_w`,
  `wall_power.power_w` or (for a sensor with no Power trait)
  `power_consumption.power_usage_w`. A SUM splits across requests past
  metricsd's 64-device cap; a MEAN is capped at 64. Temperature only covers
  sensors that record `air_properties.temperature_c`.
- **Not in the live push.** The overview body is three swap targets
  (`#overview`, `#overview-rest`, `#overview-more`), and TRENDS is on its own page, so the SSE
  re-render never resets the charts or the chosen range. The box loads on page
  load and is cached per series for 60s.
- **Gaps.** A SUM understates a window where a device has no point, and a chart
  whose history can't be read shows "history unavailable" instead of a partial
  total.

## Garage door PIN

The viewer asks for a shared PIN before it opens the garage door: the `Open`
button, and the `Trigger` button shown while the door's position is
unknown (`Trigger` presses the opener's button whatever the door is doing, so it
can open it too). `Close` never asks.

- **Config.** `viewerui.door_pin_hash` is a bcrypt hash, never the PIN
  (`htpasswd -bnBC 10 "" 1234 | tr -d ':\n'`); put it in the sibling secrets
  file with `!secret`. Unset, those buttons are refused with "no door PIN is
  configured" and the startup log warns - it fails closed. A value that isn't a
  bcrypt hash (a plain PIN pasted in by mistake) stops the service starting.
- **Every time.** The PIN is sent with each request and nothing remembers it:
  no session or cookie. It is sent over the viewer's connection, so this
  assumes the viewer is served over TLS. Pressing Enter in the PIN box submits
  it - entering the PIN is the confirmation, there is no second prompt. PINs
  over 32 characters are refused outright without counting toward the lockout.
- **Live updates.** A row whose PIN box is focused or holds digits is not
  redrawn by a live push (it would wipe the PIN mid-typing), unless the door
  moved so the form itself changed. A PIN left in the box is cleared 30s after
  the field loses focus, and live updates to that row resume. Meanwhile that
  row's name/offline badge can lag; its readings row is separate and still
  updates.
- **Lockout.** 5 wrong PINs in a row lock the gate for 30s, doubling with each
  further miss up to 15 minutes; a correct PIN resets it, and a locked gate
  refuses even the right PIN. The lock is global, not per client - requests
  arrive via the reverse proxy, so the client address isn't trustworthy - which
  means anyone who can reach the viewer can lock the family out of OPEN for a
  while. CLOSE and everything else keep working.
- **Scope.** This guards the viewer only. policyd, `bridgecli`, or anything
  else with a client certificate for the bridge facade can still send the door
  commands directly; the bridge's mTLS is its trust boundary. Commands from the
  viewer carry `origin: "viewerui"`, and accepted/refused attempts are logged
  (never the PIN).

## Phones and installing as an app

The layout is responsive: below 700px the floor/room pickers become scrolling
chip bars and each device row becomes a card whose controls wrap.

viewerui is also an installable PWA (`pwa/`): web manifest at
`/manifest.webmanifest`, icons under `/static/icons/`, and a service worker at
`/sw.js`. Browsers only offer install (and only register the worker) over
**HTTPS** (or `localhost`), so reach it through the reverse proxy. Android
Chrome shows an install prompt / "Install app"; on iOS use Share, then Add to
Home Screen.

The service worker deliberately caches nothing but a "can't reach house" page
(`/offline`), shown when a page load fails or the proxy answers 502-504.
Dashboards, SSE streams, commands and WHEP are never cached - stale device state
would be worse than an error. On touch devices only (never desktop), a
backgrounded app is reloaded on return after 30s away, since its SSE stream may
have died silently.

If the proxy puts authentication in front of viewerui, the manifest request is
made without credentials by default; add `crossorigin="use-credentials"` to the
manifest `<link>` in `templates/layout.html`. To change the icon, edit
`tools/icon.svg` and run `tools/gen-icons.sh`.

## Notes

- **Hardening.** Every response carries `X-Frame-Options: DENY`/CSP
  `frame-ancestors 'none'`/`nosniff`, and non-static responses are
  `no-store`. SSE sends a `: ping` every 20s; the page shows a live/disconnected
  badge and reloads on reconnect (SSE only carries deltas). Request errors show
  in a banner. The event log is capped at 100 lines.

- **Room order is by name.** `Room` has no stored position field, so the
  plan's "ordered by stored position" isn't possible yet.
- **Camera URL must be browser-reachable and WHEP.** The client POSTs an SDP
  offer (`application/sdp`) straight to `media_stream.state.url` from the
  browser, so that URL must be http(s), reachable from the viewer's machine,
  and a WHEP endpoint (e.g. go2rtc). Anything else renders an explanatory
  message instead of a player. No bridge in this repo populates the URL yet,
  so this path is untested against a real stream.
- **Live updates use `sse-swap="message"`** on a hidden element
  (`templates/building.html`): htmx's SSE extension only listens on elements
  carrying it, and each message is a set of `hx-swap-oob` fragments.
- Out of scope this pass: SVG floor map, media/energy/security panels,
  multi-camera grid, PTZ.
