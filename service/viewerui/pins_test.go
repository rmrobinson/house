package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
)

const fromOverview = "http://house.example/buildings/b1/overview"

// postFrom is post, htmx-style, as if made from the page at currentURL.
func postFrom(s *Server, path, body, currentURL string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("HX-Request", "true")
	if currentURL != "" {
		r.Header.Set("HX-Current-URL", currentURL)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, r)
	return rec
}

// getFrom is get, htmx-style, as if made from the page at currentURL.
func getFrom(s *Server, path, currentURL string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("HX-Request", "true")
	r.Header.Set("HX-Current-URL", currentURL)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, r)
	return rec
}

// twoPinnable puts a lamp (room Bath) and a speaker (no room) on the house.
func twoPinnable(house *fakeHouse, bridge *fakeBridge) (*apiDevice.Device, *apiDevice.Device) {
	l, sp := lamp(false), speaker("Den", false, true, true)
	house.setExtraDevice(l)
	bridge.listed = []*apiDevice.Device{l, sp}
	bridge.devices = map[string]*apiDevice.Device{l.GetId(): l, sp.GetId(): sp}
	return l, sp
}

func TestBuildPinnedFollowsPinOrderAndSkipsUnknownDevices(t *testing.T) {
	l, sp := lamp(false), speaker("Den", false, true, true)
	snap := houseSnapshot{
		Building: &api2.Building{Id: "b1"},
		Floors:   []*api2.Floor{{Id: "f1"}},
		Rooms: map[string][]*api2.Room{"f1": {
			{Id: "r1", Config: &api2.Room_Config{Name: "Bath"}, Devices: []*apiDevice.Device{l}},
		}},
		Devices: []*apiDevice.Device{l, sp},
		Pinned:  []string{"speaker-Den", "gone", "lamp"},
	}
	pv := buildPinned(snap)

	require.Len(t, pv.Items, 2, "a pin with no device is skipped")
	assert.Equal(t, "speaker-Den", pv.Items[0].Device.ID)
	assert.Equal(t, "Unassigned", pv.Items[0].Room, "not linked to a room")
	assert.True(t, pv.Items[0].First)
	assert.False(t, pv.Items[0].Last)
	assert.Equal(t, "lamp", pv.Items[1].Device.ID)
	assert.Equal(t, "Bath", pv.Items[1].Room)
	assert.True(t, pv.Items[1].Last)
	assert.True(t, pv.Items[1].Device.Pinned)
	assert.Equal(t, "b1", pv.BuildingID)
}

func TestBuildPinnedNoPins(t *testing.T) {
	pv := buildPinned(houseSnapshot{Building: &api2.Building{Id: "b1"}})
	assert.Empty(t, pv.Items)
}

func TestOverviewHasAnEmptyPinnedBox(t *testing.T) {
	s, _, _ := startTestServer(t)
	body := get(s, "/buildings/b1/overview").Body.String()
	assert.Contains(t, body, `id="pinned"`)
	assert.Contains(t, body, "Nothing pinned")
	assert.Less(t, strings.Index(body, `id="overview"`), strings.Index(body, `id="pinned"`), "the headline comes first, then PINNED")
	assert.Less(t, strings.Index(body, `id="pinned"`), strings.Index(body, `id="overview-rest"`))
}

func TestOverviewShowsPinnedDevicesAsTilesInPinOrder(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("speaker-Den"))
	require.NoError(t, s.pins.Pin("lamp"))

	body := get(s, "/buildings/b1/overview").Body.String()

	assert.NotContains(t, body, "Nothing pinned")
	assert.Less(t, strings.Index(body, `id="tile-speaker-Den"`), strings.Index(body, `id="tile-lamp"`), "pin order")
	// A light's tap toggles it; the lamp's ⋯ opens its controls.
	assert.Contains(t, body, `hx-post="/devices/lamp/commands" hx-vals='{"on": "true", "tile": "1"}'`)
	assert.Contains(t, body, `hx-get="/devices/lamp/sheet"`)
	assert.Contains(t, body, `aria-label="Controls for Lamp"`)
	assert.Contains(t, body, `data-more="tile-more-lamp"`, "a long press finds the button that opens the sheet")
	// The slider, the room label and the arrows are in the sheet, not the tile.
	assert.NotContains(t, body, `class="dimmer"`)
	assert.NotContains(t, body, "pin-up-")
}

func TestTilesTapActionByDeviceKind(t *testing.T) {
	lampOn, sp := deviceToView(lamp(true)), deviceToView(speaker("Den", true, true, true))
	door := deviceToView(garageDoor(apiTrait.OpenClose_POSITION_CLOSED, true))

	assert.Equal(t, "toggle", lampOn.TilePrimary())
	assert.Equal(t, "On · 40%", lampOn.TileState())
	assert.Equal(t, "ptile on", lampOn.TileClass())
	assert.Equal(t, "playback", sp.TilePrimary())
	assert.Contains(t, sp.TileState(), "Playing")
	assert.NotContains(t, sp.TileState(), "▶", "a phone may draw it as an emoji")
	assert.Equal(t, "", door.TilePrimary(), "a door never opens with one tap")
	thermo := lampOn
	thermo.Kind = "Thermostat"
	assert.Equal(t, "", thermo.TilePrimary(), "a tap must not switch the furnace off")
	assert.Equal(t, "Closed", door.TileState())
	assert.Equal(t, "ptile", door.TileClass())
	assert.Equal(t, "ptile on", deviceToView(garageDoor(apiTrait.OpenClose_POSITION_OPEN, true)).TileClass())
	assert.Equal(t, "Off", deviceToView(lamp(false)).TileState())
}

func TestTileForADoorOpensTheSheetAndHasNoDirectCommand(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "pin_tile", deviceToView(garageDoor(apiTrait.OpenClose_POSITION_CLOSED, true))))
	html := sb.String()
	assert.Contains(t, html, `hx-get="/devices/garage1/sheet"`)
	assert.NotContains(t, html, "hx-post", "no tap on the tile can operate the door")
	assert.NotContains(t, html, `class="ptile-more"`, "the tile itself is the opener")
}

func TestSheetHasTheNormalControlsAndPositionButtons(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("speaker-Den"))
	require.NoError(t, s.pins.Pin("lamp"))

	rec := getFrom(s, "/devices/lamp/sheet", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, `id="sheet"`)
	assert.Contains(t, body, `role="dialog"`)
	assert.Contains(t, body, "data-close-popup")
	assert.Contains(t, body, `hx-post="/devices/lamp/commands"`, "the normal row, dimmer and all")
	assert.Contains(t, body, "Bath", "the room label")
	assert.Contains(t, body, `hx-post="/buildings/b1/pins/lamp/move"`)
	// Lamp is the last of two: only "later" is disabled.
	assert.Regexp(t, `aria-label="Move Lamp later"`, body)
	assert.Regexp(t, `<button class="action" disabled aria-label="Move Lamp later"`, body)
	assert.NotRegexp(t, `<button class="action" disabled aria-label="Move Lamp earlier"`, body)
}

func TestSheetNeedsTheOverviewAndToleratesAnUnpinnedDevice(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	assert.Equal(t, http.StatusBadRequest, get(s, "/devices/lamp/sheet").Code, "no overview page, no building")

	rec := getFrom(s, "/devices/lamp/sheet", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code, "not pinned any more: still works")
	assert.NotContains(t, rec.Body.String(), "/move")
}

func TestPinnedGarageSheetStillAsksForThePIN(t *testing.T) {
	s, _, bridge := startTestServer(t)
	door := garageDoor(apiTrait.OpenClose_POSITION_CLOSED, true)
	bridge.listed = []*apiDevice.Device{door}
	bridge.devices = map[string]*apiDevice.Device{door.GetId(): door}
	require.NoError(t, s.pins.Pin("garage1"))

	body := getFrom(s, "/devices/garage1/sheet", fromOverview).Body.String()
	assert.Contains(t, body, `type="password"`)
	assert.Contains(t, body, `name="door" value="open"`)
	assert.NotContains(t, body, `hx-vals='{"door": "open"}'`, "no PIN-less open button")
}

func TestCommandFromATileAnswersWithATile(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)

	rec := postFrom(s, "/devices/lamp/commands", "on=true&tile=1", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `id="tile-lamp"`)
	assert.NotContains(t, rec.Body.String(), "<tr", "a tile, not a table row")

	rec = postFrom(s, "/devices/lamp/commands", "on=true", fromOverview)
	assert.Contains(t, rec.Body.String(), `id="device-lamp"`, "anything else still gets the row")
}

func TestPinFromRoomPageFlipsTheStar(t *testing.T) {
	s, _, _ := startTestServer(t)

	page := get(s, "/buildings/b1?room=r1").Body.String()
	assert.Contains(t, page, `aria-label="Pin Lamp"`)
	assert.NotContains(t, page, `hx-post="/devices/cam1/pin"`, "cameras have nothing to pin")

	rec := postFrom(s, "/devices/lamp/pin", "pinned=true", "http://house.example/buildings/b1?room=r1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `aria-label="Unpin Lamp"`)
	assert.Contains(t, rec.Body.String(), `id="device-lamp"`, "answers with the row, not the box")
	assert.Empty(t, rec.Header().Get("HX-Retarget"))
	assert.Equal(t, []string{"lamp"}, s.pins.IDs())
	assert.Contains(t, get(s, "/buildings/b1?room=r1").Body.String(), `aria-label="Unpin Lamp"`, "the room page renders the pin")

	rec = postFrom(s, "/devices/lamp/pin", "pinned=false", "http://house.example/buildings/b1?room=r1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `aria-label="Pin Lamp"`)
	assert.Empty(t, s.pins.IDs())
}

func TestPinFromOverviewAnswersWithTheWholeBox(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)

	rec := postFrom(s, "/devices/lamp/pin", "pinned=true", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "#pinned", rec.Header().Get("HX-Retarget"))
	assert.Equal(t, "outerHTML", rec.Header().Get("HX-Reswap"))
	assert.Contains(t, rec.Body.String(), `id="pinned"`)
	assert.Contains(t, rec.Body.String(), `id="tile-lamp"`)

	rec = postFrom(s, "/devices/lamp/pin", "pinned=false", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "Nothing pinned")
	assert.NotContains(t, rec.Body.String(), `id="tile-lamp"`)
	assert.Empty(t, s.pins.IDs())
}

func TestUnpinFromOverviewWorksForADeviceThatHasVanished(t *testing.T) {
	s, _, bridge := startTestServer(t)
	bridge.getErr = errors.New("device gone")
	require.NoError(t, s.pins.Pin("ghost"))

	rec := postFrom(s, "/devices/ghost/pin", "pinned=false", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, s.pins.IDs())
}

func TestPinRejections(t *testing.T) {
	s, _, bridge := startTestServer(t)

	assert.Equal(t, http.StatusForbidden, post(s, "/devices/lamp/pin", "pinned=true", false).Code, "CSRF guard applies")
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/pin", "pinned=maybe", true).Code)
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/pin", "", true).Code)
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/cam1/pin", "pinned=true", true).Code, "a camera has nothing to control")

	bridge.getErr = errors.New("no such device")
	assert.GreaterOrEqual(t, post(s, "/devices/nope/pin", "pinned=true", true).Code, 400, "unknown devices can't be pinned")
	assert.Empty(t, s.pins.IDs(), "none of that pinned anything")
}

func TestPinReportsAFailureToSaveAndKeepsPinsAsTheyWere(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	s.pins = newPinStore(nil, func([]string) error { return errors.New("read-only file system") })

	rec := postFrom(s, "/devices/lamp/pin", "pinned=true", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), pinSaveFailed)
	assert.NotContains(t, rec.Body.String(), "read-only", "the raw error stays in the log")
	assert.Empty(t, s.pins.IDs())

	rec = postFrom(s, "/devices/lamp/pin", "pinned=true", "http://house.example/buildings/b1?room=r1")
	assert.Contains(t, rec.Body.String(), pinSaveFailed)
	assert.Contains(t, rec.Body.String(), `aria-label="Pin Lamp"`, "the star still says pin: nothing changed")
}

func TestPinMove(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))
	require.NoError(t, s.pins.Pin("speaker-Den"))

	rec := postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=up", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"speaker-Den", "lamp"}, s.pins.IDs())
	body := rec.Body.String()
	assert.Contains(t, body, `id="pinned"`, "the whole box comes back")
	assert.Less(t, strings.Index(body, `id="tile-speaker-Den"`), strings.Index(body, `id="tile-lamp"`))

	rec = postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=up", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code, "moving the first item up is a no-op, not an error")
	assert.Equal(t, []string{"speaker-Den", "lamp"}, s.pins.IDs())

	rec = postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=down", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"lamp", "speaker-Den"}, s.pins.IDs())
}

func TestPinMoveRejections(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))

	assert.Equal(t, http.StatusForbidden, post(s, "/buildings/b1/pins/lamp/move", "dir=up", false).Code, "CSRF guard applies")
	assert.Equal(t, http.StatusBadRequest, postFrom(s, "/buildings/b1/pins/lamp/move", "dir=sideways", fromOverview).Code)
	assert.Equal(t, http.StatusBadRequest, postFrom(s, "/buildings/b1/pins/lamp/move", "", fromOverview).Code)
}

// Unpinned in another tab since this page drew it: a 4xx would not be swapped
// (htmx ignores it), leaving a dead button, so the answer is the current box.
func TestPinMoveOfAnUnpinnedDeviceResyncsTheStalePage(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))

	rec := postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=up", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `id="tile-lamp"`)
	assert.NotContains(t, rec.Body.String(), `id="tile-speaker-Den"`)
	assert.Equal(t, []string{"lamp"}, s.pins.IDs())
}

func TestPinMoveStepsOverAPinWhoseDeviceIsGone(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	for _, id := range []string{"lamp", "gone", "speaker-Den"} {
		require.NoError(t, s.pins.Pin(id))
	}

	rec := postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=up", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"speaker-Den", "gone", "lamp"}, s.pins.IDs(), "the press moved the row the viewer sees")
}

func TestPinMoveReportsAFailureToSave(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	s.pins = newPinStore([]string{"lamp", "speaker-Den"}, func([]string) error { return errors.New("read-only file system") })

	rec := postFrom(s, "/buildings/b1/pins/speaker-Den/move", "dir=up", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), pinSaveFailed)
	assert.Equal(t, []string{"lamp", "speaker-Den"}, s.pins.IDs())
}

// Pinning only moves a control; it must never turn the garage door's PIN
// prompt into a plain button, in the box or the sheet.
func TestPinnedGarageDoorTileNeverOperatesTheDoor(t *testing.T) {
	s, _, bridge := startTestServer(t)
	door := garageDoor(apiTrait.OpenClose_POSITION_CLOSED, true)
	bridge.listed = []*apiDevice.Device{door}
	bridge.devices = map[string]*apiDevice.Device{door.GetId(): door}

	rec := postFrom(s, "/devices/garage1/pin", "pinned=true", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, `id="tile-garage1"`)
	assert.Contains(t, body, `hx-get="/devices/garage1/sheet"`)
	assert.NotContains(t, body, `hx-vals='{"door"`, "no door command on the tile")
}

func TestOverviewEventsPushPinnedDevicesTilesOnly(t *testing.T) {
	s, house, bridge := startTestServer(t)
	l, sp := twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))

	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/buildings/b1/overview/events")
	require.NoError(t, err)
	defer resp.Body.Close()

	done := make(chan string, 1)
	go func() {
		var got strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			got.Write(buf[:n])
			if strings.Contains(got.String(), `id="tile-lamp"`) || err != nil {
				done <- got.String()
				return
			}
		}
	}()
	push := func(d *apiDevice.Device) {
		select {
		case bridge.updates <- &api2.Update{Action: api2.Update_CHANGED, Update: &api2.Update_DeviceUpdate{DeviceUpdate: &api2.DeviceUpdate{DeviceId: d.GetId(), Device: d}}}:
		default:
		}
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-done:
			assert.Contains(t, got, `hx-swap-oob="true"`)
			assert.Contains(t, got, `id="tile-lamp"`)
			assert.NotContains(t, got, `id="tile-speaker-Den"`, "an unpinned device isn't pushed")
			assert.NotContains(t, got, `id="device-lamp"`, "only the tile: an open sheet answers its own commands")
			return
		case <-time.After(50 * time.Millisecond):
			push(sp)
			push(l)
		case <-deadline:
			t.Fatal("no pinned row pushed")
		}
	}
}

func TestOverviewBuilding(t *testing.T) {
	for _, tc := range []struct {
		current string
		want    string
		ok      bool
	}{
		{"http://h/buildings/b1/overview", "b1", true},
		{"https://h/buildings/b1/overview?x=1#frag", "b1", true},
		{"http://h/buildings/b1", "", false},
		{"http://h/buildings/b1/overview/trends", "", false},
		{"http://h/rooms/r1", "", false},
		{"http://h/buildings//overview", "", false},
		{"", "", false},
		{"::not a url", "", false},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		if tc.current != "" {
			r.Header.Set("HX-Current-URL", tc.current)
		}
		got, ok := overviewBuilding(r)
		assert.Equal(t, tc.ok, ok, tc.current)
		assert.Equal(t, tc.want, got, tc.current)
	}
}

// A pin whose device was missing when the page loaded has no row to update, so
// its first update has to redraw the whole box.
func TestOverviewEventsRedrawTheBoxWhenAHiddenPinComesBack(t *testing.T) {
	s, house, bridge := startTestServer(t)
	l := lamp(false)
	require.NoError(t, s.pins.Pin("lamp")) // the house doesn't know the lamp yet

	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/buildings/b1/overview/events")
	require.NoError(t, err)
	defer resp.Body.Close()

	done := make(chan string, 1)
	go func() {
		var got strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			got.Write(buf[:n])
			if strings.Contains(got.String(), `id="tile-lamp"`) || err != nil {
				done <- got.String()
				return
			}
		}
	}()
	house.setExtraDevice(l) // the bridge is back
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-done:
			assert.Contains(t, got, `id="pinned" hx-swap-oob="outerHTML"`, "the whole box, as an out-of-band swap")
			return
		case <-time.After(50 * time.Millisecond):
			select {
			case bridge.updates <- &api2.Update{Action: api2.Update_CHANGED, Update: &api2.Update_DeviceUpdate{DeviceUpdate: &api2.DeviceUpdate{DeviceId: "lamp", Device: l}}}:
			default:
			}
		case <-deadline:
			t.Fatal("the box was never redrawn")
		}
	}
}

// Bridge-chosen device IDs can hold a quote, a space or a slash. None of them
// may break out of an attribute or reach a script.
func TestTileAndSheetEscapeAHostileDeviceID(t *testing.T) {
	const id = `x'); alert(1);// "y z/../?`
	d := lamp(true)
	d.Id = id
	dv := deviceToView(d)

	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "pin_tile", dv))
	require.NoError(t, fragments.ExecuteTemplate(&sb, "pin_sheet", sheetView{Device: dv, BuildingID: "b1", Pinned: true}))
	html := sb.String()

	assert.Contains(t, html, `hx-get="/devices/x%27%29%3B%20alert%281%29%3B%2F%2F%20%22y%20z%2F..%2F%3F/sheet"`, "a path-escaped url")
	assert.Contains(t, html, `hx-post="/devices/x%27%29%3B%20alert%281%29%3B%2F%2F%20%22y%20z%2F..%2F%3F/commands" hx-vals=`, "the tile's command url is escaped too")
	assert.Contains(t, html, `hx-post="/buildings/b1/pins/x%27%29%3B%20alert%281%29%3B%2F%2F%20%22y%20z%2F..%2F%3F/move"`)
	assert.Contains(t, html, `data-sheet="/devices/x%27%29`, "the handler reads a data attribute, not the id")
	assert.NotContains(t, html, `hx-on::after-request="htmx.ajax('GET','/`, "no id is spliced into script")
	assert.NotContains(t, html, `"x');`)
	assert.NotContains(t, html, `/devices/x&#39;`, "no raw id in any url, the shared row included")
	assert.NotContains(t, html, "htmx.ajax('GET','/devices")
}

func TestTileButtonsHaveStableIDsForFocus(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "pin_tile", deviceToView(lamp(true))))
	assert.Contains(t, sb.String(), `id="tile-main-lamp"`, "htmx can put focus back after the tile is redrawn")
	assert.Contains(t, sb.String(), `id="tile-more-lamp"`)
}

func TestUnpinFromTheSheetClosesIt(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))

	rec := postFrom(s, "/devices/lamp/pin", "pinned=false", fromOverview)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "closeSheet", rec.Header().Get("HX-Trigger"))
	assert.Contains(t, get(s, "/buildings/b1/overview").Body.String(), "addEventListener('closeSheet'")
}

func TestSheetPositionButtonsOnlyRefetchOnSuccess(t *testing.T) {
	s, house, bridge := startTestServer(t)
	twoPinnable(house, bridge)
	require.NoError(t, s.pins.Pin("lamp"))
	require.NoError(t, s.pins.Pin("speaker-Den"))
	body := getFrom(s, "/devices/lamp/sheet", fromOverview).Body.String()
	assert.Equal(t, 2, strings.Count(body, "if (event.detail.successful) htmx.ajax("))
}
