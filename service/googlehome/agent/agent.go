package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	action "github.com/rmrobinson/google-smart-home-action-go"
	"go.uber.org/zap"

	api2 "github.com/rmrobinson/house/api"
	"github.com/rmrobinson/house/api/device"
	"github.com/rmrobinson/house/api/trait"
	"github.com/rmrobinson/house/service/googlehome/relay"
	"github.com/rmrobinson/house/service/lib/bridgeconn"
	"github.com/rmrobinson/house/service/lib/grpcutil"
	"github.com/rmrobinson/house/service/lib/houseview"
)

// executeCommandTimeout bounds each ExecuteCommand call this Agent issues
// against BridgeService - see service/policy/bridgehome's commandTimeout
// doc comment for the same reasoning (must clear the slowest bridge's own
// confirmation wait).
const executeCommandTimeout = 15 * time.Second

// commandOrigin is stamped on every command this agent issues, so it's
// distinguishable from UI/policy-driven commands on the BridgeService
// update stream.
const commandOrigin = "googlehome-agentd"

// updateQueueSize bounds the channel handleBridgeUpdate feeds - see
// bridgehome.Adapter's updateQueueSize doc comment for why this needs to be
// a queue rather than applying updates inline from the Recv loop.
const updateQueueSize = 256

// Agent translates between one BridgeService connection (housed or
// bridgefacaded) and one RelayService stream to googlehomed: BridgeService
// Update notifications become RequestSync/ReportState calls up to the
// relay, and SYNC/QUERY/EXECUTE requests pushed down from the relay become
// BridgeService calls.
type Agent struct {
	logger      *zap.Logger
	agentID     string
	bridgeConn  *bridgeconn.Conn
	relayClient relay.RelayServiceClient

	// houseCfg is optional - a zero HouseServiceConfig disables SYNC's
	// RoomHint lookup entirely (see processSyncRequest), the same "only
	// takes effect when pointed at housed" caveat the google_home_visible
	// toggle already has, since a standalone bridgefacaded has no
	// HouseService to ask. Bundled into one struct (mirroring bridgeTLS
	// right above) rather than two independent fields, so there's one
	// nil check instead of a Client/BuildingID pair that can disagree.
	houseCfg HouseServiceConfig

	updates chan *api2.Update

	// sendMu serializes every stream.Send call on the one relay stream:
	// grpc-go's ClientStream.SendMsg is documented unsafe to call
	// concurrently, but this stream is driven by three independent
	// goroutines - processRelayRequests' own Recv loop, processUpdates,
	// and (once media_session.go is in play) each in-flight
	// startMediaSession call replying asynchronously.
	sendMu sync.Mutex

	mu                 sync.Mutex
	unsupportedDevices map[string]bool

	sessionsMu    sync.Mutex
	mediaSessions map[string]context.CancelFunc

	// notifyMu guards the "what did we last see" state detectionNotification/
	// waterLeakNotification diff against - see their own doc comments. Device state updates
	// arrive serialized off a.updates/handleBridgeUpdate already, but this is kept separate
	// from mu (unsupportedDevices) since the two caches have nothing to do with each other.
	notifyMu              sync.Mutex
	knownDetection        map[string]map[string]struct{} // device ID -> Detection.state.visible event_ids last reported
	knownWaterLeak        map[string]bool                // device ID -> Sensor.water.is_active last reported
	knownButtonEventCount map[string]int64               // device ID -> Buttons.state.event_count last reported
}

// HouseServiceConfig is the optional HouseService dependency SYNC's
// RoomHint lookup needs - see Agent's own doc comment on houseCfg. A zero
// value (Client == nil) disables the lookup; BuildingID is meaningless
// without Client and ignored in that case.
type HouseServiceConfig struct {
	Client     api2.HouseServiceClient
	BuildingID string
}

// New creates an Agent that will connect to bridgeAddr (BridgeService) and
// use relayClient to reach googlehomed once Run is called, registering as
// agentID. houseCfg is optional (its zero value disables SYNC's RoomHint
// lookup) - see the Agent struct's own doc comment on houseCfg.
func New(logger *zap.Logger, bridgeAddr string, bridgeTLS *grpcutil.ClientTLSConfig, relayClient relay.RelayServiceClient, agentID string, houseCfg HouseServiceConfig) *Agent {
	return &Agent{
		logger:                logger,
		agentID:               agentID,
		bridgeConn:            bridgeconn.New(logger, bridgeAddr, bridgeTLS),
		relayClient:           relayClient,
		houseCfg:              houseCfg,
		updates:               make(chan *api2.Update, updateQueueSize),
		unsupportedDevices:    map[string]bool{},
		mediaSessions:         map[string]context.CancelFunc{},
		knownDetection:        map[string]map[string]struct{}{},
		knownWaterLeak:        map[string]bool{},
		knownButtonEventCount: map[string]int64{},
	}
}

// send serializes every ClientRequest sent on stream - see sendMu's doc
// comment on Agent for why this is needed.
func (a *Agent) send(stream relay.RelayService_StateSyncClient, req *relay.ClientRequest) error {
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	return stream.Send(req)
}

// Run opens the relay stream, registers as a.agentID, starts the
// (reconnecting) BridgeService connection, and translates between the two
// until ctx is cancelled or the relay stream ends.
func (a *Agent) Run(ctx context.Context) error {
	stream, err := a.relayClient.StateSync(ctx)
	if err != nil {
		return fmt.Errorf("agent: unable to open relay stream: %w", err)
	}

	if err := a.send(stream, &relay.ClientRequest{
		RequestId: uuid.New().String(),
		Field:     &relay.ClientRequest_RegisterAgent{RegisterAgent: &relay.RegisterAgentRequest{AgentId: a.agentID}},
	}); err != nil {
		return fmt.Errorf("agent: unable to register with relay: %w", err)
	}

	go a.bridgeConn.Run(ctx, a.handleBridgeUpdate, nil)
	go a.processUpdates(ctx, stream)

	return a.processRelayRequests(ctx, stream)
}

// handleBridgeUpdate is bridgeconn.Conn.Run's onUpdate callback - called
// synchronously from its own Recv loop, so it must return immediately. A
// full queue drops the update rather than blocking: a dropped CHANGED just
// delays that device's state reaching HomeGraph until its next change (or
// the next QUERY), and a dropped ADDED/REMOVED only delays a RequestSync
// that a later one will trigger anyway.
func (a *Agent) handleBridgeUpdate(u *api2.Update) {
	select {
	case a.updates <- u:
	default:
		a.logger.Warn("update queue full, dropping bridge update")
	}
}

// processUpdates applies every queued BridgeService Update on its own
// goroutine, so a burst (e.g. a facade's INITIAL replay) never blocks
// bridgeConn's Recv loop.
func (a *Agent) processUpdates(ctx context.Context, stream relay.RelayService_StateSyncClient) {
	for {
		select {
		case <-ctx.Done():
			return
		case u := <-a.updates:
			a.applyBridgeUpdate(stream, u)
		}
	}
}

// applyBridgeUpdate sends a RequestSync up to the relay when a device is
// added or removed (Google needs to re-poll SYNC to learn about it), or a
// ReportState when a supported device's state changes. Updates for a
// device kind translate.go doesn't support are silently skipped - most
// devices in a house aren't lights, and that's expected, not an error.
func (a *Agent) applyBridgeUpdate(stream relay.RelayService_StateSyncClient, u *api2.Update) {
	du := u.GetDeviceUpdate()
	if du == nil {
		return
	}

	switch u.Action {
	case api2.Update_ADDED, api2.Update_REMOVED:
		if err := a.send(stream, &relay.ClientRequest{
			RequestId: uuid.New().String(),
			Field:     &relay.ClientRequest_RequestSync{RequestSync: &relay.RequestSyncRequest{}},
		}); err != nil {
			a.logger.Error("unable to request sync", zap.Error(err))
		}
	case api2.Update_CHANGED:
		d := du.GetDevice()
		if d == nil {
			return
		}

		a.mu.Lock()
		unsupported := a.unsupportedDevices[d.GetId()]
		a.mu.Unlock()
		if unsupported {
			return
		}

		state, err := stateToAction(d)
		if err != nil {
			return
		}

		payload, err := json.Marshal(map[string]action.DeviceState{d.GetId(): state})
		if err != nil {
			a.logger.Error("unable to serialize device state", zap.String("device_id", d.GetId()), zap.Error(err))
			return
		}

		req := &relay.ReportStateRequest{Payload: payload}
		if notification, eventID, ok := a.deviceNotification(d); ok {
			notifPayload, err := json.Marshal(map[string]interface{}{d.GetId(): notification})
			if err != nil {
				a.logger.Error("unable to serialize device notification", zap.String("device_id", d.GetId()), zap.Error(err))
			} else {
				req.Notifications = notifPayload
				req.EventId = eventID
			}
		}

		if err := a.send(stream, &relay.ClientRequest{
			RequestId: uuid.New().String(),
			Field:     &relay.ClientRequest_ReportState{ReportState: req},
		}); err != nil {
			a.logger.Error("unable to report state", zap.String("device_id", d.GetId()), zap.Error(err))
		}
	}
}

// deviceNotification returns the proactive HomeGraph notification (if any) this update to d
// should carry alongside its ReportState - detectionNotification, buttonPressNotification and
// waterLeakNotification are the only sources right now, and no device kind translate.go supports
// can trigger more than one of them.
func (a *Agent) deviceNotification(d *device.Device) (notification map[string]interface{}, eventID string, ok bool) {
	if notification, eventID, ok = a.detectionNotification(d); ok {
		return notification, eventID, true
	}
	if notification, eventID, ok = a.buttonPressNotification(d); ok {
		return notification, eventID, true
	}
	return a.waterLeakNotification(d)
}

// detectionNotification builds an ObjectDetection notification for d if its
// Detection.state.visible set has gained an object (identified by its own event_id) this agent
// hasn't reported before. ObjectDetection carries no ongoing state of its own - no SYNC
// attributes, no QUERY/ReportState properties (see translate.go's package doc comment and
// cameraToAction) - so this is the only way a Camera's detections ever reach Google. priority 0
// is the only value Google's ObjectDetection trait currently accepts ("spoken announcement").
func (a *Agent) detectionNotification(d *device.Device) (notification map[string]interface{}, eventID string, ok bool) {
	cam := d.GetCamera()
	if cam == nil || len(cam.GetDetection().GetAttributes().GetLabels()) == 0 {
		return nil, "", false
	}

	visible := cam.GetDetection().GetState().GetVisible()
	seen := make(map[string]struct{}, len(visible))
	var newObjects []*trait.Detection_Object

	a.notifyMu.Lock()
	known := a.knownDetection[d.GetId()]
	for _, obj := range visible {
		seen[obj.GetEventId()] = struct{}{}
		if _, ok := known[obj.GetEventId()]; !ok {
			newObjects = append(newObjects, obj)
		}
	}
	a.knownDetection[d.GetId()] = seen
	a.notifyMu.Unlock()

	if len(newObjects) == 0 {
		return nil, "", false
	}

	// Google's ObjectDetection payload buckets objects by how confidently they're identified -
	// sub_label is the only identity signal Detection carries (e.g. a face match), so an object
	// with one counts as "named", one with just a label (e.g. "person") as "unfamiliar", and
	// anything with neither as "unclassified".
	var named []string
	var unfamiliar, unclassified int
	var latest time.Time
	for _, obj := range newObjects {
		switch {
		case obj.GetSubLabel() != "":
			named = append(named, obj.GetSubLabel())
		case obj.GetLabel() != "":
			unfamiliar++
		default:
			unclassified++
		}
		if firstSeen := obj.GetFirstSeen(); firstSeen != nil {
			if t := firstSeen.AsTime(); latest.IsZero() || t.After(latest) {
				latest = t
			}
		}
	}
	// Not every bridge sets first_seen (frigate's own FirstSeen can be its zero value) - fall
	// back to now rather than reporting the zero time if none of newObjects had one.
	if latest.IsZero() {
		latest = time.Now()
	}

	objects := map[string]interface{}{}
	if len(named) > 0 {
		objects["named"] = named
	}
	if unfamiliar > 0 {
		objects["unfamiliar"] = unfamiliar
	}
	if unclassified > 0 {
		objects["unclassified"] = unclassified
	}

	return map[string]interface{}{
		"ObjectDetection": map[string]interface{}{
			"priority":           0,
			"detectionTimestamp": latest.UnixMilli(),
			"objects":            objects,
		},
	}, newObjects[0].GetEventId(), true
}

// waterLeakNotification builds a SensorState/WaterLeak notification for d.GetSensor() if its
// water sensor has just transitioned to active (a leak). Only that direction is announced - the
// zero value of knownWaterLeak treats "never seen before" as "no leak", so a device that's
// already leaking the first time this agent sees it still gets one notification (better to
// over-notify once on startup than silently miss an existing leak). See sensorMeasurements in
// translate.go for WaterLeak's steady-state side, which is reported on every update regardless
// of direction.
func (a *Agent) waterLeakNotification(d *device.Device) (notification map[string]interface{}, eventID string, ok bool) {
	w := d.GetSensor().GetWater()
	if w == nil {
		return nil, "", false
	}

	active := w.GetIsActive()
	a.notifyMu.Lock()
	was := a.knownWaterLeak[d.GetId()]
	a.knownWaterLeak[d.GetId()] = active
	a.notifyMu.Unlock()

	if !active || was {
		return nil, "", false
	}

	return map[string]interface{}{
		"SensorState": map[string]interface{}{
			"priority":           0,
			"name":               "WaterLeak",
			"currentSensorState": "leak",
		},
	}, "", true
}

// buttonPressNotification builds an ObjectDetection notification for d if it's an admin-flagged
// doorbell button (Config.google_home_doorbell, see doorbellToAction in translate.go) whose
// Buttons.state.event_count has increased since the last update this agent saw. A press carries
// no identity to report, so objects is always {"unclassified": 1} - the closest approximation
// available, since Google documents no dedicated button-press notification shape (see
// doorbellToAction's doc comment). Whether this actually triggers Google's announced-after-a-
// doorbell-ring-chime behaviour without a camera present is untested.
//
// event_count resets to zero whenever the owning bridge restarts (Buttons.State's own doc
// comment), independent of this agent's own lifecycle - so the baseline is seeded from the first
// update this agent ever sees for d (no notification fires for it), rather than assumed to start
// at zero, to avoid firing a spurious notification on every googlehome-agentd redeploy. A count
// that drops below the stored baseline is treated the same way, as a silent resync rather than a
// press: there's no reliable way to tell a real post-restart press apart from the reset itself
// using event_count alone, and guessing wrong in the "is a press" direction here would mean
// spurious ringing on every agent restart, which is worse than occasionally missing a press that
// lands in that narrow window.
func (a *Agent) buttonPressNotification(d *device.Device) (notification map[string]interface{}, eventID string, ok bool) {
	if !d.GetConfig().GetGoogleHomeDoorbell() {
		return nil, "", false
	}
	b := d.GetSensor().GetButtons()
	if b == nil {
		return nil, "", false
	}

	count := b.GetState().GetEventCount()

	a.notifyMu.Lock()
	last, known := a.knownButtonEventCount[d.GetId()]
	a.knownButtonEventCount[d.GetId()] = count
	a.notifyMu.Unlock()

	if !known || count <= last {
		return nil, "", false
	}

	return map[string]interface{}{
		"ObjectDetection": map[string]interface{}{
			"priority":           0,
			"detectionTimestamp": b.GetState().GetLastActionTime().AsTime().UnixMilli(),
			"objects":            map[string]interface{}{"unclassified": 1},
		},
	}, fmt.Sprintf("%s-%d", d.GetId(), count), true
}

// processRelayRequests handles every SYNC/QUERY/EXECUTE/disconnect request
// googlehomed sends down, replying on the same stream, until it ends.
func (a *Agent) processRelayRequests(ctx context.Context, stream relay.RelayService_StateSyncClient) error {
	// Google re-syncs on request; ask once up front too, so this agent
	// restarting picks up any device changes it missed while it was down.
	if err := a.send(stream, &relay.ClientRequest{
		RequestId: uuid.New().String(),
		Field:     &relay.ClientRequest_RequestSync{RequestSync: &relay.RequestSyncRequest{}},
	}); err != nil {
		a.logger.Error("unable to request initial sync", zap.Error(err))
	}

	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		var sendErr error
		switch {
		case req.GetDisconnectRequest() != nil:
			return nil
		case req.GetSyncRequest() != nil:
			resp := a.processSyncRequest(ctx)
			sendErr = a.send(stream, &relay.ClientRequest{RequestId: req.RequestId, Field: &relay.ClientRequest_SyncResponse{SyncResponse: resp}})
		case req.GetQueryRequest() != nil:
			resp := a.processQueryRequest(ctx, req.GetQueryRequest())
			sendErr = a.send(stream, &relay.ClientRequest{RequestId: req.RequestId, Field: &relay.ClientRequest_QueryResponse{QueryResponse: resp}})
		case req.GetExecuteRequest() != nil:
			resp := a.processExecuteRequest(ctx, req.GetExecuteRequest())
			sendErr = a.send(stream, &relay.ClientRequest{RequestId: req.RequestId, Field: &relay.ClientRequest_ExecuteResponse{ExecuteResponse: resp}})
		case req.GetStartMediaSession() != nil:
			// Pulling WHEP + negotiating takes real time and has nothing
			// to do with this stream's other traffic - handle it on its
			// own goroutine (like processUpdates) rather than stalling
			// SYNC/QUERY/EXECUTE for every other device while it runs.
			// startMediaSession sends its own MediaSessionReady/
			// MediaSessionFailed reply (tagged with req.RequestId) once
			// it knows which.
			go a.startMediaSession(ctx, stream, req.RequestId, req.GetStartMediaSession())
			continue
		case req.GetStopMediaSession() != nil:
			a.stopMediaSession(req.GetStopMediaSession().GetSessionId())
			continue
		default:
			a.logger.Info("received unhandled relay request type")
			continue
		}
		if sendErr != nil {
			a.logger.Error("unable to send relay response", zap.String("request_id", req.RequestId), zap.Error(sendErr))
		}
	}
}

// houseServiceTimeout bounds roomNamesByDeviceID's ListRooms call - same
// value and reasoning as service/policy/housestate.rpcTimeout: without
// this, a wedged HouseService connection blocks processRelayRequests'
// single-threaded loop indefinitely (SYNC/QUERY/EXECUTE are all handled
// synchronously there - only StartMediaSession gets its own goroutine),
// stalling every other queued relay request behind it.
const houseServiceTimeout = 10 * time.Second

// roomNamesByDeviceID returns every linked device's room name, keyed by
// device ID, for SYNC to set action.Device.RoomHint with - the only way
// Google Home can distinguish two devices that otherwise share a display
// name (see Device.Config.Name - nothing else about a device's identity
// is shown in the Google Home UI). Returns an empty map, not an error, if
// houseCfg isn't configured at all (see the Agent struct's own doc
// comment) - a nil map here is just as safe to index as a populated one.
// One ListRooms call, not a ListDeviceLinks+GetRoom pair - a Room's
// response already embeds its full linked Device list server-side (see
// api/house.proto's Room.devices, populated by service/house.Service.
// ListRooms), the same precedent service/policy/housestate.Adapter.
// GetDeviceRoom's own doc comment documents for this exact lookup.
func (a *Agent) roomNamesByDeviceID(ctx context.Context) (map[string]string, error) {
	if a.houseCfg.Client == nil {
		return nil, nil
	}
	if a.houseCfg.BuildingID == "" {
		// main.go's own startup check already rejects this combination
		// today, but that invariant isn't enforced by this type itself -
		// a future caller (another cmd/*, a test, a main.go refactor)
		// could construct a HouseServiceConfig with a non-nil Client and
		// an empty BuildingID. Without this check, ListRooms would run
		// with BuildingId pointing at "", matching no real room, and
		// silently return zero rows with a nil error - RoomHint would
		// just never be set, forever, with nothing to indicate why.
		a.logger.Error("houseCfg.Client is set but BuildingID is empty - room hints disabled")
		return nil, nil
	}

	rpcCtx, cancel := context.WithTimeout(ctx, houseServiceTimeout)
	defer cancel()

	rooms, err := houseview.StreamAll(func(cb func(*api2.Room) error) error {
		stream, err := a.houseCfg.Client.ListRooms(rpcCtx, &api2.ListRoomsRequest{BuildingId: &a.houseCfg.BuildingID})
		if err != nil {
			return err
		}
		return houseview.RecvAll[*api2.Room](stream, cb)
	})
	if err != nil {
		return nil, fmt.Errorf("listing rooms: %w", err)
	}

	roomNameByDeviceID := map[string]string{}
	for _, room := range rooms {
		name := room.GetConfig().GetName()
		for _, d := range room.GetDevices() {
			roomNameByDeviceID[d.GetId()] = name
		}
	}
	return roomNameByDeviceID, nil
}

func (a *Agent) processSyncRequest(ctx context.Context) *relay.SyncResponse {
	client := a.bridgeConn.Client()
	if client == nil {
		return &relay.SyncResponse{ErrorDetails: "bridge connection not ready"}
	}

	listResp, err := client.ListDevices(ctx, &api2.ListDevicesRequest{})
	if err != nil {
		return &relay.SyncResponse{ErrorDetails: err.Error()}
	}

	// Best-effort: a lookup failure here shouldn't fail the whole SYNC,
	// it should just leave RoomHint unset for every device, same as it
	// would be with houseClient never configured at all.
	roomNameByDeviceID, err := a.roomNamesByDeviceID(ctx)
	if err != nil {
		a.logger.Error("unable to load device room hints", zap.Error(err))
	}

	var devices []*action.Device
	a.mu.Lock()
	for _, d := range listResp.GetDevices() {
		if !d.GetConfig().GetGoogleHomeVisible() && !d.GetConfig().GetGoogleHomeDoorbell() {
			// Not opted in (housed's DeviceConfigOverlay, see
			// Device.Config.google_home_visible's doc comment) - treated the
			// same as a device translate.go can't map at all, so it's
			// consistently excluded from both the SYNC response and
			// applyBridgeUpdate's ReportState path below. google_home_doorbell
			// alone also satisfies this gate - see its own doc comment for why.
			a.unsupportedDevices[d.GetId()] = true
			continue
		}
		ad, ok := deviceToAction(d)
		if !ok {
			a.unsupportedDevices[d.GetId()] = true
			continue
		}
		ad.RoomHint = roomNameByDeviceID[d.GetId()]
		delete(a.unsupportedDevices, d.GetId())
		devices = append(devices, ad)
	}
	a.mu.Unlock()

	payload, err := json.Marshal(devices)
	if err != nil {
		return &relay.SyncResponse{ErrorDetails: err.Error()}
	}
	return &relay.SyncResponse{Payload: payload}
}

func (a *Agent) processQueryRequest(ctx context.Context, req *relay.QueryRequest) *relay.QueryResponse {
	client := a.bridgeConn.Client()
	if client == nil {
		return &relay.QueryResponse{ErrorDetails: "bridge connection not ready"}
	}

	states := map[string]action.DeviceState{}
	for _, id := range req.GetDeviceIds() {
		d, err := client.GetDevice(ctx, &api2.GetDeviceRequest{Id: id})
		if err != nil {
			states[id] = action.NewDeviceState(false)
			continue
		}
		state, err := stateToAction(d)
		if err != nil {
			states[id] = action.NewDeviceState(false)
			continue
		}
		states[id] = state
	}

	payload, err := json.Marshal(states)
	if err != nil {
		return &relay.QueryResponse{ErrorDetails: err.Error()}
	}
	return &relay.QueryResponse{Payload: payload}
}

func (a *Agent) processExecuteRequest(ctx context.Context, req *relay.ExecuteRequest) *relay.ExecuteResponse {
	client := a.bridgeConn.Client()
	if client == nil {
		return &relay.ExecuteResponse{ErrorDetails: "bridge connection not ready"}
	}

	resp := &relay.ExecuteResponse{}
	for _, cmdGroup := range req.GetCommands() {
		var actionCmds []action.Command
		decodeFailed := false
		for _, ec := range cmdGroup.GetExecutionContext() {
			var cmd action.Command
			if err := json.Unmarshal(ec.GetPayload(), &cmd); err != nil {
				a.logger.Error("unable to deserialize command", zap.Error(err))
				decodeFailed = true
				continue
			}
			actionCmds = append(actionCmds, cmd)
		}

		// A command that failed to decode must not be silently dropped: with
		// actionCmds left short (or empty), executeOne's loop would just
		// apply whatever commands DID decode (or none at all) and then
		// report SUCCESS with the device's unchanged state - telling Google
		// the command worked when part or all of it never reached the
		// bridge.
		if decodeFailed {
			for _, deviceID := range cmdGroup.GetDeviceIds() {
				appendResult(resp, relay.ExecuteResponse_ERROR, deviceID, "commandInsertFailed")
			}
			continue
		}

		for _, deviceID := range cmdGroup.GetDeviceIds() {
			a.executeOne(ctx, client, deviceID, actionCmds, resp)
		}
	}
	return resp
}

// executeOne runs every command in cmds, in order, against deviceID and
// appends exactly one CommandResult to resp - SUCCESS (with the device's
// resulting state) if every command applied, OFFLINE if the device
// couldn't be found, or ERROR (with a Google-recognized errorCode) if a
// command isn't supported or the bridge rejected it.
func (a *Agent) executeOne(ctx context.Context, client api2.BridgeServiceClient, deviceID string, cmds []action.Command, resp *relay.ExecuteResponse) {
	cmdCtx, cancel := context.WithTimeout(ctx, executeCommandTimeout)
	defer cancel()

	d, err := client.GetDevice(cmdCtx, &api2.GetDeviceRequest{Id: deviceID})
	if err != nil {
		appendResult(resp, relay.ExecuteResponse_OFFLINE, deviceID, "")
		return
	}

	current := d
	for _, cmd := range cmds {
		cc, ok := buildCommand(current, deviceID, cmd)
		if !ok {
			appendResult(resp, relay.ExecuteResponse_ERROR, deviceID, "notSupported")
			return
		}
		cc.Origin = commandOrigin

		updated, err := client.ExecuteCommand(cmdCtx, cc)
		if err != nil {
			a.logger.Info("execute command failed", zap.String("device_id", deviceID), zap.Error(err))
			appendResult(resp, relay.ExecuteResponse_ERROR, deviceID, "commandInsertFailed")
			return
		}
		current = updated
	}

	state, err := stateToAction(current)
	if err != nil {
		appendResult(resp, relay.ExecuteResponse_ERROR, deviceID, "commandInsertFailed")
		return
	}
	payload, err := json.Marshal(state)
	if err != nil {
		appendResult(resp, relay.ExecuteResponse_ERROR, deviceID, "commandInsertFailed")
		return
	}
	resp.Results = append(resp.Results, &relay.ExecuteResponse_CommandResult{
		DeviceIds: []string{deviceID},
		Status:    relay.ExecuteResponse_SUCCESS,
		States:    payload,
	})
}

func appendResult(resp *relay.ExecuteResponse, status relay.ExecuteResponse_CommandStatus, deviceID, errCode string) {
	resp.Results = append(resp.Results, &relay.ExecuteResponse_CommandResult{
		DeviceIds: []string{deviceID},
		Status:    status,
		ErrorCode: errCode,
	})
}
