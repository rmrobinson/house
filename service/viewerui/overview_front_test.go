package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
	weatherv1 "github.com/rmrobinson/house/api/weather/v1"
)

func frontSnap(rooms []*api2.Room, devices ...*apiDevice.Device) houseSnapshot {
	yes := true
	return houseSnapshot{
		Building: &api2.Building{Id: "b1", Config: &api2.Building_Config{Name: "Home"}, State: &api2.Building_State{Mode: "home", Occupied: &yes}},
		Floors:   []*api2.Floor{{Id: "f1", Name: "Main"}},
		Rooms:    map[string][]*api2.Room{"f1": rooms},
		Devices:  devices,
	}
}

func frontCharger(watts float64) *apiDevice.Device {
	return &apiDevice.Device{Id: "ev", Config: &apiDevice.Device_Config{Name: "Wall Charger"}, Address: &apiDevice.Device_Address{IsReachable: true},
		Details: &apiDevice.Device_EvCharger{EvCharger: &apiDevice.EVCharger{
			WallPower: &apiTrait.Power{State: &apiTrait.Power_State{PowerW: watts}},
		}}}
}

func TestOverviewHeadlineIsQuietWhenNothingAlerts(t *testing.T) {
	temp, w := 21.0, 150.0
	ov := buildOverview(frontSnap([]*api2.Room{{Id: "r1", Config: &api2.Room_Config{Name: "Den"}, Properties: &api2.Room_Properties{TemperatureC: &temp, PowerDrawW: &w}}}))

	assert.Equal(t, "All quiet", ov.Headline)
	assert.Empty(t, ov.Attention)
	assert.Equal(t, "Home mode · Occupied", ov.Subline)
	require.Len(t, ov.Glance, 3)
	assert.Equal(t, tileView{Label: "Inside", Value: "21.0°C"}, ov.Glance[0])
	assert.Equal(t, "—", ov.Glance[1].Value, "no weather reading")
	assert.Equal(t, "150 W", ov.Glance[2].Value)
}

func TestOverviewHeadlineCountsAlertsAndListsThem(t *testing.T) {
	yes := true
	ov := buildOverview(frontSnap([]*api2.Room{{Id: "r1", Config: &api2.Room_Config{Name: "Sump"}, Properties: &api2.Room_Properties{WaterDetected: &yes}}}))

	assert.Equal(t, "1 thing needs you", ov.Headline)
	require.Len(t, ov.Attention, 1)
	assert.Equal(t, "Water: Detected", ov.Attention[0].Title)
	assert.Equal(t, "Sump", ov.Attention[0].Note)

	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "overview_top", ov))
	assert.Contains(t, sb.String(), "1 thing needs you")
	assert.Contains(t, sb.String(), "Water: Detected")

	assert.Equal(t, "3 things need you", headline(3))
}

func TestOverviewShowsAnEVChargerOnlyWhileItCharges(t *testing.T) {
	render := func(ov overviewView) string {
		var sb strings.Builder
		require.NoError(t, fragments.ExecuteTemplate(&sb, "overview_rest", ov))
		return sb.String()
	}

	idle := buildOverview(frontSnap(nil, frontCharger(0)))
	require.Len(t, idle.Chargers, 1, "still known to the overview")
	assert.Empty(t, idle.ChargingNow)
	assert.NotContains(t, render(idle), "EV charging")
	assert.NotContains(t, render(idle), "No EV charger")

	busy := buildOverview(frontSnap(nil, frontCharger(7200)))
	require.Len(t, busy.ChargingNow, 1)
	assert.Contains(t, render(busy), "EV charging")
	assert.Contains(t, render(busy), "7.20 kW")
}

func TestOverviewHidesPlayingBoxWhenNothingPlays(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "overview_rest", buildOverview(frontSnap(nil))))
	assert.NotContains(t, sb.String(), "Playing")
	assert.NotContains(t, sb.String(), "Nothing playing")
}

func TestOverviewOfflineChargerNeedsYou(t *testing.T) {
	c := frontCharger(0)
	c.Address = &apiDevice.Device_Address{IsReachable: false}
	ov := buildOverview(frontSnap(nil, c))

	assert.Equal(t, "1 thing needs you", ov.Headline)
	require.Len(t, ov.Attention, 1)
	assert.Equal(t, "Wall Charger: Offline", ov.Attention[0].Title)
}

func TestOverviewAttentionIsNotDoubleCounted(t *testing.T) {
	tile := tileView{Label: "Water", Value: "Detected", Alert: true}
	got := attention([]tileView{tile}, []tileView{tile, {Label: "UPS", Value: "On battery", Alert: true}})
	assert.Len(t, got, 2)
}

func TestSublineHandlesEdgeCases(t *testing.T) {
	tiles := func(mode, occ string) []tileView {
		return []tileView{{Label: "Mode", Value: mode}, {Label: "House", Value: occ}}
	}
	assert.Equal(t, "Home mode · Occupied", subline(tiles("HOME", "Occupied")))
	assert.Equal(t, "Éco mode · Vacant", subline(tiles("ÉCO", "Vacant")), "a multi-byte first letter survives")
	assert.Equal(t, "Vacant", subline(tiles("—", "Vacant")))
	assert.Empty(t, subline(tiles("", "—")))
	assert.Empty(t, subline(nil))
}

func TestOverviewOutsideGlanceUsesTheWeatherTemperature(t *testing.T) {
	snap := frontSnap(nil)
	snap.Weather = &weatherv1.WeatherReading{TempC: -3, FeelsLikeC: -8}
	ov := buildOverview(snap)
	assert.Equal(t, "-3.0°C", ov.Glance[1].Value)
	assert.Equal(t, "feels like -8°C", ov.Glance[1].Note)
}

func TestLivePushLeavesTheFoldedSectionAlone(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "overview_oob", buildOverview(frontSnap(nil))))
	assert.NotContains(t, sb.String(), "<details", "replacing the <details> would fold it shut")
	assert.Contains(t, sb.String(), `id="overview-more" hx-swap-oob="innerHTML"`)
}

func TestOverviewListsRoomsByFloorWithTemperatureAndLights(t *testing.T) {
	yes, no := true, false
	temp := 21.46
	onLight := func(id string, on bool) *apiDevice.Device {
		d := lamp(on)
		d.Id = id
		return d
	}
	snap := houseSnapshot{
		Building: &api2.Building{Id: "b1", Config: &api2.Building_Config{Name: "Home"}},
		Floors:   []*api2.Floor{{Id: "f1", Name: "Main"}, {Id: "f2", Name: "Property", Exterior: true}},
		Rooms: map[string][]*api2.Room{
			"f1": {
				{Id: "r1", Config: &api2.Room_Config{Name: "Den"}, Properties: &api2.Room_Properties{Occupied: &yes, TemperatureC: &temp},
					Devices: []*apiDevice.Device{onLight("a", true), onLight("b", true), onLight("c", false)}},
				{Id: "r2", Config: &api2.Room_Config{Name: "Hall"}, Properties: &api2.Room_Properties{Occupied: &no},
					Devices: []*apiDevice.Device{onLight("d", true)}},
				{Id: "r3", Config: &api2.Room_Config{Name: "Pantry"}},
			},
			"f2": {{Id: "r4", Config: &api2.Room_Config{Name: "Deck"}}},
		},
	}
	ov := buildOverview(snap)

	require.Len(t, ov.Floors[0].Rooms, 3)
	den, hall, pantry := ov.Floors[0].Rooms[0], ov.Floors[0].Rooms[1], ov.Floors[0].Rooms[2]
	assert.Equal(t, roomGlanceView{ID: "r1", Name: "Den", Motion: "yes", Temp: "21.5°", LightsOn: 2}, den)
	assert.Equal(t, "2 lights on", den.Lights())
	assert.Equal(t, "1 light on", hall.Lights())
	assert.Equal(t, "no", hall.Motion)
	assert.Equal(t, "", pantry.Lights())
	assert.Equal(t, "unknown", pantry.Motion)

	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "overview_rest", ov))
	html := sb.String()
	assert.Contains(t, html, `href="/buildings/b1?room=r1"`, "a room opens on its own page")
	assert.Contains(t, html, `href="/buildings/b1?floor=f1"`, "the floor heading still links to the floor")
	assert.Contains(t, html, "2 lights on")
	assert.Contains(t, html, "21.5°")
	assert.Less(t, strings.Index(html, ">Den<"), strings.Index(html, ">Deck<"), "floor order")
	assert.Contains(t, html, `exterior`)
}

// Each tab's heading is its own name (the tab bar and the page agree), and the
// browser tab says which tab and which house.
func TestEachTabHasItsOwnHeadingAndTitle(t *testing.T) {
	s, _, _ := startTestServer(t)
	for _, c := range []struct{ path, h1, title string }{
		{"/buildings/b1/overview", "<h1>Home</h1>", "<title>Home</title>"},
		{"/buildings/b1", "<h1>Rooms</h1>", "<title>Rooms · Home</title>"},
		{"/buildings/b1/cameras", "<h1>Cameras</h1>", "<title>Cameras · Home</title>"},
	} {
		body := get(s, c.path).Body.String()
		assert.Contains(t, body, c.h1, c.path)
		assert.Contains(t, body, c.title, c.path)
	}
}
