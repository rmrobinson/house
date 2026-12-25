# house

A home automation system that runs on your own network, built from small gRPC
services around one shared device model.

Projects such as Home Assistant and OpenHAB tend to couple the device
abstraction, automation and UI layers tightly together. `house` keeps them
apart: **bridges** translate third-party systems into a common protobuf API, the
**house** service knows where those devices physically are, and automation and
UIs are ordinary clients of that API.

This is one person's single-house system, written against and tested on the
hardware that house has. It is shared in case it is useful, not as a supported
product, and several bridges are read-only. The core runs entirely on your own
network. A few optional pieces reach outside it: Google Home integration, email
notifications through an SMTP relay, and the dashboard's weather feed.

## Concepts

- A **device** is one piece of hardware, described as a set of **traits**
  (OnOff, Brightness, Thermostat, ...). Each trait says what the device *can* do
  (`attributes`) and what is *currently true* (`state`).
- A **bridge** is a service that speaks one third-party protocol (Zigbee, Cast,
  Roku, ...) and exposes its devices over gRPC.
- The **facade** is a single endpoint that presents many bridges as one. `housed`
  embeds it, so clients usually talk to `housed` alone.
- The **house** service adds the physical layout: buildings, floors, rooms, and
  which devices are in which room.
- A **policy** is an automation: a condition plus a Lua script that runs when
  the condition becomes true.

## System diagram

```mermaid
flowchart TB
    subgraph clients["Control points"]
        viewerui["viewerui<br/>dashboard / PWA"]
        adminui["adminui<br/>setup and policy editor"]
        bridgecli["bridgecli<br/>command line"]
        google["Google Home"]
    end

    subgraph automation["Automation"]
        policyd["policyd<br/>conditions + Lua"]
        notificationd["notificationd<br/>email"]
    end

    subgraph core["Core"]
        housed["housed<br/>HouseService + BridgeService facade"]
        housedb[("SQLite")]
    end

    subgraph history["History"]
        metricsd["metricsd"]
        influx[("InfluxDB v2")]
    end

    subgraph bridges["Bridges (one process each)"]
        direction LR
        zigbee["zigbee"]
        zwave["zwave"]
        cast["cast"]
        esphome["esphome"]
        others["..."]
    end

    devices["Devices and third-party systems"]

    viewerui --> housed
    adminui --> housed
    adminui -->|PolicyService| policyd
    viewerui -->|charts| metricsd
    google <--> googlehomed["googlehomed<br/>public webhook"]
    agent["googlehome-agentd"] -->|dials out| googlehomed
    agent --> housed
    policyd --> housed
    policyd --> notificationd
    metricsd --> housed
    metricsd --> influx
    housed --- housedb
    housed --> bridges
    bridgecli -.->|any BridgeService| bridges
    bridges --> devices
```

Arrows point from the caller to the service it calls. State changes flow back
over gRPC server streams. Every gRPC listener can use mutual TLS; the web UIs and
the Google Home webhook are plain HTTP, meant to sit behind a reverse proxy.

## What's built

### Core

| Component | What it does |
|---|---|
| [`api`](api/README.md) | The protobuf contract: `Bridge`, `Device`, `Command`, and composable [traits](api/trait/README.md) (OnOff, Brightness, Thermostat, Battery, ...). |
| `service/house` (`housed`) | Buildings, floors and rooms, device-to-room links, device renames, per-room aggregated readings, occupancy and house mode. |
| [`service/bridge`](service/bridge/README.md) | The framework every bridge is built on, plus a facade that presents many bridges as one (embedded in `housed`, or standalone as `bridgefacaded`). |
| `service/policy` (`policyd`) | Automations: a condition expression (device attributes, button presses, detections, schedules, sunrise and sunset, held-for, AND/OR/NOT) paired with a Lua script. Policies can be simulated, and executions are logged. |
| `service/notification` (`notificationd`) | Sends messages, including attachments, to named recipients. Email is the only channel so far. |
| [`service/metrics`](service/metrics/README.md) (`metricsd`) | Records state changes and commands to InfluxDB, backfills sensor history, serves chart series, and ships a Grafana dashboard. |

### Control points

| Component | What it does |
|---|---|
| [`service/viewerui`](service/viewerui/README.md) | House dashboard: rooms, device controls, cameras, climate and history charts, PIN-protected garage door. Installable on a phone. |
| [`service/adminui`](service/adminui/README.md) | Set up buildings, floors and rooms; link and rename devices; write and test policies. |
| `clients/bridgecli` | Inspect and command any `BridgeService` from a terminal. |
| [`service/googlehome`](service/googlehome/README.md) | Google Home voice control, camera viewing and notifications. |

### Bridges

| Bridge | Connects to | Can command devices |
|---|---|---|
| [`zigbee`](bridges/zigbee/README.md) | Zigbee network through zigbee2mqtt | yes |
| [`zwave`](bridges/zwave/README.md) | Z-Wave network through zwave-js-ui | yes |
| [`esphome`](bridges/esphome/README.md) | ESPHome nodes | yes |
| [`cast`](bridges/cast/README.md) | Google Cast speakers and displays | yes |
| [`webos`](bridges/webos/README.md) | LG webOS TVs | yes |
| [`ecobee`](bridges/ecobee/README.md) | ecobee thermostat over HomeKit (local) | yes |
| [`nanoleaf`](bridges/nanoleaf/README.md) | Nanoleaf light panels | yes |
| [`monop-amp`](bridges/monop-amp/README.md) | Monoprice multi-zone amplifier | yes |
| `raspi-clock` | Raspberry Pi seven-segment clock | yes |
| `frigate` | Frigate NVR cameras, motion and object detection | read only |
| `omada` | Omada network controller (devices and presence) | read only |
| `plex` | Plex now playing | read only |
| [`roku`](bridges/roku/README.md) | Roku players | read only |
| [`airthings`](bridges/airthings/README.md) | Airthings air quality sensors over Bluetooth (Linux only) | read only |
| [`apc-ups`](bridges/apc-ups/README.md) | APC UPS through apcupsd | read only |
| [`tesla-charger`](bridges/tesla-charger/README.md) | Tesla wall charger | read only |
| [`example`](bridges/example/README.md) | Fake light and sensor, for development | yes |

## What's next

See [`TODO.md`](TODO.md) for what's planned, including design notes and open
questions. It also records the original design goals that aren't built yet: a
House Query Language (HQL) for selecting devices by their properties, and
portable per-user automation.

## Getting started

### Prerequisites

- [Bazelisk](https://github.com/bazelbuild/bazelisk). It picks up the Bazel
  version in `.bazelversion`, and Bazel downloads the Go toolchain itself.
- macOS or Linux. The `airthings` bridge builds only on Linux.

Use Bazel rather than `go build`: the Go code for the protobuf API is generated
at build time.

### Build and test

```sh
git clone https://github.com/rmrobinson/house.git
cd house
bazel build //...
bazel test //...
```

The first build compiles `protoc` and takes a while.

### Try it without any hardware

This runs the example bridge behind `housed`, with the admin UI on top. From the
repository root, create a scratch directory with minimal configs:

```sh
bazel build //bridges/example //service/house/cmd/housed //clients/bridgecli \
  //service/adminui //service/viewerui //service/policy/cmd/policyd

export BIN=$PWD/bazel-bin
mkdir -p /tmp/house-demo && cd /tmp/house-demo

cat > example.yaml <<EOF
bridge:
  id: ""
  listen_port: 17001
EOF

cat > housed.yaml <<EOF
house:
  db: house.db
  listen_port: 1337
bridge:
  id: ""
  host: localhost
facade:
  bridges:
    - address: "localhost:17001"
EOF

cat > adminui.yaml <<EOF
adminui:
  listen_port: 8080
  house_addr: "localhost:1337"
EOF
```

Start the three services. They log to the terminal; `kill $(jobs -p)` stops
everything started with `&` in this shell:

```sh
$BIN/bridges/example/example_/example &
$BIN/service/house/cmd/housed/housed_/housed &
$BIN/service/adminui/adminui_/adminui &
```

Open <http://localhost:8080> to create a building, floor and room, and link the
example devices to the room. They appear about 15 seconds after startup, which
the example bridge does on purpose to mimic slow discovery.

`housed` writes the bridge ID it generated into `housed.yaml`, and the
`bridgecli` `bridge` commands need it. The `device` commands don't:

```sh
CLI=$BIN/clients/bridgecli/bridgecli_/bridgecli
# housed generated a bridge ID and wrote it into housed.yaml on first run
$CLI --addr localhost:1337 bridge listDevices --bridgeID "$(awk '$1=="id:"{print $2; exit}' housed.yaml)"
$CLI --addr localhost:1337 device onoff --deviceID dev1 --on
```

The first command lists two devices, `dev1` (a light) and `dev2` (a light
sensor). After the second, `dev1`'s `is_on` is `true`.

Default ports: `housed` 1337, `adminui` 8080, `viewerui` 8081, and each bridge its
own `bridge.listen_port` default, starting at 17001 for the example bridge.

### Add the dashboard and automations

With the services above still running, write `viewerui.yaml`:

```yaml
viewerui:
  listen_port: 8081
  house_addr: "localhost:1337"
```

Then:

```sh
$BIN/service/viewerui/viewerui_/viewerui &
$BIN/service/policy/cmd/policyd/policyd_/policyd \
  --addr localhost:8085 --bridge-addr localhost:1337 &
```

Open <http://localhost:8081> for the dashboard. To manage policies in the admin
UI, set its policy address to `localhost:8085` on the `/settings` page (or put
`policy_addr: "localhost:8085"` in `adminui.yaml`).

A first policy: dim `dev1` to 30% whenever it is turned on. In the admin UI's
**Policies > New**, use this as the condition and script, with "On condition
false" set to Complete:

```json
{"type":"use","name":"attribute.equals","params":{"DeviceID":"dev1","Key":"on_off.state.is_on","Value":true}}
```

```lua
home.setState("dev1", "brightness_absolute", {brightness_percent = 30})
```

Saving it doesn't fire it, because the light is already on. Turn the light off
and on again (`device onoff --deviceID dev1 --on=false`, then `--on`). The
execution log shows a `success` run, and `dev1`'s
brightness reads 30. More condition types are listed in the editor; real
examples are in `service/policy/scripts/`.

## Configuration and deployment

- Each service reads `<name>.yaml` from `/etc/house`, `$HOME/.config/house` or
  the current directory, and each has a `*.example.yaml` beside its source.
  `policyd` is configured with flags instead.
- Values such as tokens can live in a sibling secrets file and be referenced
  with `!secret`.
- TLS is off by default. Set the certificate, key and CA options to use mutual
  TLS, which you should do outside of local experiments.
- Container images for amd64 and arm64 are described in
  [`images/README.md`](images/README.md). `bazel build --config=rpi1` cross-compiles
  pure-Go bridges for a Raspberry Pi 1.
- This repository contains no deployment-specific addresses. Keep your hosts,
  real configs, secrets and personal policies in a separate repo of your own.
  The author's is `house-config`, and `AGENTS.md` explains the split.

## Contributing

[`AGENTS.md`](AGENTS.md) documents the repository layout, coding conventions and
how to verify a change. To add a bridge, start with
[`bridges/README.md`](bridges/README.md). After changing Go files or imports,
run `bazel run //:gazelle`. CI checks that both gazelle and `go mod tidy` leave
the tree unchanged, and runs all tests.

## License

[MIT](LICENSE).
