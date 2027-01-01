package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// newTestDB opens a fresh in-memory database with migrations applied.
// MaxOpenConns is pinned to 1 - modernc.org/sqlite's :memory: database is
// per-connection, so a pooled second connection would see an empty schema.
func newTestDB(t *testing.T) *Database {
	t.Helper()

	sqlDB, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	d, err := NewDatabase(zaptest.NewLogger(t), sqlDB)
	require.NoError(t, err)
	return d
}

func createTestBuilding(t *testing.T, d *Database) *Building {
	t.Helper()
	b, err := d.CreateBuilding(context.Background(), &Building{Name: "Home", TZ: "America/Toronto"})
	require.NoError(t, err)
	return b
}

func createTestFloor(t *testing.T, d *Database, buildingID string) *Floor {
	t.Helper()
	f, err := d.CreateFloor(context.Background(), &Floor{BuildingID: buildingID, Name: "First Floor", SortOrder: 1})
	require.NoError(t, err)
	return f
}

func createTestRoom(t *testing.T, d *Database, floorID string) *Room {
	t.Helper()
	r, err := d.CreateRoom(context.Background(), &Room{FloorID: floorID, Name: "Kitchen", Type: Kitchen})
	require.NoError(t, err)
	return r
}

func TestBuilding_CreateGetUpdateDelete(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	assert.NotEmpty(t, b.ID)
	assert.NotEmpty(t, b.Version)

	got, err := d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "Home", got.Name)

	got.Name = "Cottage"
	updated, err := d.UpdateBuilding(ctx, got)
	require.NoError(t, err)
	assert.Equal(t, "Cottage", updated.Name)
	assert.NotEqual(t, b.Version, updated.Version)

	// Stale version is rejected.
	_, err = d.UpdateBuilding(ctx, &Building{ID: b.ID, Version: b.Version, Name: "Stale"})
	assert.ErrorIs(t, err, ErrVersionMismatch)

	// Unknown id is NotFound, not a version mismatch.
	_, err = d.UpdateBuilding(ctx, &Building{ID: "nope", Version: "v1", Name: "X"})
	assert.ErrorIs(t, err, ErrNotFound)

	// A delete against a stale version is rejected the same way an update is.
	err = d.DeleteBuilding(ctx, b.ID, b.Version)
	assert.ErrorIs(t, err, ErrVersionMismatch)

	require.NoError(t, d.DeleteBuilding(ctx, b.ID, updated.Version))

	got, err = d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestBuilding_AvailableModesAndSetMode(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b, err := d.CreateBuilding(ctx, &Building{Name: "Home", AvailableModes: []string{"home", "away", "vacation"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"home", "away", "vacation"}, b.AvailableModes)
	assert.Empty(t, b.Mode, "mode always starts unset, regardless of what CreateBuilding was given")

	updated, err := d.SetBuildingMode(ctx, b.ID, "away")
	require.NoError(t, err)
	assert.Equal(t, "away", updated.Mode)
	// Config (including available_modes) and version are untouched by a mode
	// change - it isn't guarded by Building.version.
	assert.Equal(t, []string{"home", "away", "vacation"}, updated.AvailableModes)
	assert.Equal(t, b.Version, updated.Version)

	got, err := d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, "away", got.Mode)

	// Clearing the mode and an unknown building id both work as documented.
	cleared, err := d.SetBuildingMode(ctx, b.ID, "")
	require.NoError(t, err)
	assert.Empty(t, cleared.Mode)

	_, err = d.SetBuildingMode(ctx, "nope", "home")
	assert.ErrorIs(t, err, ErrNotFound)

	// UpdateBuilding replaces available_modes wholesale, like every other
	// Config field, and otherwise leaves Mode untouched - here it's already
	// "" so there's nothing to invalidate (see
	// TestBuilding_UpdateAvailableModesClearsInvalidatedMode for the case
	// where shrinking available_modes invalidates a mode that's actually
	// set).
	got.AvailableModes = nil
	replaced, err := d.UpdateBuilding(ctx, got)
	require.NoError(t, err)
	assert.Empty(t, replaced.AvailableModes)
	assert.Empty(t, replaced.Mode)
}

// TestBuilding_UpdateAvailableModesClearsInvalidatedMode guards against a
// real bug caught in review: shrinking available_modes out from under a
// building's current mode must clear Mode rather than leave it set to a
// value no longer in available_modes, which would violate
// Building.State.mode's documented invariant (api/house.proto: "one of
// Config.available_modes, or \"\" if never set").
func TestBuilding_UpdateAvailableModesClearsInvalidatedMode(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b, err := d.CreateBuilding(ctx, &Building{Name: "Home", AvailableModes: []string{"home", "away"}})
	require.NoError(t, err)

	_, err = d.SetBuildingMode(ctx, b.ID, "away")
	require.NoError(t, err)

	got, err := d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	got.AvailableModes = []string{"home"}

	updated, err := d.UpdateBuilding(ctx, got)
	require.NoError(t, err)
	assert.Equal(t, []string{"home"}, updated.AvailableModes)
	assert.Empty(t, updated.Mode, "mode must be cleared once it's no longer in available_modes")

	persisted, err := d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	assert.Empty(t, persisted.Mode, "the clear must actually be persisted, not just reflected on the return value")

	// A mode that's still valid after the shrink is left alone.
	_, err = d.SetBuildingMode(ctx, b.ID, "home")
	require.NoError(t, err)
	got, err = d.GetBuilding(ctx, b.ID)
	require.NoError(t, err)
	got.AvailableModes = []string{"home"}

	updated, err = d.UpdateBuilding(ctx, got)
	require.NoError(t, err)
	assert.Equal(t, "home", updated.Mode)
}

func TestBuilding_DeleteBlockedByFloor(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	createTestFloor(t, d, b.ID)

	err := d.DeleteBuilding(ctx, b.ID, b.Version)
	assert.ErrorIs(t, err, ErrHasChildren)
}

// TestBuilding_DeleteBlockedByLegacyFloorlessRoom simulates a room created
// before migration 000003_add_floors_and_versions, which has floor_id NULL
// but still carries building_id directly (see scanRoom) - such a room isn't
// reachable through the floor table, so DeleteBuilding must check for it
// separately.
func TestBuilding_DeleteBlockedByLegacyFloorlessRoom(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)

	_, err := d.db.ExecContext(ctx, "INSERT INTO room (id, building_id, floor_id, name, type, version) VALUES (?, ?, NULL, ?, ?, ?)",
		"legacy-room", b.ID, "Attic", Unspecified, "1")
	require.NoError(t, err)

	err = d.DeleteBuilding(ctx, b.ID, b.Version)
	assert.ErrorIs(t, err, ErrHasChildren)
}

func TestFloor_CreateGetListUpdateDelete(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)

	f2, err := d.CreateFloor(ctx, &Floor{BuildingID: b.ID, Name: "Second Floor", SortOrder: 2})
	require.NoError(t, err)
	f1, err := d.CreateFloor(ctx, &Floor{BuildingID: b.ID, Name: "First Floor", SortOrder: 1})
	require.NoError(t, err)

	got, err := d.GetFloor(ctx, f1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "First Floor", got.Name)

	floors, err := d.ListFloors(ctx, b.ID)
	require.NoError(t, err)
	require.Len(t, floors, 2)
	// Ordered by sort_order, regardless of creation order.
	assert.Equal(t, f1.ID, floors[0].ID)
	assert.Equal(t, f2.ID, floors[1].ID)

	assert.False(t, got.Exterior, "floors default to interior")

	f1.Name = "Ground Floor"
	f1.Exterior = true
	updated, err := d.UpdateFloor(ctx, f1)
	require.NoError(t, err)
	assert.Equal(t, "Ground Floor", updated.Name)
	got, err = d.GetFloor(ctx, f1.ID)
	require.NoError(t, err)
	assert.True(t, got.Exterior, "exterior flag round-trips through update")

	_, err = d.UpdateFloor(ctx, &Floor{ID: f1.ID, Version: "stale", Name: "X"})
	assert.ErrorIs(t, err, ErrVersionMismatch)

	// A delete against a stale version is rejected the same way an update is.
	err = d.DeleteFloor(ctx, f2.ID, "stale")
	assert.ErrorIs(t, err, ErrVersionMismatch)

	require.NoError(t, d.DeleteFloor(ctx, f2.ID, f2.Version))
	floors, err = d.ListFloors(ctx, b.ID)
	require.NoError(t, err)
	assert.Len(t, floors, 1)
}

func TestFloor_CreateUnknownBuildingIsNotFound(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	_, err := d.CreateFloor(ctx, &Floor{BuildingID: "does-not-exist", Name: "Ghost Floor"})
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFloor_DeleteBlockedByRoom(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)
	createTestRoom(t, d, f.ID)

	err := d.DeleteFloor(ctx, f.ID, f.Version)
	assert.ErrorIs(t, err, ErrHasChildren)
}

func TestRoom_CreateDerivesBuildingIDFromFloor(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)

	r, err := d.CreateRoom(ctx, &Room{FloorID: f.ID, Name: "Kitchen", Type: Kitchen})
	require.NoError(t, err)
	assert.Equal(t, b.ID, r.BuildingID)
	assert.NotEmpty(t, r.Version)

	_, err = d.CreateRoom(ctx, &Room{FloorID: "does-not-exist", Name: "Ghost Room"})
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestRoom_AggregationRoundTrips(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)

	// No override configured: Aggregation comes back nil, not a zero-valued
	// struct - see columnsToAggregation.
	r, err := d.CreateRoom(ctx, &Room{FloorID: f.ID, Name: "Kitchen", Type: Kitchen})
	require.NoError(t, err)
	assert.Nil(t, r.Aggregation)

	got, err := d.GetRoom(ctx, r.ID)
	require.NoError(t, err)
	assert.Nil(t, got.Aggregation)

	// An explicit override round-trips, including a field deliberately left
	// at AggregationUnspecified.
	r.Aggregation = &AggregationConfig{
		OccupancyStrategy: AggregationAny,
		PowerStrategy:     AggregationSum,
	}
	updated, err := d.UpdateRoom(ctx, r)
	require.NoError(t, err)
	require.NotNil(t, updated.Aggregation)
	assert.Equal(t, AggregationAny, updated.Aggregation.OccupancyStrategy)
	assert.Equal(t, AggregationUnspecified, updated.Aggregation.TemperatureStrategy)
	assert.Equal(t, AggregationSum, updated.Aggregation.PowerStrategy)

	got, err = d.GetRoom(ctx, r.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Aggregation)
	assert.Equal(t, *updated.Aggregation, *got.Aggregation)
}

func TestRoom_GetListUpdateDelete(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f1 := createTestFloor(t, d, b.ID)
	f2, err := d.CreateFloor(ctx, &Floor{BuildingID: b.ID, Name: "Second Floor", SortOrder: 2})
	require.NoError(t, err)

	r1 := createTestRoom(t, d, f1.ID)
	r2, err := d.CreateRoom(ctx, &Room{FloorID: f2.ID, Name: "Bedroom", Type: Bedroom})
	require.NoError(t, err)

	got, err := d.GetRoom(ctx, r1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "Kitchen", got.Name)

	// Scoped to one floor.
	rooms, err := d.ListRooms(ctx, nil, &f1.ID)
	require.NoError(t, err)
	require.Len(t, rooms, 1)
	assert.Equal(t, r1.ID, rooms[0].ID)

	// All rooms across every floor of the building.
	rooms, err = d.ListRooms(ctx, &b.ID, nil)
	require.NoError(t, err)
	assert.Len(t, rooms, 2)

	r1.Name = "Kitchenette"
	updated, err := d.UpdateRoom(ctx, r1)
	require.NoError(t, err)
	assert.Equal(t, "Kitchenette", updated.Name)

	_, err = d.UpdateRoom(ctx, &Room{ID: r1.ID, Version: "stale", Name: "X"})
	assert.ErrorIs(t, err, ErrVersionMismatch)

	// A delete against a stale version is rejected the same way an update is.
	err = d.DeleteRoom(ctx, r2.ID, "stale")
	assert.ErrorIs(t, err, ErrVersionMismatch)

	require.NoError(t, d.DeleteRoom(ctx, r2.ID, r2.Version))
	rooms, err = d.ListRooms(ctx, &b.ID, nil)
	require.NoError(t, err)
	assert.Len(t, rooms, 1)
}

func TestRoom_DeleteBlockedByLinkedDevice(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)
	r := createTestRoom(t, d, f.ID)

	_, _, err := d.LinkDevice(ctx, "device-1", r.ID, "")
	require.NoError(t, err)

	err = d.DeleteRoom(ctx, r.ID, r.Version)
	assert.ErrorIs(t, err, ErrHasChildren)
}

func TestLinkDevice_UpsertReportsPreviousRoom(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)
	roomA := createTestRoom(t, d, f.ID)
	roomB, err := d.CreateRoom(ctx, &Room{FloorID: f.ID, Name: "Office", Type: Office})
	require.NoError(t, err)

	// First link has nothing to protect against - empty expectedVersion.
	link, prev, err := d.LinkDevice(ctx, "device-1", roomA.ID, "")
	require.NoError(t, err)
	assert.Equal(t, roomA.ID, link.RoomID)
	assert.NotEmpty(t, link.Version)
	assert.Nil(t, prev)

	// Moving the device is a single upsert call.
	link, prev, err = d.LinkDevice(ctx, "device-1", roomB.ID, link.Version)
	require.NoError(t, err)
	assert.Equal(t, roomB.ID, link.RoomID)
	require.NotNil(t, prev)
	assert.Equal(t, roomA.ID, *prev)

	require.NoError(t, d.UnlinkDevice(ctx, "device-1"))

	// Re-linking after an unlink has no previous room.
	_, prev, err = d.LinkDevice(ctx, "device-1", roomA.ID, "")
	require.NoError(t, err)
	assert.Nil(t, prev)
}

func TestLinkDevice_StaleVersionIsRejected(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b := createTestBuilding(t, d)
	f := createTestFloor(t, d, b.ID)
	roomA := createTestRoom(t, d, f.ID)
	roomB, err := d.CreateRoom(ctx, &Room{FloorID: f.ID, Name: "Office", Type: Office})
	require.NoError(t, err)

	link, _, err := d.LinkDevice(ctx, "device-1", roomA.ID, "")
	require.NoError(t, err)

	// A stale version is rejected, same as UpdateRoom/DeleteRoom.
	_, _, err = d.LinkDevice(ctx, "device-1", roomB.ID, "stale")
	assert.ErrorIs(t, err, ErrVersionMismatch)

	// The device stayed in its original room - the rejected write never applied.
	links, err := d.ListDeviceLinks(ctx, nil, nil, new("device-1"))
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, roomA.ID, links[0].RoomID)
	assert.Equal(t, link.Version, links[0].Version)

	// The current version is accepted.
	link, _, err = d.LinkDevice(ctx, "device-1", roomB.ID, link.Version)
	require.NoError(t, err)
	assert.Equal(t, roomB.ID, link.RoomID)
}

func TestListDeviceLinks_Filters(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	b1 := createTestBuilding(t, d)
	f1 := createTestFloor(t, d, b1.ID)
	room1 := createTestRoom(t, d, f1.ID)

	b2, err := d.CreateBuilding(ctx, &Building{Name: "Other Building"})
	require.NoError(t, err)
	f2 := createTestFloor(t, d, b2.ID)
	room2 := createTestRoom(t, d, f2.ID)

	_, _, err = d.LinkDevice(ctx, "device-1", room1.ID, "")
	require.NoError(t, err)
	_, _, err = d.LinkDevice(ctx, "device-2", room1.ID, "")
	require.NoError(t, err)
	_, _, err = d.LinkDevice(ctx, "device-3", room2.ID, "")
	require.NoError(t, err)

	all, err := d.ListDeviceLinks(ctx, nil, nil, nil)
	require.NoError(t, err)
	assert.Len(t, all, 3)

	byBuilding, err := d.ListDeviceLinks(ctx, &b1.ID, nil, nil)
	require.NoError(t, err)
	assert.Len(t, byBuilding, 2)

	byRoom, err := d.ListDeviceLinks(ctx, nil, &room2.ID, nil)
	require.NoError(t, err)
	require.Len(t, byRoom, 1)
	assert.Equal(t, "device-3", byRoom[0].ID)

	deviceID := "device-1"
	byDevice, err := d.ListDeviceLinks(ctx, nil, nil, &deviceID)
	require.NoError(t, err)
	require.Len(t, byDevice, 1)
	assert.Equal(t, room1.ID, byDevice[0].RoomID)
}

func TestDeviceConfig_PresenceTrackedRoundTrips(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// A fresh row defaults to untracked.
	_, err := d.SetDeviceConfig(ctx, DeviceConfig{ID: "phone", Name: "Pixel"})
	require.NoError(t, err)
	got, err := d.GetDeviceConfig(ctx, "phone")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.False(t, got.PresenceTracked)

	_, err = d.SetDeviceConfig(ctx, DeviceConfig{ID: "phone", Name: "Pixel", PresenceTracked: true})
	require.NoError(t, err)

	got, err = d.GetDeviceConfig(ctx, "phone")
	require.NoError(t, err)
	assert.True(t, got.PresenceTracked)

	all, err := d.ListDeviceConfigs(ctx)
	require.NoError(t, err)
	assert.True(t, all["phone"].PresenceTracked)
}

func TestDeviceConfig_GoogleHomeDoorbellRoundTrips(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	_, err := d.SetDeviceConfig(ctx, DeviceConfig{ID: "button1", Name: "Porch Button"})
	require.NoError(t, err)
	got, err := d.GetDeviceConfig(ctx, "button1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.False(t, got.GoogleHomeDoorbell)

	_, err = d.SetDeviceConfig(ctx, DeviceConfig{ID: "button1", Name: "Porch Button", GoogleHomeDoorbell: true})
	require.NoError(t, err)

	got, err = d.GetDeviceConfig(ctx, "button1")
	require.NoError(t, err)
	assert.True(t, got.GoogleHomeDoorbell)

	all, err := d.ListDeviceConfigs(ctx)
	require.NoError(t, err)
	assert.True(t, all["button1"].GoogleHomeDoorbell)
}
