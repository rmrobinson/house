# Bridges

A bridge is a standalone service that translates between one third-party
system's native protocol and the `house` API (`api/`), and serves it over gRPC
as a `BridgeService`. See `service/bridge/README.md` for the framework every
bridge is built on, and the root `README.md` for the list of bridges.

## Adding a new bridge

Look at `bridges/example` first — its `README.md` says explicitly it exists
to demonstrate bridge usage patterns. `bridges/omada` and
`bridges/tesla-charger` are good real-world references (poll-based HTTP
APIs); `bridges/example` shows the signal-driven / event-based shape.

The shape is consistent across every bridge:
1. `main.go`: set up zap logger, load config via viper (config name matches
   the bridge, search paths are `/etc/house`, `$HOME/.config/house`, `.`;
   see the `*.example.yaml` in each bridge dir for the expected shape),
   generate+persist a `bridge.id` UUID on first run if missing, construct
   `bridge.NewService(logger)`, construct the bridge type, call
   `svc.RegisterHandler(handlerImpl, bridgeProto)`, start the handler's
   `Run(ctx)` loop (goroutine), then build the server with
   `bridge.TLSConfigFromViper()` and `bridge.NewServer(logger, svc, tlsCfg)` and
   call `ServeOnPort(...)`. Copy `bridges/example/main.go`.
2. A type implementing `bridge.Handler` (`service/bridge/service.go`):
   `SetBridgeConfig`, `ProcessCommand`, `Refresh`. Poll-based bridges also
   run a ticker loop calling `Refresh` on an interval and pushing changes via
   `svc.UpdateDevice(...)`; event-based bridges push updates as events
   arrive.
3. Call `svc.UpdateDevice`/`svc.UpdateBridge`/`svc.RemoveDevice` whenever
   real state changes — `Service` diffs against its cache
   (`proto.Equal`) and only fans out an `Update` to subscribers when
   something actually changed, so it's safe (if slightly wasteful) to call
   these liberally.
4. New bridge directory needs its own `BUILD.bazel` (`go_library` +
   `go_binary`, generate with gazelle), a `README.md`, and a
   `<name>.example.yaml` showing the config shape.
5. When building each `device.Device`, set `Config.Name` from whatever
   natural human-readable name the upstream protocol/config already gives
   you (a friendly name, hostname, configured device name, etc.) — keep it
   distinct from `Address.Address`, which is documented in
   `api/device/device.proto` as the *network* address the bridge reaches
   the device at (host/IP/MAC/UDN), not a display name. Skipping
   `Config.Name` isn't just a missing nice-to-have: `service/adminui`
   falls back to the raw `Device.Id` (often an IEEE address, MAC, or
   serial number) when it's unset, so the device shows up unreadably in
   the UI. Several early bridges shipped without it, and frigate even put the
   camera's name in `Address.Address`.
6. Give the bridge a `bridge.listen_port` default that no other bridge uses
   (`grep -rn listen_port bridges/*/main.go`), declared with
   `viper.SetDefault` in `main.go`.
7. Add a `bridge_image(...)` entry in `images/BUILD.bazel` and the name to
   `scripts/build-and-push.sh`. Deploying it is a `house-config` change; see
   that repo's "Adding a new bridge or service" checklist.

## Device notes

Hard-won facts about specific hardware and protocols. Add to this list when you
learn one the hard way, and check it before designing around a device.

- **zigbee2mqtt applies one attribute per `/set` message.** Send a
  multi-attribute change as separate messages. Composite keys such as
  `led_effect` are a single attribute and are fine.
- **Zigbee groups are one multicast.** Commanding a z2m group avoids the
  per-bulb queueing, retries and out-of-step bulbs that individual commands
  produce, but z2m publishes a group's state optimistically with no
  per-member acknowledgement. See the groups item in `TODO.md`.
- **Hue bulbs can't report their brightness back over Zigbee.** This was
  investigated and is not possible. Don't retry it.
- **A Hue Tap is a Green Power remote.** It can't be bound to a light or group,
  so it can only drive lights through policies. A normal bindable remote can
  control a group with no software in the path.
- **Inovelli VZM31-SN:** multi-tap button events arrive as the z2m `action`
  attribute, and the LED bar is `led_effect`. Enbrighten dimmers expose no LED
  control.
- **IKEA STARKVIND air purifier:** its only speed control is its `fan_mode`
  enum. Any `Speed` it reports is read-only telemetry.
- **Android TV apps (Plex) send no title over CASTV2.** Their session has
  artwork but no title, so don't assume a cast device's `Media` title is set;
  `houseview.MediaSummary` falls back to the app name.
