package node

import (
	"context"
	"math"
	"testing"

	"github.com/ipfs/go-datastore"
	"github.com/ipfs/kubo/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestDatastore returns a fresh in-memory datastore for unique-count
// persistence tests. Tests are single-goroutine so no sync wrapper is
// needed.
func newTestDatastore() datastore.Datastore {
	return datastore.NewMapDatastore()
}

func TestReadLastUniqueCount_emptyReturnsZero(t *testing.T) {
	ds := newTestDatastore()

	// A fresh datastore has no persisted count. The reader treats this
	// as "no previous cycle data available" and returns 0, which the
	// caller falls back to DefaultBloomInitialCapacity for.
	got := readLastUniqueCount(ds)
	assert.Equal(t, uint64(0), got)
}

func TestPersistAndReadUniqueCount_roundTrip(t *testing.T) {
	tests := []struct {
		name  string
		count uint64
	}{
		{"zero", 0},
		{"one", 1},
		{"small", 1_000},
		{"million", 1_000_000},
		{"billion", 1_000_000_000},
		{"max uint64", math.MaxUint64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newTestDatastore()
			persistUniqueCount(ds, tt.count)
			got := readLastUniqueCount(ds)
			assert.Equal(t, tt.count, got)
		})
	}
}

func TestPersistUniqueCount_overwriteReplacesPreviousValue(t *testing.T) {
	ds := newTestDatastore()

	// Each reprovide cycle persists a new count, overwriting the
	// previous one. The reader must return the most recent value.
	persistUniqueCount(ds, 1_000)
	persistUniqueCount(ds, 2_000_000)
	persistUniqueCount(ds, 42)

	got := readLastUniqueCount(ds)
	assert.Equal(t, uint64(42), got)
}

func TestReadLastUniqueCount_corruptLengthReturnsZero(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
	}{
		{"empty bytes", []byte{}},
		{"too short (4 bytes)", []byte{0x01, 0x02, 0x03, 0x04}},
		{"too long (16 bytes)", make([]byte, 16)},
		{"single byte", []byte{0xFF}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newTestDatastore()
			// Write malformed bytes directly under the persistence key
			// to simulate a corrupt or truncated entry.
			err := ds.Put(context.Background(), datastore.NewKey(reprovideLastUniqueCountKey), tt.raw)
			require.NoError(t, err)

			// The reader rejects anything that is not exactly 8 bytes
			// and falls back to 0 instead of panicking on a short read.
			got := readLastUniqueCount(ds)
			assert.Equal(t, uint64(0), got)
		})
	}
}

// TestHasDHTClient pins the provider selection decision against the "dhtc"
// dependency that BaseRouting actually provides. Routing.Type=custom builds a
// routing.Composer, which never exposes a dual DHT, so the sweep provider must
// not be selected even when Routing.Routers lists DHT routers. Selecting it
// there yields a NoopProvider and silently drops every provide (#11482).
func TestHasDHTClient(t *testing.T) {
	httpRouter := config.RouterParser{Router: config.Router{
		Type:       config.RouterTypeHTTP,
		Parameters: &config.HTTPRouterParams{Endpoint: "http://127.0.0.1:1234"},
	}}
	dhtRouter := config.RouterParser{Router: config.Router{
		Type:       config.RouterTypeDHT,
		Parameters: &config.DHTRouterParams{Mode: config.DHTModeClient},
	}}
	// A parallel composite that reaches a DHT router through a child. The old
	// implementation walked these children and answered true for custom
	// routing, which is exactly the misdetection this test guards.
	parallelWithDHT := config.RouterParser{Router: config.Router{
		Type: config.RouterTypeParallel,
		Parameters: &config.ComposableRouterParams{
			Routers: []config.ConfigRouter{{RouterName: "dht"}},
		},
	}}

	tests := []struct {
		name    string
		routing config.Routing
		want    bool
	}{
		{"unset defaults to auto", config.Routing{}, true},
		{"auto", config.Routing{Type: config.NewOptionalString("auto")}, true},
		{"autoclient", config.Routing{Type: config.NewOptionalString("autoclient")}, true},
		{"dht", config.Routing{Type: config.NewOptionalString("dht")}, true},
		{"dhtclient", config.Routing{Type: config.NewOptionalString("dhtclient")}, true},
		{"dhtserver", config.Routing{Type: config.NewOptionalString("dhtserver")}, true},
		{"none", config.Routing{Type: config.NewOptionalString("none")}, false},
		{"delegated", config.Routing{Type: config.NewOptionalString("delegated")}, false},
		{
			name: "custom with HTTP router only",
			routing: config.Routing{
				Type:    config.NewOptionalString("custom"),
				Routers: config.Routers{"http": httpRouter},
			},
			want: false,
		},
		{
			name: "custom with a DHT router",
			routing: config.Routing{
				Type:    config.NewOptionalString("custom"),
				Routers: config.Routers{"http": httpRouter, "dht": dhtRouter},
			},
			want: false,
		},
		{
			name: "custom with a DHT router behind a parallel composite",
			routing: config.Routing{
				Type:    config.NewOptionalString("custom"),
				Routers: config.Routers{"dht": dhtRouter, "parallel": parallelWithDHT},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Routing: tt.routing}
			assert.Equal(t, tt.want, hasDHTClient(cfg))
		})
	}
}
