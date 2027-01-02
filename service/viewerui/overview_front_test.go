package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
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
