package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
)

// colourLight is a lamp carrying a colour trait in the given mode, with an
// optional colour-temperature range.
func colourLight(mode apiTrait.Colour_Attributes_Mode, canControl bool, ct *apiTrait.Colour_Attributes_ColourTemperatureRange, state *apiTrait.Colour_State) *apiDevice.Device {
	d := lamp(true)
	d.GetLight().Colour = &apiTrait.Colour{
		Attributes: &apiTrait.Colour_Attributes{CanControl: canControl, Mode: mode, ColourTemperatureRange: ct},
		State:      state,
	}
	return d
}

var warmToCool = &apiTrait.Colour_Attributes_ColourTemperatureRange{MinK: 2000, MaxK: 6500}

func TestColourPickerIsOfferedOnlyWhereTheDeviceTakesColour(t *testing.T) {
	hsb := deviceToView(colourLight(apiTrait.Colour_Attributes_MODE_HSB, true, warmToCool,
		&apiTrait.Colour_State{Hsb: &apiTrait.Colour_State_HSB{Hue: 120, Saturation: 100}, ColourTemperatureK: 3000}))
	assert.True(t, hsb.CanColour)
	assert.Equal(t, "#00ff00", hsb.ColourHex)
	assert.True(t, hsb.CanColourTemp)
	assert.Equal(t, []int{2000, 6500, 3000}, []int{hsb.ColourTempMin, hsb.ColourTempMax, hsb.ColourTempK})

	rgb := deviceToView(colourLight(apiTrait.Colour_Attributes_MODE_RGB, true, nil,
		&apiTrait.Colour_State{Rgb: &apiTrait.Colour_State_RGB{Red: 10, Green: 20, Blue: 30}}))
	assert.True(t, rgb.CanColour)
	assert.Equal(t, "#0a141e", rgb.ColourHex)
	assert.False(t, rgb.CanColourTemp)

	whiteOnly := deviceToView(colourLight(apiTrait.Colour_Attributes_MODE_UNSPECIFIED, true, warmToCool, &apiTrait.Colour_State{ColourTemperatureK: 9999}))
	assert.False(t, whiteOnly.CanColour, "no hue control, so no picker")
	assert.True(t, whiteOnly.CanColourTemp)
	assert.Equal(t, 6500, whiteOnly.ColourTempK, "a reading outside the range is clamped")

	assert.False(t, deviceToView(colourLight(apiTrait.Colour_Attributes_MODE_HSB, false, warmToCool, nil)).CanColour, "read-only colour")
	assert.False(t, deviceToView(lamp(true)).CanColour, "a plain lamp")
	assert.Equal(t, "#ffffff", deviceToView(colourLight(apiTrait.Colour_Attributes_MODE_HSB, true, nil, nil)).ColourHex, "no state yet")
}

func TestColourMaths(t *testing.T) {
	assert.Equal(t, "#ff0000", hsbHex(0, 1))
	assert.Equal(t, "#ffffff", hsbHex(200, 0))
	assert.Equal(t, "#0000ff", hsbHex(240, 1))
	assert.Equal(t, "#ff0000", hsbHex(360, 1))
	for _, c := range []struct{ r, g, b, h, s, v int }{
		{255, 0, 0, 0, 100, 100}, {0, 255, 0, 120, 100, 100}, {0, 0, 255, 240, 100, 100},
		{255, 255, 255, 0, 0, 100}, {0, 0, 0, 0, 0, 0}, {128, 0, 0, 0, 100, 50},
	} {
		h, s, v := rgbToHSB(c.r, c.g, c.b)
		assert.Equal(t, []int{c.h, c.s, c.v}, []int{h, s, v}, "%d,%d,%d", c.r, c.g, c.b)
	}
	_, _, _, ok := parseHexColour("#12345")
	assert.False(t, ok)
	_, _, _, ok = parseHexColour("123456")
	assert.False(t, ok)
	_, _, _, ok = parseHexColour("#12345g")
	assert.False(t, ok)
	r, g, b, ok := parseHexColour("#0a141E")
	assert.True(t, ok)
	assert.Equal(t, []int{10, 20, 30}, []int{r, g, b})
}

func TestRowShowsAVisibleColourPickerAndWarmCoolSlider(t *testing.T) {
	d := colourLight(apiTrait.Colour_Attributes_MODE_HSB, true, warmToCool, &apiTrait.Colour_State{Hsb: &apiTrait.Colour_State_HSB{Hue: 0, Saturation: 100}, ColourTemperatureK: 2700})
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "device_row", deviceToView(d)))
	body := sb.String()
	assert.Contains(t, body, `<span class="dim">Colour</span><input type="color" class="colour" name="colour" value="#ff0000"`, "a labelled swatch")
	assert.Contains(t, body, `aria-label="Lamp colour"`)
	assert.Contains(t, body, `name="colour_temp" min="2000" max="6500" step="50" value="2700"`)
	assert.Contains(t, body, `<span class="dim">Warm</span>`)
}

func TestColourCommands(t *testing.T) {
	colourBody := func(hex string) string { return "colour=" + url.QueryEscape(hex) }

	s, _, bridge := startTestServer(t)
	bridge.devices = map[string]*apiDevice.Device{"lamp": colourLight(apiTrait.Colour_Attributes_MODE_HSB, true, warmToCool, &apiTrait.Colour_State{})}

	rec := post(s, "/devices/lamp/commands", colourBody("#00ff00"), true)
	require.Equal(t, http.StatusOK, rec.Code)
	hsb := bridge.gotCmd.GetColour().GetHsb()
	require.NotNil(t, hsb, "a hue/saturation light gets hue and saturation")
	assert.EqualValues(t, []int32{120, 100, 100}, []int32{hsb.GetHue(), hsb.GetSaturation(), hsb.GetBrightness()})

	rec = post(s, "/devices/lamp/commands", "colour_temp=2700", true)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.EqualValues(t, 2700, bridge.gotCmd.GetColour().GetColourTemperatureK())

	bridge.gotCmd = nil
	for name, body := range map[string]string{
		"out of range": "colour_temp=1000", "too warm": "colour_temp=9000", "not a number": "colour_temp=warm",
		"bad hex": colourBody("#12"), "no hash": "colour=ff0000", "empty": "colour=",
	} {
		assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/commands", body, true).Code, name)
	}
	assert.Nil(t, bridge.gotCmd, "a bad request sends nothing to the bridge")

	bridge.devices = map[string]*apiDevice.Device{"lamp": colourLight(apiTrait.Colour_Attributes_MODE_RGB, true, nil, &apiTrait.Colour_State{})}
	rec = post(s, "/devices/lamp/commands", colourBody("#0a141e"), true)
	require.Equal(t, http.StatusOK, rec.Code)
	rgb := bridge.gotCmd.GetColour().GetRgb()
	require.NotNil(t, rgb, "an RGB light gets RGB")
	assert.EqualValues(t, []int32{10, 20, 30}, []int32{rgb.GetRed(), rgb.GetGreen(), rgb.GetBlue()})
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/commands", "colour_temp=3000", true).Code, "this light has no temperature range")

	bridge.devices = map[string]*apiDevice.Device{"lamp": colourLight(apiTrait.Colour_Attributes_MODE_UNSPECIFIED, true, warmToCool, &apiTrait.Colour_State{})}
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/commands", colourBody("#ff0000"), true).Code, "white-only light takes no colour")

	bridge.devices = map[string]*apiDevice.Device{"lamp": lamp(true)}
	assert.Equal(t, http.StatusBadRequest, post(s, "/devices/lamp/commands", colourBody("#ff0000"), true).Code, "a plain lamp")
}

func TestColourAndMediaControlsUseSVGNotEmojiCharacters(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, fragments.ExecuteTemplate(&sb, "device_row", deviceToView(speaker("Den", true, true, true))))
	body := sb.String()
	assert.Equal(t, 3, strings.Count(body, `<svg class="ico"`), "previous, play/pause, next")
	for _, r := range []string{"⏮", "⏸", "⏭", "▶", "◀"} {
		assert.NotContains(t, body, r, "a phone may draw this as its own colour emoji")
	}
}
