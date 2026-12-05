package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	omapi "github.com/rmrobinson/omada/api"
)

func TestOmClientInfoToDevice_LastSeenIsMilliseconds(t *testing.T) {
	mac := "EE-F5-7F-0E-4C-BE"
	// A value captured from a real Omada controller: milliseconds since the epoch.
	lastSeenMs := int64(1796502751427)

	d := omClientInfoToDevice(&omapi.ClientInfo{Mac: &mac, LastSeen: &lastSeenMs})
	require.NotNil(t, d)
	require.NotNil(t, d.GetLastSeen())

	got := d.GetLastSeen().AsTime()
	assert.Equal(t, time.UnixMilli(lastSeenMs).UTC(), got)
	// Read as seconds this would land tens of thousands of years out.
	assert.Equal(t, 2026, got.Year())
}

func TestOmClientInfoToDevice_NoLastSeenLeavesItUnset(t *testing.T) {
	mac := "EE-F5-7F-0E-4C-BE"
	d := omClientInfoToDevice(&omapi.ClientInfo{Mac: &mac})
	require.NotNil(t, d)
	assert.Nil(t, d.GetLastSeen())
}

func TestOmClientInfoToDevice_NoMacIsSkipped(t *testing.T) {
	assert.Nil(t, omClientInfoToDevice(&omapi.ClientInfo{}))
}
