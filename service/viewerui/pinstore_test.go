package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rmrobinson/house/service/lib/configutil"
)

func all(string) bool { return true }

func TestPinStoreSeedDropsBlanksAndDuplicatesKeepingOrder(t *testing.T) {
	p := newPinStore([]string{"b", "", "a", "b", "c"}, nil)
	assert.Equal(t, []string{"b", "a", "c"}, p.IDs())
	assert.True(t, p.Has("a"))
	assert.False(t, p.Has(""))
}

func TestPinStorePinAndUnpinAreIdempotent(t *testing.T) {
	p := newPinStore(nil, nil)
	require.NoError(t, p.Pin("a"))
	require.NoError(t, p.Pin("b"))
	require.NoError(t, p.Pin("a"))
	assert.Equal(t, []string{"a", "b"}, p.IDs())

	require.NoError(t, p.Unpin("a"))
	require.NoError(t, p.Unpin("a"))
	require.NoError(t, p.Unpin("never-pinned"))
	assert.Equal(t, []string{"b"}, p.IDs())
}

func TestPinStoreIDsIsACopy(t *testing.T) {
	p := newPinStore([]string{"a", "b"}, nil)
	ids := p.IDs()
	ids[0] = "mutated"
	assert.Equal(t, []string{"a", "b"}, p.IDs())
}

func TestPinStoreMove(t *testing.T) {
	p := newPinStore([]string{"a", "b", "c"}, nil)

	require.NoError(t, p.Move("b", true, all))
	assert.Equal(t, []string{"b", "a", "c"}, p.IDs())
	require.NoError(t, p.Move("b", true, all), "the first item can't go up: a no-op, not an error")
	assert.Equal(t, []string{"b", "a", "c"}, p.IDs())

	require.NoError(t, p.Move("b", false, all))
	require.NoError(t, p.Move("b", false, all))
	assert.Equal(t, []string{"a", "c", "b"}, p.IDs())
	require.NoError(t, p.Move("b", false, all), "the last item can't go down")
	assert.Equal(t, []string{"a", "c", "b"}, p.IDs())

	assert.ErrorIs(t, p.Move("nope", true, all), errNotPinned)
}

func TestPinStoreMoveStepsOverPinsThatAreNotOnScreen(t *testing.T) {
	p := newPinStore([]string{"a", "gone", "b"}, nil)
	visible := func(id string) bool { return id != "gone" }

	require.NoError(t, p.Move("b", true, visible))
	assert.Equal(t, []string{"b", "gone", "a"}, p.IDs(), "b swaps with a, the visible neighbour, not with the hidden pin")

	require.NoError(t, p.Move("b", true, visible), "nothing visible above: no-op")
	assert.Equal(t, []string{"b", "gone", "a"}, p.IDs())
}

func TestPinStorePersistsEveryChangeAndRollsBackOnFailure(t *testing.T) {
	var saved [][]string
	fail := false
	p := newPinStore([]string{"a"}, func(ids []string) error {
		if fail {
			return errors.New("disk full")
		}
		saved = append(saved, ids)
		return nil
	})

	require.NoError(t, p.Pin("b"))
	require.NoError(t, p.Move("b", true, all))
	require.NoError(t, p.Unpin("a"))
	assert.Equal(t, [][]string{{"a", "b"}, {"b", "a"}, {"b"}}, saved, "the whole list is written each time")

	fail = true
	assert.Error(t, p.Pin("c"))
	assert.Error(t, p.Unpin("b"))
	assert.Equal(t, []string{"b"}, p.IDs(), "a change that can't be saved is not applied")
	assert.False(t, p.Has("c"))
}

func TestPinStoreConcurrentChanges(t *testing.T) {
	var mu sync.Mutex
	var last []string
	p := newPinStore(nil, func(ids []string) error {
		mu.Lock()
		defer mu.Unlock()
		last = ids
		return nil
	})

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("d%d", i)
			_ = p.Pin(id)
			_ = p.Move(id, i%2 == 0, all)
			_ = p.Has(id)
			_ = p.IDs()
		}()
	}
	wg.Wait()

	assert.Len(t, p.IDs(), 50)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, p.IDs(), last, "the file always ends up matching memory")
}

// The real persist path: PersistValue patches one key and must leave the rest
// of the file - including a !secret reference - exactly as it was, and never
// write the resolved secret into it.
func TestPinsPersistToConfigWithoutTouchingSecrets(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "viewerui.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("viewerui:\n  listen_port: 8081\n  door_pin_hash: !secret door_pin_hash\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "viewerui.secrets.yaml"), []byte("door_pin_hash: hunter2hash\n"), 0o600))

	p := newPinStore(nil, func(ids []string) error { return configutil.PersistValue(cfg, pinKey, ids) })
	require.NoError(t, p.Pin("lamp"))
	require.NoError(t, p.Pin("zwave:7"))
	require.NoError(t, p.Move("zwave:7", true, all))

	raw, err := os.ReadFile(cfg)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "!secret door_pin_hash")
	assert.NotContains(t, string(raw), "hunter2hash", "the resolved secret must never land in the tracked file")
	assert.Contains(t, string(raw), "listen_port: 8081")

	// A restart reads the same order back, and the secret still resolves.
	resolved, err := configutil.ResolveSecrets(cfg)
	require.NoError(t, err)
	v := viper.New()
	v.SetConfigType("yaml")
	require.NoError(t, v.ReadConfig(bytesReader(resolved)))
	assert.Equal(t, []string{"zwave:7", "lamp"}, v.GetStringSlice(pinKey))
	assert.Equal(t, "hunter2hash", v.GetString("viewerui.door_pin_hash"))
	assert.Equal(t, []string{"zwave:7", "lamp"}, newPinStore(v.GetStringSlice(pinKey), nil).IDs())

	// Emptying the list is written as an empty list, not dropped.
	require.NoError(t, p.Unpin("lamp"))
	require.NoError(t, p.Unpin("zwave:7"))
	resolved, err = configutil.ResolveSecrets(cfg)
	require.NoError(t, err)
	v = viper.New()
	v.SetConfigType("yaml")
	require.NoError(t, v.ReadConfig(bytesReader(resolved)))
	assert.Empty(t, v.GetStringSlice(pinKey))
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
