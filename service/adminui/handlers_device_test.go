package main

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap/zaptest"

	apiDevice "github.com/rmrobinson/house/api/device"
	"github.com/rmrobinson/house/service/lib/houseview"
)

func TestDevicesFilterFromRequest(t *testing.T) {
	// A plain page load reads its own query string.
	r := httptest.NewRequest("GET", "/devices?unlinked=1&connected=1&hide_network=1", nil)
	assert.Equal(t, devicesFilter{Unlinked: true, Connected: true, HideNetwork: true}, devicesFilterFromRequest(r))

	// A link/move POST has no query string of its own - the filter the page
	// was showing comes from htmx's HX-Current-URL instead, so it survives.
	r = httptest.NewRequest("POST", "/devices/d1/link", nil)
	r.Header.Set("HX-Request", "true")
	r.Header.Set("HX-Current-URL", "http://adminui.local/devices?unlinked=1")
	assert.Equal(t, devicesFilter{Unlinked: true}, devicesFilterFromRequest(r))
}

func TestDevicesFilterToggles(t *testing.T) {
	var f devicesFilter
	assert.Equal(t, "/devices", f.URL())
	assert.Equal(t, "/devices?unlinked=1", f.ToggleUnlinked())
	assert.Equal(t, "/devices?connected=1", f.ToggleConnected())
	assert.Equal(t, "/devices?hide_network=1", f.ToggleHideNetwork())

	f = devicesFilter{Unlinked: true, Connected: true, HideNetwork: true}
	assert.Equal(t, "/devices?connected=1&hide_network=1&unlinked=1", f.URL())
	assert.Equal(t, "/devices?connected=1&hide_network=1", f.ToggleUnlinked())
	assert.Equal(t, "/devices?hide_network=1&unlinked=1", f.ToggleConnected())
	assert.Equal(t, "/devices?connected=1&unlinked=1", f.ToggleHideNetwork())
}

func TestSortDevices(t *testing.T) {
	named := func(id, name, manufacturer string) *apiDevice.Device {
		return &apiDevice.Device{Id: id, Manufacturer: manufacturer, Config: &apiDevice.Device_Config{Name: name}}
	}
	devices := []*apiDevice.Device{
		named("4", "lamp", "Zeta"),
		named("3", "Lamp", "Acme"),
		named("2", "", ""), // no name - sorts by its ID, "2"
		named("1", "Kettle", ""),
		named("0", "lamp", "Acme"),
	}

	var ids []string
	for _, d := range houseview.SortDevices(devices) {
		ids = append(ids, d.GetId())
	}
	assert.Equal(t, []string{"2", "1", "0", "3", "4"}, ids)
}

func TestDevicesPageAndPickersRender(t *testing.T) {
	s := &Server{logger: zaptest.NewLogger(t)}

	rec := httptest.NewRecorder()
	s.renderPage(rec, "devices", devicesPageData{
		Filter:  devicesFilter{Connected: true},
		Devices: []deviceView{{ID: "d1", Name: "Lamp", Manufacturer: "Acme", Model: "L-100", Online: true}},
	})
	body := rec.Body.String()
	assert.Contains(t, body, "Acme")
	assert.Contains(t, body, "L-100")
	assert.Contains(t, body, `href="/devices?connected=1&amp;unlinked=1" class="filter-chip"`)
	assert.Contains(t, body, `href="/devices" class="filter-chip filter-chip-on"`)
	assert.Contains(t, body, `href="/devices?connected=1&amp;hide_network=1" class="filter-chip">Network Devices</a>`)

	rec = httptest.NewRecorder()
	s.renderFragment(rec, "room_picker", roomPickerData{DeviceID: "d1", DeviceName: "Lamp", Rooms: []roomOption{{ID: "r1", Label: "Home · Main · Kitchen"}}})
	assert.Contains(t, rec.Body.String(), `<dialog class="picker-dialog">`)
	assert.Contains(t, rec.Body.String(), "Link / move Lamp")

	rec = httptest.NewRecorder()
	s.renderFragment(rec, "device_picker", devicePickerData{TargetRoomID: "r1", Devices: []devicePickerEntry{{ID: "d1", Name: "Lamp", Manufacturer: "Acme"}}})
	assert.Contains(t, rec.Body.String(), `<dialog class="picker-dialog">`)
	assert.Contains(t, rec.Body.String(), "Acme")
}

func TestDevicesPageGoogleHomeToggleRenders(t *testing.T) {
	s := &Server{logger: zaptest.NewLogger(t)}

	rec := httptest.NewRecorder()
	s.renderPage(rec, "devices", devicesPageData{
		Devices: []deviceView{
			{ID: "d1", Name: "Lamp", Version: "v1", GoogleHomeVisible: false},
			{ID: "d2", Name: "Fridge", Version: "v2", GoogleHomeVisible: true},
		},
	})
	body := rec.Body.String()

	assert.Contains(t, body, `hx-post="/devices/d1/google-home"`)
	assert.Contains(t, body, `<input type="hidden" name="version" value="v1">`)
	assert.Contains(t, body, "Show in Google Home")

	assert.Contains(t, body, `hx-post="/devices/d2/google-home"`)
	assert.Contains(t, body, `<input type="hidden" name="version" value="v2">`)
	assert.Contains(t, body, "Hide from Google Home")
}

func TestDeviceRenameFormTarget(t *testing.T) {
	s := &Server{logger: zaptest.NewLogger(t)}

	// Opened from /devices (no RoomID) - posts back to the devices rename
	// endpoint.
	rec := httptest.NewRecorder()
	s.renderFragment(rec, "device_rename", deviceRenameData{DeviceID: "d1", CurrentName: "Lamp"})
	assert.Contains(t, rec.Body.String(), `hx-post="/devices/d1/rename"`)

	// Opened from a room's device list - posts back to that room's rename
	// endpoint instead.
	rec = httptest.NewRecorder()
	s.renderFragment(rec, "device_rename", deviceRenameData{DeviceID: "d1", CurrentName: "Lamp", RoomID: "r1"})
	assert.Contains(t, rec.Body.String(), `hx-post="/rooms/r1/devices/d1/rename"`)
}

func TestDevicesPageDoorbellToggleReplacesGoogleHomeToggleForButtonsDevices(t *testing.T) {
	s := &Server{logger: zaptest.NewLogger(t)}

	rec := httptest.NewRecorder()
	s.renderPage(rec, "devices", devicesPageData{
		Devices: []deviceView{
			{ID: "lamp", Name: "Lamp", Version: "v1", GoogleHomeVisible: false},
			{ID: "button1", Name: "Porch Button", Version: "v2", HasButtons: true, GoogleHomeDoorbell: false},
			{ID: "button2", Name: "Other Button", Version: "v3", HasButtons: true, GoogleHomeDoorbell: true},
		},
	})
	body := rec.Body.String()

	// A plain device still gets the generic visibility toggle, not the doorbell one.
	assert.Contains(t, body, `hx-post="/devices/lamp/google-home"`)
	assert.NotContains(t, body, `hx-post="/devices/lamp/doorbell"`)

	// A Buttons-capable device gets the doorbell toggle instead of the generic one.
	assert.Contains(t, body, `hx-post="/devices/button1/doorbell"`)
	assert.NotContains(t, body, `hx-post="/devices/button1/google-home"`)
	assert.Contains(t, body, "Mark as Google Home doorbell")

	assert.Contains(t, body, `hx-post="/devices/button2/doorbell"`)
	assert.Contains(t, body, "Unmark as Google Home doorbell")
}

func TestDevicesPagePresenceToggleOnlyOnConnectedDevices(t *testing.T) {
	s := &Server{logger: zaptest.NewLogger(t)}

	rec := httptest.NewRecorder()
	s.renderPage(rec, "devices", devicesPageData{
		Devices: []deviceView{
			{ID: "lamp", Name: "Lamp", Version: "v1"},
			{ID: "phone1", Name: "Pixel", Version: "v2", Connected: true},
			{ID: "phone2", Name: "Pixel 2", Version: "v3", Connected: true, PresenceTracked: true},
		},
	})
	body := rec.Body.String()

	assert.NotContains(t, body, `hx-post="/devices/lamp/presence"`)
	assert.Contains(t, body, `hx-post="/devices/phone1/presence"`)
	assert.Contains(t, body, "Track presence")
	assert.Contains(t, body, `hx-post="/devices/phone2/presence"`)
	assert.Contains(t, body, "Stop tracking presence")
}
