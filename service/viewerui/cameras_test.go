package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api2 "github.com/rmrobinson/house/api"
	apiDevice "github.com/rmrobinson/house/api/device"
	apiTrait "github.com/rmrobinson/house/api/trait"
)

func stillCam(id, name string) *apiDevice.Device {
	c := cam()
	c.Id = id
	c.Config.Name = name
	c.GetCamera().StillImage = &apiTrait.StillImage{}
	return c
}

func TestBuildCamerasPutsMotionFirstThenRoomAndName(t *testing.T) {
	yes, no := true, false
	snap := houseSnapshot{
		Building: &api2.Building{Id: "b1"},
		Floors:   []*api2.Floor{{Id: "f1"}},
		Rooms: map[string][]*api2.Room{"f1": {
			{Id: "r1", Config: &api2.Room_Config{Name: "Garage"}, Properties: &api2.Room_Properties{Occupied: &no}, Devices: []*apiDevice.Device{stillCam("c1", "Garage cam"), lamp(true)}},
			{Id: "r2", Config: &api2.Room_Config{Name: "Driveway"}, Properties: &api2.Room_Properties{Occupied: &yes}, Devices: []*apiDevice.Device{stillCam("c3", "Drive cam B"), cam()}},
			{Id: "r3", Config: &api2.Room_Config{Name: "Attic"}, Devices: []*apiDevice.Device{stillCam("c2", "Attic cam")}},
		}},
	}
	got := buildCameras(snap)

	require.Len(t, got, 4, "the lamp is not a camera")
	assert.True(t, got[0].Motion)
	assert.Equal(t, "Driveway", got[0].Room, "motion first")
	assert.Equal(t, []string{"Door cam", "Drive cam B"}, []string{got[0].Name, got[1].Name}, "then by name")
	assert.Equal(t, "Attic", got[2].Room, "then by room")
	assert.Equal(t, "Garage", got[3].Room)
	assert.True(t, got[3].HasStill)
	assert.False(t, got[0].HasStill, "cam() has no still trait")
	assert.True(t, got[0].Live)
}

func TestCamerasPageListsTilesWithStillAndLiveLinks(t *testing.T) {
	s, house, _ := startTestServer(t)
	house.setExtraDevice(stillCam("cam2", "Yard cam"))
	body := get(s, "/buildings/b1/cameras").Body.String()

	assert.Contains(t, body, `<a href="/buildings/b1/cameras" aria-current="page">`)
	assert.Contains(t, body, `src="/devices/cam2/still?h=360"`)
	assert.Contains(t, body, `hx-get="/rooms/r1/camera/cam2/live"`)
	assert.Equal(t, 1, strings.Count(body, `hx-get="/rooms/r1/camera/cam2/live"`), "a camera is listed once")
	assert.Contains(t, body, `id="popup-slot"`)
	assert.Contains(t, body, `data-refresh="30"`)
}

func TestBuildCamerasWithNoneIsEmpty(t *testing.T) {
	assert.Empty(t, buildCameras(houseSnapshot{Building: &api2.Building{Id: "b1"}}))
	assert.Empty(t, buildCameras(frontSnap([]*api2.Room{{Id: "r1", Devices: []*apiDevice.Device{lamp(true)}}})))
}

func stillBridge(bridge *fakeBridge, ct string, data []byte) {
	bridge.devices = map[string]*apiDevice.Device{"cam2": stillCam("cam2", "Yard cam")}
	bridge.stillResp = &api2.GetStillImageResponse{Data: data, ContentType: ct}
}

func TestStillRelaysThePictureAndAsksForATileSize(t *testing.T) {
	s, _, bridge := startTestServer(t)
	stillBridge(bridge, "image/jpeg", []byte("JPEGDATA"))

	rec := get(s, "/devices/cam2/still")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "image/jpeg", rec.Header().Get("Content-Type"))
	assert.Equal(t, "8", rec.Header().Get("Content-Length"))
	assert.Equal(t, "private, max-age=15", rec.Header().Get("Cache-Control"), "briefly cacheable so a preload and its swap are one fetch")
	assert.Equal(t, "JPEGDATA", rec.Body.String())
	assert.Equal(t, "cam2", bridge.gotStill.GetDeviceId())
	assert.EqualValues(t, 360, bridge.gotStill.GetMaxHeight())
	assert.Equal(t, apiTrait.StillImage_LATEST_FRAME, bridge.gotStill.GetPreferredSource())

	get(s, "/devices/cam2/still?h=99999")
	assert.EqualValues(t, 1080, bridge.gotStill.GetMaxHeight(), "capped")
	get(s, "/devices/cam2/still?h=1080")
	assert.EqualValues(t, 1080, bridge.gotStill.GetMaxHeight())
	get(s, "/devices/cam2/still?h=480")
	assert.EqualValues(t, 480, bridge.gotStill.GetMaxHeight())
}

func TestStillAcceptsAParameterisedOrMixedCaseType(t *testing.T) {
	s, _, bridge := startTestServer(t)
	for _, ct := range []string{"image/jpeg; charset=binary", "Image/JPEG"} {
		stillBridge(bridge, ct, []byte("x"))
		rec := get(s, "/devices/cam2/still")
		assert.Equal(t, http.StatusOK, rec.Code, ct)
		assert.Equal(t, "image/jpeg", rec.Header().Get("Content-Type"), "served as the bare, lower-case type")
	}
}

func TestStillOnlyServesACameraThatOffersPictures(t *testing.T) {
	s, _, bridge := startTestServer(t)
	stillBridge(bridge, "image/jpeg", []byte("x"))
	bridge.devices["noStill"] = cam() // a camera with no StillImage trait

	for _, id := range []string{"noStill", "lamp", "made-up"} {
		assert.Equal(t, http.StatusNotFound, get(s, "/devices/"+id+"/still").Code, id)
	}
	assert.Nil(t, bridge.gotStill, "the bridge was never asked for a frame")
}

func TestStillRejections(t *testing.T) {
	s, _, bridge := startTestServer(t)
	stillBridge(bridge, "image/jpeg", []byte("x"))
	for _, h := range []string{"0", "-5", "abc"} {
		assert.Equal(t, http.StatusBadRequest, get(s, "/devices/cam2/still?h="+h).Code, h)
	}

	bridge.stillResp = &api2.GetStillImageResponse{Data: []byte("<script>alert(1)</script>"), ContentType: "text/html"}
	rec := get(s, "/devices/cam2/still")
	assert.Equal(t, http.StatusBadGateway, rec.Code, "only image types are relayed")
	assert.NotContains(t, rec.Body.String(), "<script>")

	bridge.stillResp = &api2.GetStillImageResponse{Data: make([]byte, maxStillBytes+1), ContentType: "image/jpeg"}
	assert.Equal(t, http.StatusBadGateway, get(s, "/devices/cam2/still").Code, "an oversized picture")

	bridge.stillErr = status.Error(codes.Unimplemented, "no still image")
	assert.Equal(t, http.StatusNotFound, get(s, "/devices/cam2/still").Code, "the bridge says it has none")

	bridge.stillErr = status.Error(codes.Unavailable, "bridge down")
	assert.GreaterOrEqual(t, get(s, "/devices/cam2/still").Code, 500)
}

func TestCameraLiveOverlayPlaysThroughTheRelay(t *testing.T) {
	s, _, _ := startTestServer(t)
	body := get(s, "/rooms/r1/camera/cam1/live").Body.String()

	assert.Contains(t, body, `id="live-popup"`)
	assert.Contains(t, body, `data-whep="/rooms/r1/camera/cam1/whep"`, "same-origin relay, not the camera's own url")
	assert.NotContains(t, body, "go2rtc")
	assert.Contains(t, body, "data-close-popup")
	assert.Contains(t, body, "Door cam")

	assert.Equal(t, http.StatusNotFound, get(s, "/rooms/r1/camera/lamp/live").Code, "not a camera")
	assert.Equal(t, http.StatusNotFound, get(s, "/rooms/r1/camera/unlinked/live").Code)
}

func TestPopupHelpersLiveInTheLayoutForEveryPage(t *testing.T) {
	s, _, _ := startTestServer(t)
	for _, path := range []string{"/buildings/b1/overview", "/buildings/b1/cameras"} {
		body := get(s, path).Body.String()
		assert.Equal(t, 1, strings.Count(body, "function startWhep("), path)
		assert.Equal(t, 1, strings.Count(body, "function closePopup("), path)
	}
}

func TestBuildCamerasListsACameraLinkedToTwoRoomsOnce(t *testing.T) {
	c := stillCam("c1", "Hall cam")
	snap := frontSnap([]*api2.Room{
		{Id: "r1", Config: &api2.Room_Config{Name: "Hall"}, Devices: []*apiDevice.Device{c}},
		{Id: "r2", Config: &api2.Room_Config{Name: "Porch"}, Devices: []*apiDevice.Device{c}},
	})
	got := buildCameras(snap)
	require.Len(t, got, 1)
	assert.Equal(t, "Hall", got[0].Room, "the first room wins")
}

func TestCamerasPageTileWithoutAStreamIsDisabled(t *testing.T) {
	s, house, _ := startTestServer(t)
	dead := stillCam("cam3", "Attic cam")
	dead.GetCamera().GetMediaStream().GetState().Url = ""
	house.setExtraDevice(dead)
	body := get(s, "/buildings/b1/cameras").Body.String()
	assert.NotContains(t, body, `hx-get="/rooms/r1/camera/cam3/live"`)
	assert.Contains(t, body, "disabled")
}

func TestCamerasPageScriptStopsWhenTheBoxIsGone(t *testing.T) {
	s, _, _ := startTestServer(t)
	body := get(s, "/buildings/b1/cameras").Body.String()
	assert.Contains(t, body, "clearInterval(timer)", "a timer must not outlive its page")
	assert.Contains(t, body, "visibilitychange", "catch up when the page is shown again")
	assert.Contains(t, body, "img.dataset.loading", "one request per tile at a time")
}
