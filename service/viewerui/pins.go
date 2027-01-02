package main

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"go.uber.org/zap"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
)

// Pinned devices: a short, ordered list of devices shown as tiles in a PINNED
// box on the overview (a tap does the obvious thing, a long press opens the
// full controls in a bottom sheet), so the ones used every day don't need a
// trip through floor -> room. The list lives in a
// pinStore (pinstore.go), persisted in viewerui.yaml.

const pinSaveFailed = "Could not save that change - pins were left as they were."

// pinnedItem is one tile of the PINNED box.
type pinnedItem struct {
	Device deviceView
	// Room is the name of the room the device is linked to, so "Lamp" is not
	// ambiguous; "Unassigned" when it isn't linked to one.
	Room string
	// First and Last disable the up and down arrows at the ends.
	First, Last bool
}

// pinnedView is the PINNED box.
type pinnedView struct {
	BuildingID string
	Items      []pinnedItem
	// Error is shown in the box when the last change couldn't be saved.
	Error string
	// OOB renders the box as an out-of-band swap, for a live push.
	OOB bool
}

// buildPinned resolves snap.Pinned against the live devices, in pin order. A
// pinned ID with no matching device (its bridge is down, or it was deleted)
// is skipped, not forgotten: it comes back if the device does. Pure, like
// buildOverview.
func buildPinned(snap houseSnapshot) pinnedView {
	pv := pinnedView{BuildingID: snap.Building.GetId()}

	room := map[string]string{}
	for _, rooms := range snap.Rooms {
		for _, r := range rooms {
			for _, d := range r.GetDevices() {
				room[d.GetId()] = r.GetConfig().GetName()
			}
		}
	}
	byID := map[string]deviceView{}
	for _, d := range snap.allDevices() {
		byID[d.GetId()] = deviceToView(d)
	}

	for _, id := range snap.Pinned {
		dv, ok := byID[id]
		if !ok {
			continue
		}
		dv.Pinned = true
		name := room[id]
		if name == "" {
			name = "Unassigned"
		}
		pv.Items = append(pv.Items, pinnedItem{Device: dv, Room: name})
	}
	if n := len(pv.Items); n > 0 {
		pv.Items[0].First = true
		pv.Items[n-1].Last = true
	}
	return pv
}

// viewOf is deviceToView plus whether the device is pinned: every place that
// renders a device's row goes through it so the star is right.
func (s *Server) viewOf(d *apiDevice.Device) deviceView {
	dv := deviceToView(d)
	dv.Pinned = s.pins.Has(dv.ID)
	return dv
}

// markPinned sets the star on a room's device rows.
func (s *Server) markPinned(rv *roomDetailView) {
	for i := range rv.Devices {
		rv.Devices[i].Pinned = s.pins.Has(rv.Devices[i].ID)
	}
}

// overviewBuilding returns the building whose overview page made this htmx
// request, read from the HX-Current-URL htmx sends with every request. It
// only chooses which fragment to answer with (the whole PINNED box rather
// than one row); it grants nothing, so a forged value at worst gets a
// different fragment back.
func overviewBuilding(r *http.Request) (string, bool) {
	u, err := url.Parse(r.Header.Get("HX-Current-URL"))
	if err != nil {
		return "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == "buildings" && parts[1] != "" && parts[2] == "overview" {
		return parts[1], true
	}
	return "", false
}

// pinnedBoxResponse renders the PINNED box as the answer to a request from
// the overview. errMsg, if set, is shown in the box.
func (s *Server) pinnedBoxResponse(w http.ResponseWriter, r *http.Request, buildingID, errMsg string) {
	snap, err := s.loadSnapshot(r.Context(), buildingID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	pv := buildPinned(snap)
	pv.Error = errMsg
	// The star that was clicked targets its own row; the box is what changed.
	w.Header().Set("HX-Retarget", "#pinned")
	w.Header().Set("HX-Reswap", "outerHTML")
	// The sheet (if this came from its star) describes a pin that may be gone.
	w.Header().Set("HX-Trigger", "closeSheet")
	s.renderFragment(w, "pinned_box", pv)
}

// handlePin pins or unpins a device: form field "pinned" (true|false). From
// a room's device list it answers with the device's row (the star flips);
// from the overview it answers with the whole PINNED box, since unpinning
// removes a row.
func (s *Server) handlePin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	want := r.PostForm.Get("pinned")
	if want != "true" && want != "false" {
		http.Error(w, "expected pinned=true|false", http.StatusBadRequest)
		return
	}
	buildingID, fromOverview := overviewBuilding(r)

	// Unpinning from the overview needs no device: one that has vanished must
	// still be removable.
	var dv deviceView
	if want == "true" || !fromOverview {
		d, err := s.bridge.GetDevice(r.Context(), &api2.GetDeviceRequest{Id: id})
		if err != nil {
			s.httpError(w, r, err)
			return
		}
		dv = deviceToView(d)
		if want == "true" && !dv.CanPin {
			http.Error(w, "this device has nothing to control, so it can't be pinned", http.StatusBadRequest)
			return
		}
	}

	var saveErr error
	if want == "true" {
		saveErr = s.pins.Pin(id)
	} else {
		saveErr = s.pins.Unpin(id)
	}
	errMsg := ""
	if saveErr != nil {
		s.logger.Error("unable to save pinned devices", zap.String("device_id", id), zap.Error(saveErr))
		errMsg = pinSaveFailed
	}

	if fromOverview {
		s.pinnedBoxResponse(w, r, buildingID, errMsg)
		return
	}
	dv.Pinned = s.pins.Has(id)
	dv.Error = errMsg
	s.renderFragment(w, "device_row", dv)
}

// handlePinMove moves a pinned device one place up or down (form field
// "dir"), answering with the whole PINNED box: a move changes two rows.
func (s *Server) handlePinMove(w http.ResponseWriter, r *http.Request) {
	buildingID, id := r.PathValue("id"), r.PathValue("device_id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	dir := r.PostForm.Get("dir")
	if dir != "up" && dir != "down" {
		http.Error(w, "expected dir=up|down", http.StatusBadRequest)
		return
	}
	snap, err := s.loadSnapshot(r.Context(), buildingID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	known := map[string]bool{}
	for _, d := range snap.allDevices() {
		known[d.GetId()] = true
	}

	errMsg := ""
	switch err := s.pins.Move(id, dir == "up", func(id string) bool { return known[id] }); {
	case errors.Is(err, errNotPinned):
		// Unpinned elsewhere since this page drew it: htmx won't swap a 4xx,
		// so answer with the current box and let the stale page catch up.
	case err != nil:
		s.logger.Error("unable to save pinned devices", zap.String("device_id", id), zap.Error(err))
		errMsg = pinSaveFailed
	}
	snap.Pinned = s.pins.IDs()
	pv := buildPinned(snap)
	pv.Error = errMsg
	s.renderFragment(w, "pinned_box", pv)
}

// pinnedShown is the set of device IDs the box has a row for.
func pinnedShown(pv pinnedView) map[string]bool {
	out := map[string]bool{}
	for _, it := range pv.Items {
		out[it.Device.ID] = true
	}
	return out
}

// sheetView is a pinned device's bottom sheet.
type sheetView struct {
	Device     deviceView
	BuildingID string
	Room       string
	// Pinned is false when the device was unpinned since the tile was drawn;
	// the sheet still works but has no position controls.
	Pinned      bool
	First, Last bool
}

// handleSheet answers a tile's long press or its ⋯ button with the device's
// controls. Like the pin routes it learns the building from the overview page
// that asked (HX-Current-URL), which only chooses what to show.
func (s *Server) handleSheet(w http.ResponseWriter, r *http.Request) {
	buildingID, ok := overviewBuilding(r)
	if !ok {
		http.Error(w, "controls open from the overview", http.StatusBadRequest)
		return
	}
	d, err := s.bridge.GetDevice(r.Context(), &api2.GetDeviceRequest{Id: r.PathValue("id")})
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	snap, err := s.loadSnapshot(r.Context(), buildingID)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	sv := sheetView{Device: s.viewOf(d), BuildingID: buildingID}
	for _, it := range buildPinned(snap).Items {
		if it.Device.ID == d.GetId() {
			sv.Pinned, sv.Room, sv.First, sv.Last = true, it.Room, it.First, it.Last
		}
	}
	s.renderFragment(w, "pin_sheet", sv)
}
