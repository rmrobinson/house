package main

import (
	"errors"
	"slices"
	"sync"
)

// errNotPinned is returned by Move for a device that isn't pinned.
var errNotPinned = errors.New("device is not pinned")

// pinKey is where the pinned device IDs live in viewerui.yaml.
const pinKey = "viewerui.pinned_devices"

// pinStore is the ordered list of devices pinned to the overview. The
// in-memory list is the source of truth while the process runs; every change
// is written through persist (the config file, see main.go) so it survives a
// restart. A change that can't be persisted is not applied, so what's shown
// is always what a restart would bring back.
//
// Pins are global to this viewerui: there is no user identity to key them on,
// so every phone and tablet sees the same set in the same order.
type pinStore struct {
	mu  sync.Mutex
	ids []string
	// persist writes the whole list. Nil keeps pins in memory only.
	persist func(ids []string) error
}

// newPinStore seeds the store from the configured list, dropping blanks and
// duplicates but keeping order.
func newPinStore(initial []string, persist func([]string) error) *pinStore {
	p := &pinStore{persist: persist, ids: []string{}}
	for _, id := range initial {
		if id != "" && !slices.Contains(p.ids, id) {
			p.ids = append(p.ids, id)
		}
	}
	return p
}

// IDs returns a copy of the pinned IDs in display order.
func (p *pinStore) IDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ids)
}

// Has reports whether id is pinned.
func (p *pinStore) Has(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.ids, id)
}

// Pin appends id; pinning an already pinned device is a no-op.
func (p *pinStore) Pin(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slices.Contains(p.ids, id) {
		return nil
	}
	return p.apply(append(slices.Clone(p.ids), id))
}

// Unpin removes id; unpinning a device that isn't pinned is a no-op.
func (p *pinStore) Unpin(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.ids, id)
	if i < 0 {
		return nil
	}
	return p.apply(slices.Delete(slices.Clone(p.ids), i, i+1))
}

// Move swaps id with its nearest neighbour above (up) or below. visible says
// which pinned IDs are actually on screen: a pin whose device has gone away
// is kept in the list (a bridge outage shouldn't forget it) but is stepped
// over, so a press always moves the row the viewer sees. Moving the first
// item up or the last down does nothing.
func (p *pinStore) Move(id string, up bool, visible func(string) bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.ids, id)
	if i < 0 {
		return errNotPinned
	}
	step := 1
	if up {
		step = -1
	}
	j := i + step
	for j >= 0 && j < len(p.ids) && visible != nil && !visible(p.ids[j]) {
		j += step
	}
	if j < 0 || j >= len(p.ids) {
		return nil
	}
	next := slices.Clone(p.ids)
	next[i], next[j] = next[j], next[i]
	return p.apply(next)
}

// apply persists next and, only if that worked, makes it current. Caller
// holds p.mu, which also keeps file writes in the same order as the changes.
func (p *pinStore) apply(next []string) error {
	if p.persist != nil {
		if err := p.persist(slices.Clone(next)); err != nil {
			return err
		}
	}
	p.ids = next
	return nil
}
