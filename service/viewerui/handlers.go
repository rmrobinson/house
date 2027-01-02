package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.uber.org/zap"

	api2 "github.com/rmrobinson/house/api"
	"github.com/rmrobinson/house/api/command"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
	"github.com/rmrobinson/house/service/lib/houseview"
)

// handleRoot sends you straight to your building's overview when there's only
// one (the common case), else lists them.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	buildings, err := houseview.ListBuildings(r.Context(), s.house)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	if len(buildings) == 1 {
		http.Redirect(w, r, "/buildings/"+buildings[0].GetId()+"/overview", http.StatusSeeOther)
		return
	}
	type row struct{ ID, Name string }
	var rows []row
	for _, b := range buildings {
		rows = append(rows, row{ID: b.GetId(), Name: b.GetConfig().GetName()})
	}
	s.renderPage(w, "buildings", rows)
}

// loadFloorPanel builds the floor list plus the rooms of floorID (the first
// floor when floorID is empty or unknown).
func (s *Server) loadFloorPanel(r *http.Request, buildingID, floorID string) (floorPanelView, error) {
	ctx := r.Context()
	floors, err := houseview.ListFloors(ctx, s.house, buildingID)
	if err != nil {
		return floorPanelView{}, err
	}
	sortFloors(floors)

	panel := floorPanelView{BuildingID: buildingID}
	if len(floors) == 0 {
		return panel, nil
	}
	active := floors[0]
	for _, f := range floors {
		if f.GetId() == floorID {
			active = f
		}
	}
	panel.FloorID = active.GetId()
	panel.FloorName = active.GetName()
	for _, f := range floors {
		panel.Floors = append(panel.Floors, floorView{ID: f.GetId(), Name: f.GetName(), Active: f.GetId() == active.GetId()})
	}

	rooms, err := houseview.ListRoomsByFloor(ctx, s.house, active.GetId())
	if err != nil {
		return floorPanelView{}, err
	}
	sortRooms(rooms)
	for _, room := range rooms {
		panel.Rooms = append(panel.Rooms, roomRowView{
			ID:         room.GetId(),
			Name:       room.GetConfig().GetName(),
			Occ:        occupancy(room.GetProperties()),
			Properties: houseview.PropertiesToView(room.GetProperties()),
			NowPlaying: roomNowPlaying(room.GetDevices()),
		})
	}
	return panel, nil
}

func (s *Server) handleBuilding(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	building, err := s.house.GetBuilding(r.Context(), &api2.GetBuildingRequest{Id: id})
	if err != nil {
		s.httpError(w, r, err)
		return
	}

	data := buildingPageData{ID: id, Name: building.GetConfig().GetName(), Trends: s.metrics != nil}
	floorID := r.URL.Query().Get("floor")

	// ?room= lets a room be linked to directly (no htmx swap to have
	// populated the detail pane), opening on that room's floor.
	if roomID := r.URL.Query().Get("room"); roomID != "" {
		room, err := s.house.GetRoom(r.Context(), &api2.GetRoomRequest{Id: roomID})
		if err != nil {
			s.httpError(w, r, err)
			return
		}
		if room.GetBuildingId() != id {
			http.NotFound(w, r)
			return
		}
		floorID = room.GetFloorId()
		rv := roomToDetail(room, s.metrics != nil)
		s.markPinned(&rv)
		data.Room = &rv
	}

	data.Panel, err = s.loadFloorPanel(r, id, floorID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	selected := ""
	if data.Room != nil {
		selected = data.Room.ID
	}
	if data.Room, err = s.selectRoom(r, &data.Panel, selected); err != nil {
		s.httpError(w, r, err)
		return
	}
	s.renderPage(w, "building", data)
}

func (s *Server) handleFloor(w http.ResponseWriter, r *http.Request) {
	panel, err := s.loadFloorPanel(r, r.PathValue("id"), r.PathValue("floor_id"))
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	room, err := s.selectRoom(r, &panel, "")
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	s.renderFragment(w, "floor_panel_select", struct {
		Panel floorPanelView
		Room  *roomDetailView
	}{panel, room})
}

// selectRoom marks roomID active in panel and loads its detail. Returns nil
// with no error when roomID is empty: only the floor is selected, and the
// detail pane shows the floor summary instead.
func (s *Server) selectRoom(r *http.Request, panel *floorPanelView, roomID string) (*roomDetailView, error) {
	if roomID == "" {
		return nil, nil
	}
	for i := range panel.Rooms {
		panel.Rooms[i].Active = panel.Rooms[i].ID == roomID
	}
	room, err := s.house.GetRoom(r.Context(), &api2.GetRoomRequest{Id: roomID})
	if err != nil {
		return nil, err
	}
	rv := roomToDetail(room, s.metrics != nil)
	s.markPinned(&rv)
	return &rv, nil
}

func (s *Server) handleRoom(w http.ResponseWriter, r *http.Request) {
	room, err := s.house.GetRoom(r.Context(), &api2.GetRoomRequest{Id: r.PathValue("id")})
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	// A direct browser navigation (not an htmx swap) gets the full page.
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/buildings/"+room.GetBuildingId()+"?room="+url.QueryEscape(room.GetId()), http.StatusSeeOther)
		return
	}
	rv := roomToDetail(room, s.metrics != nil)
	s.markPinned(&rv)
	s.renderFragment(w, "room_detail", rv)
}

// handleCamera swaps the detail pane for a <video> that negotiates WHEP
// against the camera's media_stream url (see templates/partials/camera.html).
func (s *Server) handleCamera(w http.ResponseWriter, r *http.Request) {
	roomID, deviceID := r.PathValue("id"), r.PathValue("device_id")

	// Only serve a stream for a camera actually linked to this room.
	d, err := s.linkedCamera(r.Context(), roomID, deviceID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	if d == nil {
		http.NotFound(w, r)
		return
	}

	cv := cameraView{RoomID: roomID, Name: houseview.DisplayName(d), ICEServers: s.iceServersJSON}
	cv.URL, cv.Message = whepURL(d.GetCamera().GetMediaStream())
	if cv.URL != "" {
		cv.URL = whepProxyPath(roomID, deviceID)
	}
	s.renderFragment(w, "camera", cv)
}

// whepProxyPath is the same-origin URL the browser POSTs its WHEP offer to.
// The camera's own WHEP url is typically plain http on the LAN, which a page
// served over https may not fetch (mixed content), so viewerui relays it.
func whepProxyPath(roomID, deviceID string) string {
	return "/rooms/" + url.PathEscape(roomID) + "/camera/" + url.PathEscape(deviceID) + "/whep"
}

// linkedCamera returns the camera device iff it is linked to the room; nil,
// nil when it isn't (or isn't a camera).
func (s *Server) linkedCamera(ctx context.Context, roomID, deviceID string) (*apiDevice.Device, error) {
	room, err := s.house.GetRoom(ctx, &api2.GetRoomRequest{Id: roomID})
	if err != nil {
		return nil, err
	}
	linked := false
	for _, rd := range room.GetDevices() {
		linked = linked || rd.GetId() == deviceID
	}
	d, err := s.bridge.GetDevice(ctx, &api2.GetDeviceRequest{Id: deviceID})
	if err != nil {
		return nil, err
	}
	if !linked || d.GetCamera() == nil {
		return nil, nil
	}
	return d, nil
}

// whepClient never follows redirects: the relay only talks to the endpoint
// the camera reported, not wherever that endpoint points next.
var whepClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// handleWHEP relays a browser's WHEP SDP offer to the camera's WHEP endpoint
// and returns the SDP answer. Only the endpoint the camera itself reports is
// ever contacted, never a caller-supplied url. Media flows peer-to-peer, not
// through here.
func (s *Server) handleWHEP(w http.ResponseWriter, r *http.Request) {
	d, err := s.linkedCamera(r.Context(), r.PathValue("id"), r.PathValue("device_id"))
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	if d == nil {
		http.NotFound(w, r)
		return
	}
	target, _ := whepURL(d.GetCamera().GetMediaStream())
	if target == "" {
		http.NotFound(w, r)
		return
	}
	offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		http.Error(w, "invalid offer", http.StatusBadRequest)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(offer))
	if err != nil {
		http.Error(w, "bad camera url", http.StatusBadGateway)
		return
	}
	req.Header.Set("Content-Type", "application/sdp")
	resp, err := whepClient.Do(req)
	if err != nil {
		s.logger.Warn("whep relay failed", zap.String("device", d.GetId()), zap.Error(err))
		http.Error(w, "camera unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// Only a successful answer is relayed; anything else (errors, redirects,
	// HTML error pages) becomes a generic 502 so upstream text never reaches
	// the browser mislabelled as SDP.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.logger.Warn("whep relay: camera rejected offer", zap.String("device", d.GetId()), zap.Int("status", resp.StatusCode))
		http.Error(w, "camera rejected the stream request", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/sdp")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 64<<10))
}

// handleDeviceCommand applies one control to a device and swaps in its
// updated row: form field "on" (true|false) sends OnOff, "brightness"
// (0-100) sends BrightnessAbsolute, "playback" (play|pause) sends Playback,
// "skip" (forward|backward) sends SkipForward/SkipBackward, "volume" (0-N)
// sends VolumeAbsolute, "colour" (#rrggbb) or "colour_temp" (kelvin) sends Colour in whichever form the light takes, "mode" (a Mode value, e.g. a standing desk preset)
// sends Mode, "door" (open|close|trigger) sends OpenClose - open and trigger
// also need the "pin" field to match viewerui.door_pin_hash.
func (s *Server) handleDeviceCommand(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	cmd := &command.Command{DeviceId: id, Origin: "viewerui"}
	switch {
	case r.PostForm.Has("brightness"):
		level, err := strconv.Atoi(r.PostForm.Get("brightness"))
		if err != nil || level < 0 || level > 100 {
			http.Error(w, "brightness must be an integer from 0 to 100", http.StatusBadRequest)
			return
		}
		cmd.Details = &command.Command_BrightnessAbsolute{BrightnessAbsolute: &command.BrightnessAbsolute{BrightnessPercent: int32(level)}}
	case r.PostForm.Has("colour"), r.PostForm.Has("colour_temp"):
		c, err := s.colourCommand(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cmd.Details = &command.Command_Colour{Colour: c}
	case r.PostForm.Get("on") == "true", r.PostForm.Get("on") == "false":
		cmd.Details = &command.Command_OnOff{OnOff: &command.OnOff{On: r.PostForm.Get("on") == "true"}}
	case r.PostForm.Get("playback") == "play":
		cmd.Details = &command.Command_Playback{Playback: &command.Playback{Action: command.Playback_ACTION_PLAY}}
	case r.PostForm.Get("playback") == "pause":
		cmd.Details = &command.Command_Playback{Playback: &command.Playback{Action: command.Playback_ACTION_PAUSE}}
	case r.PostForm.Get("skip") == "forward":
		cmd.Details = &command.Command_SkipForward{SkipForward: &command.SkipForward{}}
	case r.PostForm.Get("skip") == "backward":
		cmd.Details = &command.Command_SkipBackward{SkipBackward: &command.SkipBackward{}}
	case r.PostForm.Get("door") == "open", r.PostForm.Get("door") == "trigger":
		// OPEN can let someone in and TRIGGER may do the same (it presses the button whatever
		// the door is doing), so both need the PIN. CLOSE doesn't: it is never the risk, and is
		// the one wanted in a hurry.
		action := command.OpenClose_ACTION_OPEN
		if r.PostForm.Get("door") == "trigger" {
			action = command.OpenClose_ACTION_TRIGGER
		}
		if err := s.doorPIN.check(r.PostForm.Get("pin")); err != nil {
			s.logger.Warn("door command refused", zap.String("device_id", id), zap.String("action", action.String()), zap.Error(err))
			s.renderDeviceRow(w, r, id, err)
			return
		}
		s.logger.Info("door command authorised", zap.String("device_id", id), zap.String("action", action.String()))
		cmd.Details = &command.Command_OpenClose{OpenClose: &command.OpenClose{Action: action}}
	case r.PostForm.Get("door") == "close":
		cmd.Details = &command.Command_OpenClose{OpenClose: &command.OpenClose{Action: command.OpenClose_ACTION_CLOSE}}
	case r.PostForm.Get("mode") != "":
		cmd.Details = &command.Command_Mode{Mode: &command.Mode{Value: r.PostForm.Get("mode")}}
	case r.PostForm.Has("volume"):
		level, err := strconv.Atoi(r.PostForm.Get("volume"))
		if err != nil || level < 0 {
			http.Error(w, "volume must be a non-negative integer", http.StatusBadRequest)
			return
		}
		cmd.Details = &command.Command_VolumeAbsolute{VolumeAbsolute: &command.VolumeAbsolute{Level: int32(level)}}
	default:
		http.Error(w, `expected on=true|false, brightness=0-100, playback=play|pause, skip=forward|backward, volume=0-N, door=open|close|trigger, colour=#rrggbb, colour_temp=<kelvin>, or mode=<value>`, http.StatusBadRequest)
		return
	}

	d, err := s.bridge.ExecuteCommand(r.Context(), cmd)
	if err != nil {
		s.renderDeviceRow(w, r, id, err)
		return
	}
	s.renderDevice(w, r, s.viewOf(d))
}

// renderDeviceRow re-renders id's row from current state with err inline, so
// the controls reflect reality rather than the click. If even the current
// state can't be read there's no row to show: surface err itself instead.
func (s *Server) renderDeviceRow(w http.ResponseWriter, r *http.Request, id string, err error) {
	cur, getErr := s.bridge.GetDevice(r.Context(), &api2.GetDeviceRequest{Id: id})
	if getErr != nil {
		s.httpError(w, r, err)
		return
	}
	dv := s.viewOf(cur)
	dv.Error = houseview.Message(err)
	s.renderDevice(w, r, dv)
}

// renderDevice answers a command with the piece of page that asked: a pinned
// tile when the request says it came from one (its buttons post tile=1), the
// device's row otherwise. Only the shape of the answer depends on it.
func (s *Server) renderDevice(w http.ResponseWriter, r *http.Request, dv deviceView) {
	if r.PostForm.Get("tile") == "1" {
		s.renderFragment(w, "pin_tile", dv)
		return
	}
	s.renderFragment(w, "device_row", dv)
}

// colourCommand builds the Colour command for a "colour" (#rrggbb) or
// "colour_temp" (kelvin) form field. It asks the device which colour form it
// takes (RGB, or hue/saturation) and what temperature range it has, so the
// request is checked against the device, not trusted.
func (s *Server) colourCommand(r *http.Request) (*command.Colour, error) {
	d, err := s.bridge.GetDevice(r.Context(), &api2.GetDeviceRequest{Id: r.PathValue("id")})
	if err != nil {
		return nil, errors.New("unknown device")
	}
	attrs := lightColour(d).GetAttributes()
	if !attrs.GetCanControl() {
		return nil, errors.New("device has no colour control")
	}
	if r.PostForm.Has("colour_temp") {
		k, err := strconv.Atoi(r.PostForm.Get("colour_temp"))
		rng := attrs.GetColourTemperatureRange()
		if err != nil || rng == nil || k < int(rng.GetMinK()) || k > int(rng.GetMaxK()) {
			return nil, errors.New("colour_temp must be a whole number of kelvin within the device's range")
		}
		return &command.Colour{Value: &command.Colour_ColourTemperatureK{ColourTemperatureK: int32(k)}}, nil
	}
	red, green, blue, ok := parseHexColour(r.PostForm.Get("colour"))
	if !ok {
		return nil, errors.New("colour must be #rrggbb")
	}
	switch attrs.GetMode() {
	case apiTrait.Colour_Attributes_MODE_RGB:
		return &command.Colour{Value: &command.Colour_Rgb{Rgb: &command.Colour_RGB{Red: int32(red), Green: int32(green), Blue: int32(blue)}}}, nil
	case apiTrait.Colour_Attributes_MODE_HSB:
		h, sat, v := rgbToHSB(red, green, blue)
		return &command.Colour{Value: &command.Colour_Hsb{Hsb: &command.Colour_HSB{Hue: int32(h), Saturation: int32(sat), Brightness: int32(v)}}}, nil
	}
	return nil, errors.New("device takes a colour temperature, not a colour")
}
