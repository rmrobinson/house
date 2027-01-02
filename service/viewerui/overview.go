package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
	weatherv1 "github.com/rmrobinson/house/api/weather/v1"
	"github.com/rmrobinson/house/service/lib/houseview"
)

// The overview is the landing page: whole-house tiles (mode, occupancy,
// total power, temperatures, leaks), every thermostat's setpoint, and one
// motion row per floor. It's live: handleOverviewEvents re-renders the body
// on change, and pops up the cameras of an exterior room when motion starts
// there (see motion_popup in templates/partials/overview.html).

// houseSnapshot is everything the overview is computed from: one building
// plus its floors and each floor's rooms (devices included).
type houseSnapshot struct {
	Building *api2.Building
	Floors   []*api2.Floor
	Rooms    map[string][]*api2.Room // by floor ID
	// Devices is every device the bridge facade knows, linked to a room or
	// not (a dead sensor nobody linked still matters). Empty falls back to
	// just the rooms' devices - see allDevices.
	Devices []*apiDevice.Device
	// Weather is the newest weather-server reading, nil when there's no
	// usable one; WeatherNote then says why.
	Weather     *weatherv1.WeatherReading
	WeatherNote string
	// Pinned is the pinned device IDs in display order (see pinstore.go).
	Pinned []string
}

func (s *Server) loadSnapshot(ctx context.Context, buildingID string) (houseSnapshot, error) {
	snap := houseSnapshot{Rooms: map[string][]*api2.Room{}, Pinned: s.pins.IDs()}
	var err error
	if snap.Building, err = s.house.GetBuilding(ctx, &api2.GetBuildingRequest{Id: buildingID}); err != nil {
		return snap, err
	}
	if snap.Floors, err = houseview.ListFloors(ctx, s.house, buildingID); err != nil {
		return snap, err
	}
	sortFloors(snap.Floors)
	for _, f := range snap.Floors {
		rooms, err := houseview.ListRoomsByFloor(ctx, s.house, f.GetId())
		if err != nil {
			return snap, err
		}
		sortRooms(rooms)
		snap.Rooms[f.GetId()] = rooms
	}
	if resp, err := s.bridge.ListDevices(ctx, &api2.ListDevicesRequest{}); err != nil {
		s.logger.Warn("overview: unable to list all devices, using room-linked ones only", zap.Error(err))
	} else {
		snap.Devices = resp.GetDevices()
	}
	snap.Weather, snap.WeatherNote = s.weather.current(time.Now())
	return snap, nil
}

// exteriorRooms is the set of room IDs on an exterior floor, mapped to
// whether each is currently occupied (motion).
func (snap houseSnapshot) exteriorRooms() map[string]bool {
	out := map[string]bool{}
	for _, f := range snap.Floors {
		if !f.GetExterior() {
			continue
		}
		for _, r := range snap.Rooms[f.GetId()] {
			out[r.GetId()] = r.GetProperties().GetOccupied()
		}
	}
	return out
}

type tileView struct {
	Label string
	Value string
	// Alert paints the value red (a leak).
	Alert bool
	// Note is dim text under the value, e.g. why a tile has no value.
	Note string
}

type thermostatView struct {
	Name     string
	Setpoint string
	Current  string
	Mode     string
	Hold     bool
}

type floorMotionView struct {
	ID       string
	Name     string
	Exterior bool
	// Motion is "yes", "no" or "unknown" - the same vocabulary as a room's
	// occupancy dot, so it reuses the dot CSS.
	Motion string
	// Active names the rooms currently showing motion.
	Active []string
	// Rooms is every room on the floor, for the front page's room list.
	Rooms []roomGlanceView
}

// roomGlanceView is one room on the front page: where it is, whether it shows
// motion, and the two numbers worth a glance (temperature, lights on).
type roomGlanceView struct {
	ID   string
	Name string
	// Motion is "yes", "no" or "unknown", as for a floor.
	Motion string
	// Temp is "" when no linked device reports one.
	Temp     string
	LightsOn int
}

// MotionLabel is the accessible name of the room's dot.
func (r roomGlanceView) MotionLabel() string { return motionLabel(r.Motion) }

// Lights is "1 light on" / "3 lights on", or "" when none are.
func (r roomGlanceView) Lights() string {
	switch {
	case r.LightsOn == 1:
		return "1 light on"
	case r.LightsOn > 1:
		return strconv.Itoa(r.LightsOn) + " lights on"
	}
	return ""
}

func (f floorMotionView) MotionLabel() string { return motionLabel(f.Motion) }

func motionLabel(m string) string {
	switch m {
	case "yes":
		return "motion"
	case "no":
		return "no motion"
	default:
		return "motion unknown"
	}
}

type overviewView struct {
	BuildingID string
	Name       string
	// Tiles is the HOUSE box (mode, occupancy, power, leaks). StatusTiles is
	// the STATUS box: things that need attention (UPS, unreachable/low-battery
	// devices, lights left on). The CLIMATE box has two sub-headings:
	// Interior (indoor temp, humidity, worst air quality, then each
	// thermostat) and Exterior (the weather server's reading).
	Tiles       []tileView
	StatusTiles []tileView
	Interior    []tileView
	Exterior    []tileView
	Thermostats []thermostatView
	Media       []mediaView
	Chargers    []chargerView
	// ChargingNow is the subset of Chargers actually charging: the front page
	// shows an EV charger only while it is in use.
	ChargingNow []chargerView
	// Headline is "All quiet" or "N things need you"; Attention lists the
	// things, and Subline is the quiet line under the headline (mode, who is
	// home). Glance is the three-number strip: inside, outside, power.
	Headline  string
	Subline   string
	Attention []attentionView
	Glance    []tileView
	Floors    []floorMotionView
	// ExteriorActive is true while any exterior room shows motion; the
	// client keys the camera popup's auto-close off it.
	ExteriorActive bool
}

// buildOverview computes the overview from snap. Pure, so it's unit-tested
// without a server.
func buildOverview(snap houseSnapshot) overviewView {
	v := overviewView{BuildingID: snap.Building.GetId(), Name: snap.Building.GetConfig().GetName()}

	var (
		powerW, indoorSum  float64
		havePower, indoorN int
		leaks              []string
		co2, voc, radon    = worstAir{label: "CO₂", unit: "ppm", alertAt: co2AlertPpm}, worstAir{label: "VOC", unit: "ppb", alertAt: vocAlertPpb}, worstAir{label: "Radon", unit: "Bq/m³", alertAt: radonAlertBqM3}
	)
	for _, f := range snap.Floors {
		fm := floorMotionView{ID: f.GetId(), Name: f.GetName(), Exterior: f.GetExterior(), Motion: "unknown"}
		for _, r := range snap.Rooms[f.GetId()] {
			p := r.GetProperties()
			if p == nil {
				p = &api2.Room_Properties{} // no linked device has reported yet
			}
			row := roomGlanceView{ID: r.GetId(), Name: r.GetConfig().GetName(), Motion: "unknown", LightsOn: lightsOn(r.GetDevices())}
			if p.TemperatureC != nil {
				row.Temp = fmt.Sprintf("%.1f°", p.GetTemperatureC())
			}
			if p.Occupied != nil {
				row.Motion = "no"
				if fm.Motion == "unknown" {
					fm.Motion = "no"
				}
				if p.GetOccupied() {
					row.Motion = "yes"
					fm.Motion = "yes"
					fm.Active = append(fm.Active, r.GetConfig().GetName())
				}
			}
			fm.Rooms = append(fm.Rooms, row)
			if p.PowerDrawW != nil {
				powerW += p.GetPowerDrawW()
				havePower++
			}
			if p.TemperatureC != nil {
				// An exterior room's temperature is not the indoor average.
				if !f.GetExterior() {
					indoorSum += p.GetTemperatureC()
					indoorN++
				}
			}
			if !f.GetExterior() {
				name := r.GetConfig().GetName()
				if p.Co2Ppm != nil {
					co2.add(float64(p.GetCo2Ppm()), name)
				}
				if p.VocPpb != nil {
					voc.add(float64(p.GetVocPpb()), name)
				}
				if p.RadonBqM3 != nil {
					radon.add(float64(p.GetRadonBqM3()), name)
				}
			}
			if p.GetWaterDetected() {
				leaks = append(leaks, r.GetConfig().GetName())
			}
		}
		if fm.Motion == "yes" && fm.Exterior {
			v.ExteriorActive = true
		}
		v.Floors = append(v.Floors, fm)
	}

	for _, d := range houseview.SortDevices(snap.allDevices()) {
		if d.GetThermostat() != nil {
			v.Thermostats = append(v.Thermostats, thermostatToView(d))
		}
	}

	state := snap.Building.GetState()
	v.Tiles = append(v.Tiles, tileView{Label: "Mode", Value: orDash(strings.ToUpper(state.GetMode()))})
	occ := ""
	if state != nil && state.Occupied != nil {
		occ = map[bool]string{true: "Occupied", false: "Vacant"}[state.GetOccupied()]
	}
	v.Tiles = append(v.Tiles, tileView{Label: "House", Value: orDash(occ)})
	power := ""
	if havePower > 0 {
		power = formatWatts(powerW)
	}
	v.Tiles = append(v.Tiles, tileView{Label: "Power", Value: orDash(power), Note: "metered devices only"})
	indoor := ""
	if indoorN > 0 {
		indoor = fmt.Sprintf("%.1f°C", indoorSum/float64(indoorN))
	}
	v.Interior = append(v.Interior, tileView{Label: "Temp", Value: orDash(indoor), Note: "room average"})
	v.Interior = append(v.Interior, humidityTile(snap), co2.tile(), voc.tile(), radon.tile())
	v.Exterior = exteriorTiles(snap.Weather, snap.WeatherNote)
	leak := tileView{Label: "Water", Value: "Dry"}
	if len(leaks) > 0 {
		leak = tileView{Label: "Water", Value: "Detected", Alert: true, Note: strings.Join(leaks, ", ")}
	}
	v.Tiles = append(v.Tiles, leak)

	v.StatusTiles = statusTiles(snap)
	v.Media = mediaPlaying(snap)
	v.Chargers = chargers(snap)
	for _, c := range v.Chargers {
		if c.State == "Charging" {
			v.ChargingNow = append(v.ChargingNow, c)
		}
	}
	v.Attention = attention(v.Tiles, v.StatusTiles, v.Interior, v.Exterior)
	for _, c := range v.Chargers {
		if c.State == "Offline" {
			v.Attention = append(v.Attention, attentionView{Title: c.Name + ": Offline"})
		}
	}
	v.Headline = headline(len(v.Attention))
	v.Subline = subline(v.Tiles)
	v.Glance = glance(v)
	return v
}

// attentionView is one thing that needs the user: an alerting tile, reworded.
type attentionView struct {
	Title string
	Note  string
}

// attention collects every alerting tile (a leak, a UPS on battery, offline or
// low-battery devices, air quality over its threshold) so the front page can
// say so up front instead of leaving them to be noticed among the readings.
func attention(groups ...[]tileView) []attentionView {
	var out []attentionView
	seen := map[string]bool{}
	for _, g := range groups {
		for _, t := range g {
			title := t.Label + ": " + t.Value
			if t.Alert && !seen[title] {
				seen[title] = true
				out = append(out, attentionView{Title: title, Note: t.Note})
			}
		}
	}
	return out
}

func headline(n int) string {
	switch n {
	case 0:
		return "All quiet"
	case 1:
		return "1 thing needs you"
	default:
		return fmt.Sprintf("%d things need you", n)
	}
}

// subline is the building's mode and occupancy, e.g. "Home mode · Occupied",
// read from the HOUSE tiles by label.
func subline(tiles []tileView) string {
	val := func(label string) string {
		for _, t := range tiles {
			if t.Label == label && t.Value != "" && t.Value != "—" {
				return t.Value
			}
		}
		return ""
	}
	var parts []string
	if m := val("Mode"); m != "" {
		r, n := utf8.DecodeRuneInString(m)
		parts = append(parts, string(unicode.ToUpper(r))+strings.ToLower(m[n:])+" mode")
	}
	if o := val("House"); o != "" {
		parts = append(parts, o)
	}
	return strings.Join(parts, " · ")
}

// glance is the three numbers worth a look every day: inside, outside, power.
func glance(v overviewView) []tileView {
	inside := tileView{Label: "Inside", Value: "—"}
	if len(v.Interior) > 0 {
		inside.Value = v.Interior[0].Value
	}
	outside := tileView{Label: "Outside", Value: "—"}
	// exteriorTiles leads with Temp when the weather server has a reading, and
	// with a single "Weather" placeholder when it hasn't.
	if len(v.Exterior) > 0 && v.Exterior[0].Label == "Temp" {
		outside.Value, outside.Note = v.Exterior[0].Value, v.Exterior[0].Note
	}
	power := tileView{Label: "Power", Value: "—"}
	for _, t := range v.Tiles {
		if t.Label == "Power" {
			power.Value = t.Value
		}
	}
	return []tileView{inside, outside, power}
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func formatWatts(w float64) string {
	if w >= 1000 {
		return fmt.Sprintf("%.2f kW", w/1000)
	}
	return fmt.Sprintf("%.0f W", w)
}

// thermostatToView picks the setpoint that's actually in effect for the
// thermostat's target mode: heat's for HEAT, cool's for COOL, the band for
// AUTO, none for OFF.
func thermostatToView(d *apiDevice.Device) thermostatView {
	st := d.GetThermostat().GetThermostat().GetState()
	if st == nil {
		st = &apiTrait.Thermostat_State{}
	}
	tv := thermostatView{
		Name:     houseview.DisplayName(d),
		Current:  "—",
		Setpoint: "—",
		Hold:     st.GetHoldActive(),
	}
	if st.GetCurrentTemperatureCelsius() != 0 {
		tv.Current = fmt.Sprintf("%.1f°C", st.GetCurrentTemperatureCelsius())
	}
	switch st.GetTargetMode() {
	case apiTrait.Thermostat_HEAT:
		tv.Mode = "Heat"
		if st.HeatSetpointCelsius != nil {
			tv.Setpoint = fmt.Sprintf("%.1f°C", st.GetHeatSetpointCelsius())
		}
	case apiTrait.Thermostat_COOL:
		tv.Mode = "Cool"
		if st.CoolSetpointCelsius != nil {
			tv.Setpoint = fmt.Sprintf("%.1f°C", st.GetCoolSetpointCelsius())
		}
	case apiTrait.Thermostat_AUTO:
		tv.Mode = "Auto"
		if st.HeatSetpointCelsius != nil && st.CoolSetpointCelsius != nil {
			tv.Setpoint = fmt.Sprintf("%.1f–%.1f°C", st.GetHeatSetpointCelsius(), st.GetCoolSetpointCelsius())
		}
	case apiTrait.Thermostat_OFF:
		tv.Mode, tv.Setpoint = "Off", "Off"
	}
	return tv
}

type overviewPageData struct {
	ID       string
	Name     string
	Overview overviewView
	// Pinned is the PINNED box. It is rendered outside the live-swapped
	// overview bodies (like TRENDS), so a re-render can't reset a slider
	// mid-drag; its rows update through per-device pushes instead. Built only
	// for the page itself: the debounced re-render never shows it.
	Pinned pinnedView
	// Trends is whether to show the TRENDS box (a metrics server is configured).
	Trends bool
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, err := s.loadSnapshot(r.Context(), id)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	ov := buildOverview(snap)
	s.renderPage(w, "overview", overviewPageData{ID: id, Name: ov.Name, Overview: ov, Pinned: buildPinned(snap), Trends: s.metrics != nil})
}

// popupCamera is one camera in the motion popup.
type popupCamera struct {
	Name    string
	URL     string
	Message string
}

type motionPopupView struct {
	RoomName   string
	Cameras    []popupCamera
	ICEServers string
}

// handlePopup renders the camera overlay for a room - every camera linked to
// it. 204 (so htmx swaps nothing) when the room has none.
func (s *Server) handlePopup(w http.ResponseWriter, r *http.Request) {
	room, err := s.house.GetRoom(r.Context(), &api2.GetRoomRequest{Id: r.PathValue("id")})
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	pv := motionPopupView{RoomName: room.GetConfig().GetName(), ICEServers: s.iceServersJSON}
	for _, d := range houseview.SortDevices(room.GetDevices()) {
		if d.GetCamera() == nil {
			continue
		}
		pc := popupCamera{Name: houseview.DisplayName(d)}
		pc.URL, pc.Message = whepURL(d.GetCamera().GetMediaStream())
		if pc.URL != "" {
			pc.URL = whepProxyPath(room.GetId(), d.GetId())
		}
		pv.Cameras = append(pv.Cameras, pc)
	}
	if len(pv.Cameras) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.renderFragment(w, "motion_popup", pv)
}

// A re-render costs a ListFloors + a ListRooms per floor (each resolving its
// devices) + ListDevices, and device telemetry can arrive every few seconds,
// so renders are coalesced: the first change after a quiet spell renders
// after overviewDebounce, and no tab renders more often than overviewMinGap.
// Both are vars so tests can shorten them.
var (
	overviewDebounce = time.Second
	overviewMinGap   = 5 * time.Second
)

// handleOverviewEvents keeps the overview live over SSE. Every house or
// thermostat update schedules a (debounced) full re-render of the body; on
// top of that, motion starting in an exterior room opens the camera popup,
// and the exterior-activity flag is pushed so the page can auto-close it.
func (s *Server) handleOverviewEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.httpError(w, r, fmt.Errorf("streaming unsupported"))
		return
	}
	ctx := r.Context()
	buildingID := r.PathValue("id")

	snap, err := s.loadSnapshot(ctx, buildingID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	// What the PINNED box on this page shows, so a pin change made elsewhere,
	// or a pinned device reappearing, can be pushed as the whole box.
	lastPins := snap.Pinned
	// unresolved: pins a reload already failed to show, so their updates
	// don't each trigger another reload.
	shown, unresolved := pinnedShown(buildPinned(snap)), map[string]bool{}

	// exterior maps exterior room ID -> last seen occupied.
	exterior := snap.exteriorRooms()
	active := anyTrue(exterior)

	roomUpdates, unsubRooms := s.roomHub(buildingID).Subscribe()
	defer unsubRooms()
	devUpdates, unsubDevs := s.devHub.Subscribe()
	defer unsubDevs()

	// A nil channel (no weather server configured) never fires.
	var weatherUpdates <-chan *weatherv1.WeatherReading
	if s.weather != nil {
		var unsubWeather func()
		weatherUpdates, unsubWeather = s.weather.hub.Subscribe()
		defer unsubWeather()
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()

	var (
		refresh    <-chan time.Time // nil until a re-render is pending
		lastRender time.Time
	)
	schedule := func() {
		if refresh == nil {
			refresh = time.After(max(overviewDebounce, overviewMinGap-time.Since(lastRender)))
		}
	}

	// syncPinned pushes the whole PINNED box, current as of now. False only on
	// a write error that should end the stream.
	syncPinned := func() bool {
		cur, err := s.loadSnapshot(ctx, buildingID)
		if err != nil {
			s.logger.Warn("overview: unable to refresh pinned devices", zap.String("building_id", buildingID), zap.Error(err))
			return true
		}
		pv := buildPinned(cur)
		pv.OOB = true
		lastPins, shown = cur.Pinned, pinnedShown(pv)
		unresolved = map[string]bool{}
		for _, id := range lastPins {
			if !shown[id] {
				unresolved[id] = true
			}
		}
		if !s.writeFragments(w, "pinned_box", pv) {
			return false
		}
		flusher.Flush()
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
			// Pins changed by another tab or phone show up here, within a heartbeat.
			if !slices.Equal(s.pins.IDs(), lastPins) && !syncPinned() {
				return
			}

		case hu := <-roomUpdates:
			schedule()
			ru := hu.GetRoom()
			if ru == nil {
				continue
			}
			prev, isExterior := exterior[ru.GetRoomId()]
			if !isExterior {
				continue
			}
			now := ru.GetProperties().GetOccupied()
			exterior[ru.GetRoomId()] = now
			if now && !prev {
				if !s.writeFragments(w, "popup_open_oob", struct{ RoomID string }{ru.GetRoomId()}) {
					return
				}
			}
			if a := anyTrue(exterior); a != active {
				active = a
				if !s.writeFragments(w, "exterior_state_oob", struct{ Active bool }{active}) {
					return
				}
			}
			flusher.Flush()

		case u := <-devUpdates:
			// Thermostats, media, lights, UPSes, batteries and reachability
			// all feed the overview; the debounce absorbs chatty telemetry.
			d := u.GetDeviceUpdate().GetDevice()
			if d == nil {
				continue
			}
			schedule()
			// A pinned device's tile is live too: pushed by itself (the
			// PINNED box isn't part of the debounced re-render), so a
			// toggle made elsewhere shows up at once. An open bottom sheet
			// is not pushed to: its own commands answer with the new row.
			if u.GetAction() != api2.Update_REMOVED && s.pins.Has(d.GetId()) {
				// No row on this page to update (it was hidden at load, or was
				// pinned since): redraw the whole box instead.
				if (!shown[d.GetId()] && !unresolved[d.GetId()]) || !slices.Equal(s.pins.IDs(), lastPins) {
					if !syncPinned() {
						return
					}
					continue
				}
				if !s.writeFragments(w, "pin_tile_oob", s.viewOf(d)) {
					return
				}
				flusher.Flush()
			}

		case <-weatherUpdates:
			schedule()

		case <-refresh:
			refresh = nil
			lastRender = time.Now()
			cur, err := s.loadSnapshot(ctx, buildingID)
			if err != nil {
				s.logger.Warn("overview: unable to refresh", zap.String("building_id", buildingID), zap.Error(err))
				continue
			}
			if !s.writeFragments(w, "overview_oob", buildOverview(cur)) {
				return
			}
			flusher.Flush()
		}
	}
}

func anyTrue(m map[string]bool) bool {
	for _, v := range m {
		if v {
			return true
		}
	}
	return false
}

// lightsOn counts the lights that are on among a room's devices.
func lightsOn(devices []*apiDevice.Device) int {
	n := 0
	for _, d := range devices {
		if d.GetLight() != nil && d.GetLight().GetOnOff().GetState().GetIsOn() {
			n++
		}
	}
	return n
}
