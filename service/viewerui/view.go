package main

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
	"github.com/rmrobinson/house/service/lib/houseview"
)

type floorView struct {
	ID     string
	Name   string
	Active bool
}

type roomRowView struct {
	ID     string
	Name   string
	Active bool
	// Occ is "yes", "no" or "unknown" (no linked sensor has reported) -
	// used as a CSS class suffix for the occupancy dot.
	Occ string
	// Properties feeds the floor summary's per-room readings.
	Properties houseview.Properties
	// NowPlaying is "" when nothing in the room is playing or paused -
	// see roomNowPlaying.
	NowPlaying string
}

// OccLabel is the dot's text alternative.
func (r roomRowView) OccLabel() string { return occupancyLabel(r.Occ) }

type deviceView struct {
	ID     string
	Name   string
	Kind   string
	Online bool
	// CanToggle is true when the device has a controllable OnOff trait; On
	// is its current state.
	CanToggle bool
	On        bool
	// CanDim is true when the device has a controllable Brightness trait;
	// Level is its current 0-100 level.
	CanDim bool
	Level  int
	// NowPlaying is this device's own MediaSummary, shown in its readings row
	// regardless of whether CanControlMedia is set (a read-only media player
	// still reports what's playing).
	NowPlaying string
	// CanControlMedia is true when the device's Media trait allows control;
	// IsPlaying picks the play/pause button's icon and action. CanSkipForward/
	// CanSkipBackward gate the next/previous buttons individually.
	CanControlMedia bool
	IsPlaying       bool
	CanSkipForward  bool
	CanSkipBackward bool
	// CanControlVolume is true when the device's Volume trait allows
	// control; VolumeLevel/VolumeMax bound the slider.
	CanControlVolume bool
	VolumeLevel      int
	VolumeMax        int
	IsCamera         bool
	// CanOperateDoor is true when the device's OpenClose trait allows
	// control; DoorOpen picks which action the button offers (and its
	// label). With the position unknown (the sensor hasn't reported, or is
	// dead) OPEN/CLOSE can't be chosen safely, so CanTriggerDoor offers a
	// plain press of the opener's button instead.
	CanOperateDoor bool
	DoorOpen       bool
	CanTriggerDoor bool
	// Presets are a StandingDesk's preset buttons (its Mode trait's
	// available_modes), one control each; CurrentPreset is the one last
	// activated, if the bridge reports it.
	// CanColour is true when the device takes a colour (hue/saturation or
	// RGB): ColourHex is the picker's current value. CanColourTemp is true
	// when it also (or only) takes a white colour temperature, in kelvin.
	CanColour     bool
	ColourHex     string
	CanColourTemp bool
	ColourTempK   int
	ColourTempMin int
	ColourTempMax int

	Presets       []presetView
	CurrentPreset string
	// Readings are this device's own measurements (temperature, humidity,
	// power, ...), shown in a second row under it; see houseview.Readings.
	Readings []houseview.Reading
	// Sparks is true when the device has numeric readings and a metrics
	// server is configured: its row gets a lazily loaded sparklines row
	// (SparksHref), see metrics.go.
	Sparks     bool
	SparksHref string
	// ViewHref opens this camera's player. RowView is true when it's the
	// room's only camera, so its own row carries the View button; with
	// several, the DEVICES header offers one View that opens a picker.
	ViewHref string
	RowView  bool
	Error    string
	// CanPin is true when the device has something to control (and isn't a
	// camera, whose player needs the room page), so it gets a pin star;
	// Pinned is whether it is currently pinned to the overview.
	CanPin bool
	Pinned bool
}

// doorPINForm is a garage-door control which asks for the PIN before it sends
// Door ("open" or "trigger").
type doorPINForm struct {
	Door  string
	Label string
	// Aria says what the button does, for assistive tech.
	Aria string
}

// DoorPINForm is the PIN-protected control this device offers, or nil: OPEN
// when the door is known closed, TRIGGER when its position is unknown. CLOSE
// isn't here - it never asks for a PIN.
func (dv deviceView) DoorPINForm() *doorPINForm {
	switch {
	case dv.CanOperateDoor && !dv.DoorOpen:
		return &doorPINForm{Door: "open", Label: "Open", Aria: "open"}
	case dv.CanTriggerDoor:
		return &doorPINForm{Door: "trigger", Label: "Trigger", Aria: "press opener button (position unknown)"}
	}
	return nil
}

// presetView is one Mode value offered as a button.
type presetView struct {
	Value string
	Label string
}

// presetLabel makes a preset's mode value readable on a button:
// "preset_3_stand" -> "3 STAND".
func presetLabel(mode string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(mode, "preset_"), "_", " "))
}

type roomDetailView struct {
	ID         string
	Name       string
	Properties houseview.Properties
	// NowPlaying is "" when nothing in the room is playing or paused -
	// see roomNowPlaying.
	NowPlaying string
	Devices    []deviceView
	// Cameras are the linked Camera devices - one VIEW CAMERA button each.
	Cameras []deviceView
}

type floorPanelView struct {
	BuildingID string
	Floors     []floorView
	FloorID    string
	FloorName  string
	Rooms      []roomRowView
}

type buildingPageData struct {
	ID   string
	Name string
	// Trends is whether a metrics server is configured (the tab bar's Trends tab).
	Trends bool
	Panel  floorPanelView
	// Room is preloaded when a room is requested directly (?room=) rather
	// than via an htmx swap; nil otherwise.
	Room *roomDetailView
}

type cameraView struct {
	RoomID string
	Name   string
	// URL is the WHEP endpoint; empty when the camera reports no usable
	// http(s) stream URL, in which case Message says why.
	URL     string
	Message string
	// ICEServers is a JSON array of STUN/TURN urls for the peer connection
	// ("[]" on a LAN).
	ICEServers string
}

// whepURL picks the stream URL a browser can play: the first WEBRTC_WHEP
// endpoint (endpoints are in preference order), else - for a bridge that
// only fills the deprecated State.url - that url if it is http(s). The URL is empty when nothing is playable, in which case reason says why, without echoing any url
// (RTSP urls commonly embed credentials).
func whepURL(ms *apiTrait.MediaStream) (streamURL, reason string) {
	state := ms.GetState()
	for _, ep := range state.GetEndpoints() {
		if ep.GetProtocol() == apiTrait.MediaStream_WEBRTC_WHEP && isHTTP(ep.GetUrl()) {
			return ep.GetUrl(), ""
		}
	}
	if len(state.GetEndpoints()) == 0 && isHTTP(state.GetUrl()) {
		return state.GetUrl(), ""
	}
	if len(state.GetEndpoints()) == 0 && state.GetUrl() == "" {
		return "", "This camera isn't reporting a stream URL."
	}
	return "", "This camera doesn't offer a WebRTC (WHEP) stream a browser can play."
}

func isHTTP(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func occupancy(p *api2.Room_Properties) string {
	switch {
	case p == nil || p.Occupied == nil:
		return "unknown"
	case p.GetOccupied():
		return "yes"
	default:
		return "no"
	}
}

// occupancyLabel is the text alternative for the occupancy dot's colour.
func occupancyLabel(occ string) string {
	switch occ {
	case "yes":
		return "occupied"
	case "no":
		return "vacant"
	default:
		return "occupancy unknown"
	}
}

func deviceToView(d *apiDevice.Device) deviceView {
	dv := deviceView{
		ID:       d.GetId(),
		Name:     houseview.DisplayName(d),
		Kind:     houseview.Kind(d),
		Online:   d.GetAddress().GetIsReachable(),
		IsCamera: d.GetCamera() != nil,
		Readings: houseview.Readings(d),
	}
	if onOff := houseview.OnOff(d); onOff != nil && onOff.GetAttributes().GetCanControl() {
		dv.CanToggle = true
		dv.On = onOff.GetState().GetIsOn()
	}
	if b := houseview.Brightness(d); b != nil && b.GetAttributes().GetCanControl() {
		dv.CanDim = true
		dv.Level = int(max(0, min(100, b.GetState().GetLevel())))
	}
	if c := lightColour(d); c.GetAttributes().GetCanControl() {
		dv.ColourHex = "#ffffff"
		switch c.GetAttributes().GetMode() {
		case apiTrait.Colour_Attributes_MODE_RGB:
			dv.CanColour = true
			if rgb := c.GetState().GetRgb(); rgb != nil {
				dv.ColourHex = fmt.Sprintf("#%02x%02x%02x", clamp8(rgb.GetRed()), clamp8(rgb.GetGreen()), clamp8(rgb.GetBlue()))
			}
		case apiTrait.Colour_Attributes_MODE_HSB:
			dv.CanColour = true
			if hsb := c.GetState().GetHsb(); hsb != nil {
				dv.ColourHex = hsbHex(float64(hsb.GetHue()), float64(hsb.GetSaturation())/100)
			}
		}
		if r := c.GetAttributes().GetColourTemperatureRange(); r != nil && r.GetMaxK() > r.GetMinK() && r.GetMinK() > 0 {
			dv.CanColourTemp = true
			dv.ColourTempMin, dv.ColourTempMax = int(r.GetMinK()), int(r.GetMaxK())
			dv.ColourTempK = int(max(r.GetMinK(), min(r.GetMaxK(), c.GetState().GetColourTemperatureK())))
		}
	}
	if m := houseview.Media(d); m != nil {
		dv.NowPlaying = houseview.MediaSummary(m, houseview.App(d).GetState().GetApplicationName())
		if dv.NowPlaying != "" {
			// Shown as the first entry of the device's readings row.
			dv.Readings = append([]houseview.Reading{{Label: "Playing", Value: dv.NowPlaying}}, dv.Readings...)
		}
		if attrs := m.GetAttributes(); attrs.GetCanControl() {
			dv.CanControlMedia = true
			dv.IsPlaying = m.GetState().GetPlaybackState() == apiTrait.Media_PS_PLAYING
			dv.CanSkipForward = attrs.GetCanSkipForward()
			dv.CanSkipBackward = attrs.GetCanSkipBackward()
		}
	}
	if v := houseview.Volume(d); v != nil && v.GetAttributes().GetCanControl() {
		dv.CanControlVolume = true
		dv.VolumeLevel = int(v.GetState().GetLevel())
		dv.VolumeMax = int(v.GetAttributes().GetMaximumLevel())
		if dv.VolumeMax <= 0 {
			// Attributes.maximum_level is required by the trait's contract,
			// but a slider with max=0 is degenerate - fall back rather than
			// render one no drag can move.
			dv.VolumeMax = 100
		}
	}
	if oc := d.GetGarageDoor().GetOpenClose(); oc.GetAttributes().GetCanControl() {
		switch oc.GetState().GetPosition() {
		case apiTrait.OpenClose_POSITION_OPEN:
			dv.CanOperateDoor, dv.DoorOpen = true, true
		case apiTrait.OpenClose_POSITION_CLOSED:
			dv.CanOperateDoor = true
		default:
			dv.CanTriggerDoor = true
		}
	}
	if mode := d.GetStandingDesk().GetMode(); mode.GetAttributes().GetCanControl() {
		for _, m := range mode.GetAttributes().GetAvailableModes() {
			dv.Presets = append(dv.Presets, presetView{Value: m, Label: presetLabel(m)})
		}
		dv.CurrentPreset = mode.GetState().GetCurrentMode()
	}
	dv.CanPin = !dv.IsCamera && (dv.CanToggle || dv.CanDim || dv.CanControlMedia || dv.CanControlVolume ||
		dv.CanOperateDoor || dv.CanTriggerDoor || len(dv.Presets) > 0)
	return dv
}

// roomNowPlaying summarizes what's audibly or visibly active among devices -
// the first device (in display order) with a non-empty MediaSummary, prefixed
// with its name so a room with more than one media-capable device isn't
// ambiguous about which one is meant. Used by both the floor summary row and
// the room detail top bar, live-updated the same way (see sse.go).
func roomNowPlaying(devices []*apiDevice.Device) string {
	for _, d := range houseview.SortDevices(devices) {
		if s := houseview.MediaSummary(houseview.Media(d), houseview.App(d).GetState().GetApplicationName()); s != "" {
			return houseview.DisplayName(d) + ": " + s
		}
	}
	return ""
}

// roomToDetail builds a room's detail pane; sparks says whether a metrics
// server is configured, which gives each device with numeric readings a
// sparklines row.
func roomToDetail(r *api2.Room, sparks bool) roomDetailView {
	rv := roomDetailView{
		ID:         r.GetId(),
		Name:       r.GetConfig().GetName(),
		Properties: houseview.PropertiesToView(r.GetProperties()),
		NowPlaying: roomNowPlaying(r.GetDevices()),
	}
	for _, d := range houseview.SortDevices(r.GetDevices()) {
		dv := deviceToView(d)
		if sparks && hasMetricReadings(dv.Readings) {
			dv.Sparks = true
			dv.SparksHref = sparkHref(dv.ID)
		}
		if dv.IsCamera {
			dv.ViewHref = "/rooms/" + url.PathEscape(rv.ID) + "/camera/" + url.PathEscape(dv.ID)
			rv.Cameras = append(rv.Cameras, dv)
		}
		rv.Devices = append(rv.Devices, dv)
	}
	if len(rv.Cameras) == 1 {
		for i := range rv.Devices {
			rv.Devices[i].RowView = rv.Devices[i].IsCamera
		}
	}
	return rv
}

// sortFloors orders floors by sort_order (then name), matching adminui's
// level-list order.
func sortFloors(floors []*api2.Floor) {
	slices.SortFunc(floors, func(a, b *api2.Floor) int {
		return cmp.Or(
			cmp.Compare(a.GetSortOrder(), b.GetSortOrder()),
			cmp.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName())),
		)
	})
}

// sortRooms orders rooms by name - Room has no stored position field, so
// name is the stable order available today.
func sortRooms(rooms []*api2.Room) {
	slices.SortFunc(rooms, func(a, b *api2.Room) int {
		return cmp.Or(
			cmp.Compare(strings.ToLower(a.GetConfig().GetName()), strings.ToLower(b.GetConfig().GetName())),
			cmp.Compare(a.GetId(), b.GetId()),
		)
	})
}

// tabView is one entry of the bottom tab bar (a left rail on wide screens).
type tabView struct {
	Label  string
	Href   string
	Icon   string
	Active bool
}

// tabBar is the primary navigation for a building: Home (the overview),
// Rooms (floors and rooms), Cameras and, when a metrics server is configured,
// Trends. active is "home", "rooms", "cameras" or "trends".
func tabBar(buildingID, active string, trends bool) []tabView {
	base := "/buildings/" + buildingID
	tabs := []tabView{
		{Label: "Home", Href: base + "/overview", Icon: "home", Active: active == "home"},
		{Label: "Rooms", Href: base, Icon: "rooms", Active: active == "rooms"},
		{Label: "Cameras", Href: base + "/cameras", Icon: "cameras", Active: active == "cameras"},
	}
	if trends {
		tabs = append(tabs, tabView{Label: "Trends", Href: base + "/trends", Icon: "trends", Active: active == "trends"})
	}
	return tabs
}

// SheetHref is the URL of the device's bottom sheet.
func (d deviceView) SheetHref() string { return "/devices/" + url.PathEscape(d.ID) + "/sheet" }

// CommandHref is the URL a tile's buttons post commands to.
func (d deviceView) CommandHref() string { return "/devices/" + url.PathEscape(d.ID) + "/commands" }

// PinHref is the URL that pins or unpins the device.
func (d deviceView) PinHref() string { return "/devices/" + url.PathEscape(d.ID) + "/pin" }

// MoveHref is the URL that moves the device within the PINNED box.
func (d deviceView) MoveHref(buildingID string) string {
	return "/buildings/" + url.PathEscape(buildingID) + "/pins/" + url.PathEscape(d.ID) + "/move"
}

// TilePrimary is what tapping a pinned tile does: "toggle" (on/off), "playback"
// (play/pause) or "" - a device whose safe one-tap action isn't obvious (a
// door, a dimmer, a desk preset) opens its controls instead, and so does a
// long press on any tile.
func (d deviceView) TilePrimary() string {
	switch {
	case d.CanOperateDoor, d.CanTriggerDoor:
		return ""
	case d.Kind == "Thermostat":
		// Its on/off switches the furnace off: too easy to do by a stray tap.
		return ""
	case d.CanToggle:
		return "toggle"
	case d.CanControlMedia:
		return "playback"
	}
	return ""
}

// TileOn is whether the tile is drawn as active.
func (d deviceView) TileOn() bool {
	return (d.CanToggle && d.On) || d.IsPlaying || (d.CanOperateDoor && d.DoorOpen)
}

// TileClass is the tile's class list.
func (d deviceView) TileClass() string {
	if d.TileOn() {
		return "ptile on"
	}
	return "ptile"
}

// TileState is the short line under a tile's name.
func (d deviceView) TileState() string {
	switch {
	case !d.Online:
		return "Offline"
	case d.CanOperateDoor:
		if d.DoorOpen {
			return "Open"
		}
		return "Closed"
	case d.CanTriggerDoor:
		return "Position unknown"
	case d.CanToggle:
		if !d.On {
			return "Off"
		}
		if d.CanDim {
			return "On · " + strconv.Itoa(d.Level) + "%"
		}
		return "On"
	case d.CanControlMedia || d.NowPlaying != "":
		switch {
		case d.IsPlaying && d.NowPlaying != "":
			return "Playing · " + d.NowPlaying
		case d.IsPlaying:
			return "Playing"
		}
		return "Paused"
	case d.CanDim:
		return strconv.Itoa(d.Level) + "%"
	}
	for _, p := range d.Presets {
		if p.Value == d.CurrentPreset {
			return p.Label
		}
	}
	return "Tap for controls"
}

// lightColour is the device's colour trait: on a light, or on a generic
// device that carries one. Nil when there is none.
func lightColour(d *apiDevice.Device) *apiTrait.Colour {
	switch {
	case d.GetLight() != nil:
		return d.GetLight().GetColour()
	case d.GetGeneric() != nil:
		return d.GetGeneric().GetColour()
	}
	return nil
}

func clamp8(v int32) int32 { return max(0, min(255, v)) }

// hsbHex is the "#rrggbb" of a hue (degrees) and saturation (0-1) at full
// value - the colour the picker shows for a light's hue/saturation state.
func hsbHex(hue, sat float64) string {
	hue = math.Mod(math.Mod(hue, 360)+360, 360)
	sat = math.Max(0, math.Min(1, sat))
	c := sat
	x := c * (1 - math.Abs(math.Mod(hue/60, 2)-1))
	m := 1 - c
	var r, g, b float64
	switch {
	case hue < 60:
		r, g, b = c, x, 0
	case hue < 120:
		r, g, b = x, c, 0
	case hue < 180:
		r, g, b = 0, c, x
	case hue < 240:
		r, g, b = 0, x, c
	case hue < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	to8 := func(v float64) int { return int(math.Round((v + m) * 255)) }
	return fmt.Sprintf("#%02x%02x%02x", to8(r), to8(g), to8(b))
}

// parseHexColour reads "#rrggbb".
func parseHexColour(s string) (r, g, b int, ok bool) {
	if len(s) != 7 || s[0] != '#' {
		return 0, 0, 0, false
	}
	v, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return int(v >> 16 & 0xff), int(v >> 8 & 0xff), int(v & 0xff), true
}

// rgbToHSB is hue (0-360), saturation and value (0-100) of an RGB colour.
func rgbToHSB(r, g, b int) (hue, sat, val int) {
	rf, gf, bf := float64(r)/255, float64(g)/255, float64(b)/255
	mx, mn := math.Max(rf, math.Max(gf, bf)), math.Min(rf, math.Min(gf, bf))
	d := mx - mn
	var h float64
	switch {
	case d == 0:
		h = 0
	case mx == rf:
		h = math.Mod((gf-bf)/d, 6)
	case mx == gf:
		h = (bf-rf)/d + 2
	default:
		h = (rf-gf)/d + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	if mx > 0 {
		sat = int(math.Round(d / mx * 100))
	}
	return int(math.Round(h)) % 360, sat, int(math.Round(mx * 100))
}
