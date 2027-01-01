# googlehome

Integrates `house` with the Google Smart Home Action framework ("Hey Google,
turn on the kitchen lights"), structurally modeled on the
[`nerves`](https://github.com/rmrobinson/nerves) `services/domotics/
integrations/googlehome` precedent and built on
[`google-smart-home-action-go`](https://github.com/rmrobinson/google-smart-home-action-go).

Two daemons, split the same way the nerves precedent splits them - so the
fulfillment webhook never needs a direct network path into the home
network, only the reverse:

- **`cmd/googlehomed`** is public-facing: it hosts the fulfillment webhook
  Google calls (SYNC/QUERY/EXECUTE/DISCONNECT), talks to HomeGraph, and
  exposes `RelayService` for the agent to dial into.
- **`cmd/googlehome-agentd`** runs on the home network: it dials out to
  `googlehomed`'s `RelayService`, and translates between it and a
  `BridgeService` endpoint (`housed`, `bridgefacaded`, or a single bridge -
  see `agent/`).

## Packages

- **`relay`** implements the agent<->relay wire protocol
  (`googlehome.proto`) and the server side of it: `API` is the gRPC
  `RelayService` server, `ProviderService` satisfies
  `action.Provider` by looking up whichever agent is currently registered
  (house is single-building, so in practice there is exactly one), and
  `RemoteProvider` is the per-agent `action.Provider` that relays
  SYNC/QUERY/EXECUTE over that agent's stream.
- **`agent`** implements the translation: `deviceToAction`/`stateToAction`/
  `buildCommand` (in `translate.go`) convert between `api/device`+
  `api/command` and the `action` library's `Device`/`DeviceState`/`Command`
  types, and `Agent` (in `agent.go`) wires a reconnecting `BridgeService`
  connection together with one `RelayService` stream.

## Device support

`agent/translate.go` translates these `api/device` kinds today: `Light`
(on/off, brightness, colour in either RGB or HSB mode, colour temperature),
`Television`, `Fan`, `Thermostat`, `Sensor` (read-only, no commands - see
below for which measurements), `AVReceiver`, `EVCharger`, and `Camera` (see
below - a different shape from the rest). `CanControl` is respected on each
kind's controllable subtraits (Volume/Input/OnOff/FanSpeed/Thermostat), so a
read-only device of a controllable kind still SYNCs without exposing
commands Google would just reject. Extending to another device kind means
adding a case to `deviceToAction`/`stateToAction`/`buildCommand` in
`agent/translate.go` and nowhere else.

### Sensor measurements

`sensorMeasurements` in `agent/translate.go` is the single source of truth
for which of a `Sensor`'s fields map to Google's `SensorState` trait, so
SYNC's `sensorStatesSupported` and ReportState's `currentSensorStateData`
can't drift apart: `AirQuality`/`CarbonDioxideLevel`/
`VolatileOrganicCompounds`/`PM2.5`/`PM10`/`CarbonMonoxideLevel` from
`Sensor.air_quality` (numeric, except `CarbonMonoxideLevel` which is
descriptive - "carbon monoxide detected"/"no carbon monoxide detected"),
and `WaterLeak` from `Sensor.water` (descriptive - "leak"/"no leak"). Only
fields the device actually has a value for are declared, same "declare
from what's live" approach the original AQI-only version of this used.
`volatile_organic_compounds_ppb` is converted ppb -> ppm, since Google's
`VolatileOrganicCompounds` is `PARTS_PER_MILLION`, 1000x coarser than the
house trait's own unit.

### Room hints

Google Home has no way to show anything about a device beyond its display
name, so two devices that happen to share one are otherwise
indistinguishable in the Home app. SYNC sets each device's `roomHint` from
its room assignment - looked up from `HouseService` (one `ListRooms` call
in `agent.roomNamesByDeviceID`; a `Room`'s response already embeds its
full linked `Device` list server-side, so no separate `ListDeviceLinks`
call is needed), not `BridgeService`: room assignment is deliberately not
part of `Device` itself (see `DeviceRoomLink` in `api/house.proto`). Needs
`googlehome-agentd`'s `house_addr`/`building_id` configured - both
optional, since a standalone `bridgefacaded` (unlike `housed`) has no
`HouseService` to ask at all, the same gap `google_home_visible` already
has.

### Camera (WebRTC)

`Camera` devices with a published `WEBRTC_WHEP` `MediaStream` (what the
frigate bridge exposes) support Google's `CameraStream` trait over WebRTC,
on demand - there is no standing stream outside of an active viewing
window. `GetCameraStream` is intercepted in `relay/remote_provider.go`
before it reaches the agent's generic command path: `googlehomed` mints a
short-lived per-session token, tells the agent (over the existing control
stream) to pull the camera's local WHEP endpoint and start forwarding RTP
over a dedicated `PushMediaSession` RPC, and runs an ephemeral per-session
`pion` `PeerConnection` (`relay/webrtc_session.go`) that answers Google's
signaling POSTs (`cmd/googlehomed/camera_signaling.go`) and forwards that
RTP on to Google - no transcoding. Video-only, H264 only, in this first
cut; a codec mismatch or signaling failure fails the session closed. See
the doc comments on `relay/session_manager.go` and `agent/media_session.go`
for the full session lifecycle (TTL/idle-timeout, teardown triggers).

A `Camera` whose `Detection.attributes.labels` is non-empty (frigate, once
it has object detection configured) also gets Google's `ObjectDetection`
trait - see "Proactive notifications" below, since that trait never
reports ordinary state.

### Doorbell button

A `Sensor` with a populated `Buttons` trait is translated as a plain
`SensorState` sensor like any other (if it has other measurements) unless
its `Config.google_home_doorbell` flag is set (adminui's `/devices` page
shows a "Mark as Google Home doorbell" toggle in place of the usual
visibility one for any device with a `Buttons` trait), in which case
`doorbellToAction` types it `DOORBELL` with `ObjectDetection` instead -
see "Proactive notifications" below for `buttonPressNotification`, the
only way a press ever reaches Google. Google's own `DOORBELL` guide
pairs this with `CameraStream`, but that trait is only "recommended, if
applicable" - this button has no camera, and Google documents no
dedicated button-press notification shape, so every press is faked as an
`ObjectDetection` notification with `"unclassified": 1`. Whether this
actually triggers the documented "announced... after a doorbell ring
chime" behaviour without a camera present is untested against a real
Google Home app - the docs don't address a camera-less doorbell at all.

## Proactive notifications

Some Google traits (`ObjectDetection`, and the one direction of
`SensorState` this integration announces) carry no ongoing state at all -
they only ever reach Google as a notification attached to a `ReportState`
call, via HomeGraph's `ReportStateAndNotification` (see
`google-smart-home-action-go`'s `Service.ReportStateAndNotify`). The wire
path is: `Agent.applyBridgeUpdate` calls `Agent.deviceNotification` on
every `BridgeService` update; if it returns one, the notification rides
along in the same `relay.ReportStateRequest` (a second `notifications`
field alongside `payload`) that `googlehomed`'s `relay/api.go` already
forwards to HomeGraph - no new RPC.

Three sources today, all in `agent.go`:

- **`detectionNotification`**: a `Camera`'s `Detection.state.visible` is a
  snapshot, not a delta, so this diffs it against the `event_id`s this
  agent already reported (`Agent.knownDetection`) and only notifies about
  newly-appeared objects - identified ones (`sub_label` set) count as
  Google's `named`, a bare label (e.g. "person") as `unfamiliar`, neither
  as `unclassified`.
- **`waterLeakNotification`**: fires once on a `Sensor.water.is_active`
  false -> true transition (`Agent.knownWaterLeak`), not on every update -
  the steady-state side (SYNC/ReportState) still reports the current
  leak/no-leak value on every update regardless, via `sensorMeasurements`
  above.
- **`buttonPressNotification`**: fires on a `google_home_doorbell`-flagged
  `Sensor`'s `Buttons.state.event_count` increasing (`Agent.
  knownButtonEventCount`). The baseline is seeded from the first update
  this agent ever sees for the device rather than assumed to start at
  zero, and a count that drops below the stored baseline is treated as a
  silent resync rather than a press - `event_count` resets to zero
  whenever the owning bridge (not this agent) restarts, and there's no way
  to tell that apart from a real press using the count alone. See its doc
  comment for the reasoning.

There is deliberately no device type dedicated to "the doorbell" for a
*camera*: any detection-capable `Camera` gets `ObjectDetection` and reports
under its own name, so a person detected at any camera (not just one at a
front door) surfaces the same way. A press-only doorbell *button* (no
camera) is the one exception - see "Doorbell button" above.

## Including a device

Google Home visibility is opt-in, not opt-out: `Device.Config.
google_home_visible`'s zero value is false, so a device `deviceToAction`
can translate still stays out of SYNC until an admin explicitly shows it -
adminui's `/devices` page has a "Show in Google Home" toggle per device,
persisted the same way a device rename is (see `house.DeviceConfigOverlay`
in `service/house/deviceconfig.go`). `Agent.processSyncRequest` excludes
any device without that flag (or `google_home_doorbell` - see "Doorbell
button" above, which satisfies this gate on its own) set from the SYNC
response, same as one
`deviceToAction` can't map at all - this only takes effect when
`googlehome-agentd`'s `bridge_addr` points at `housed` (which embeds the
overlay); pointed directly at a standalone `bridgefacaded`, the toggle has
no effect, the same gap `DeviceConfigOverlay`'s own doc comment notes for
renames.

## What you still need to do yourself

This integration needs a few things only you can set up, none of which
belong in this repo (see `AGENTS.md`'s "No deployment-specific addressing"):

- Register a Smart Home Action project in the Google Actions console,
  pointing its fulfillment URL at wherever `googlehomed` ends up publicly
  reachable (`https://<your-public-host>/fulfillment`). `googlehomed`
  itself now serves the account-linking OAuth2 endpoints (`oauth.go`'s
  `/oauth/authorize` and `/oauth/token` - every grant they issue just
  hands back the one static `auth_token`, see
  `cmd/googlehomed/auth.go`'s `staticTokenValidator` doc comment for why a
  single-user deployment doesn't need a real multi-user OAuth2 server
  behind them) - paste `googlehome.oauth.client_id`/`client_secret` into
  the console's "OAuth Client Information" section along with
  `https://<your-public-host>/oauth/authorize` and `/oauth/token` as the
  Authorization/Token URLs, and copy the console's own
  `redirect_uri` (`oauth-redirect[-sandbox].googleusercontent.com/r/<project-id>`)
  back into `googlehome.oauth.redirect_uri`.
- Create a Google service account with HomeGraph API access under that same
  project, and point `googlehome.homegraph.creds_file` at its key.
- Put `googlehomed` behind a reverse proxy (Caddy, with ACME) for the
  publicly-trusted TLS certificate Google requires on the fulfillment
  webhook - house-config already does this for its other public-facing
  services.
- All real addressing (where `googlehomed` runs, `googlehome-agentd`'s
  `bridge_addr`/`relay_addr`, TLS cert paths) lives in house-config, not
  here - see each `cmd/*/`.*.example.yaml`.
