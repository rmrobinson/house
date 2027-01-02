package main

import (
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api2 "github.com/rmrobinson/house/api"
	apiTrait "github.com/rmrobinson/house/api/trait"
	"github.com/rmrobinson/house/service/lib/houseview"
)

// stillRefreshSeconds is how often the Cameras tab reloads its pictures.
const stillRefreshSeconds = 30

// Tiles ask the bridge for a picture this tall; a sensible default and ceiling
// keep a caller from asking a bridge for a full-size frame every 30 seconds.
const (
	defaultStillHeight = 360
	maxStillHeight     = 1080
	// maxStillBytes caps a relayed picture; a 1080-line JPEG is well under it, and it sits below gRPC's own 4 MiB receive limit so this cap is the one that applies.
	maxStillBytes = 2 << 20
)

// cameraTile is one camera on the Cameras tab.
type cameraTile struct {
	DeviceID string
	RoomID   string
	Name     string
	Room     string
	// HasStill is whether the camera can produce a still picture; without one
	// the tile is just a name and a way to go live.
	HasStill bool
	// Motion is whether the camera's room currently shows motion.
	Motion bool
	// Live is whether the camera can be watched (it reports a usable stream).
	Live bool
}

func (c cameraTile) StillHref() string {
	return "/devices/" + url.PathEscape(c.DeviceID) + "/still?h=" + strconv.Itoa(defaultStillHeight)
}

func (c cameraTile) LiveHref() string {
	return "/rooms/" + url.PathEscape(c.RoomID) + "/camera/" + url.PathEscape(c.DeviceID) + "/live"
}

type camerasPageData struct {
	ID      string
	Name    string
	Trends  bool
	Refresh int
	Cameras []cameraTile
}

// buildCameras lists every camera linked to a room. A camera with no room
// can't be watched (its stream is relayed through its room), so it is left out;
// a camera linked to two rooms is listed once.
// Cameras whose room shows motion come first, then by room and name.
func buildCameras(snap houseSnapshot) []cameraTile {
	var out []cameraTile
	seen := map[string]bool{}
	for _, f := range snap.Floors {
		for _, r := range snap.Rooms[f.GetId()] {
			for _, d := range houseview.SortDevices(r.GetDevices()) {
				if d.GetCamera() == nil || seen[d.GetId()] {
					continue
				}
				seen[d.GetId()] = true
				whep, _ := whepURL(d.GetCamera().GetMediaStream())
				out = append(out, cameraTile{
					DeviceID: d.GetId(),
					RoomID:   r.GetId(),
					Name:     houseview.DisplayName(d),
					Room:     r.GetConfig().GetName(),
					HasStill: d.GetCamera().GetStillImage() != nil,
					Motion:   r.GetProperties().GetOccupied(),
					Live:     whep != "",
				})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b cameraTile) int {
		if a.Motion != b.Motion {
			if a.Motion {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Room, b.Room); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func (s *Server) handleCameras(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, err := s.loadSnapshot(r.Context(), id)
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	s.renderPage(w, "cameras", camerasPageData{
		ID: id, Name: snap.Building.GetConfig().GetName(), Trends: s.metrics != nil,
		Refresh: stillRefreshSeconds, Cameras: buildCameras(snap),
	})
}

// stillTypes are the picture types a still may be served as. The bridge names
// the type, so anything else (which a browser might render as a page) is
// refused rather than relayed.
var stillTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}

// handleStill relays one picture from a camera's StillImage trait. ?h= asks
// for a picture at most that many pixels tall (default 360, at most 1080).
func (s *Server) handleStill(w http.ResponseWriter, r *http.Request) {
	height := defaultStillHeight
	if v := r.URL.Query().Get("h"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			http.Error(w, "h must be a positive number of pixels", http.StatusBadRequest)
			return
		}
		height = min(n, maxStillHeight)
	}
	// Only a camera that offers pictures: the route must not be a way to ask a
	// bridge for a frame from whatever device id a caller makes up.
	d, err := s.bridge.GetDevice(r.Context(), &api2.GetDeviceRequest{Id: r.PathValue("id")})
	if err != nil {
		s.httpError(w, r, err)
		return
	}
	if d.GetCamera().GetStillImage() == nil {
		http.NotFound(w, r)
		return
	}
	resp, err := s.bridge.GetStillImage(r.Context(), &api2.GetStillImageRequest{
		DeviceId:        r.PathValue("id"),
		MaxHeight:       int32(height),
		PreferredSource: apiTrait.StillImage_LATEST_FRAME,
	})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			http.NotFound(w, r)
			return
		}
		s.httpError(w, r, err)
		return
	}
	ct, _, _ := mime.ParseMediaType(resp.GetContentType())
	if !stillTypes[ct] {
		s.logger.Warn("refused a still of an unexpected type", zap.String("device_id", r.PathValue("id")), zap.String("content_type", resp.GetContentType()))
		http.Error(w, "the camera returned an unsupported picture type", http.StatusBadGateway)
		return
	}
	if len(resp.GetData()) > maxStillBytes {
		s.logger.Warn("refused an oversized still", zap.String("device_id", r.PathValue("id")), zap.Int("bytes", len(resp.GetData())))
		http.Error(w, "the camera's picture is too large", http.StatusBadGateway)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Length", strconv.Itoa(len(resp.GetData())))
	// Briefly cacheable so the tile's off-screen preload and the swap that follows
	// are one fetch; the refresh adds a new query each time, so it is never stale.
	h.Set("Cache-Control", "private, max-age=15")
	w.Write(resp.GetData())
}

// handleCameraLive is the overlay the Cameras tab opens for one camera: the
// same player as the motion popup, for a single camera.
func (s *Server) handleCameraLive(w http.ResponseWriter, r *http.Request) {
	roomID, deviceID := r.PathValue("id"), r.PathValue("device_id")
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
	s.renderFragment(w, "camera_live", cv)
}
