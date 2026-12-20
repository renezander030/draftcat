package main

import (
	"flag"
	"os"
	"testing"
	_ "unsafe" // go:linkname

	_ "github.com/renezander030/draftcat/internal/state"
)

// stateStoreSync is internal/state's unexported storeSync. Only this test
// binary reaches it; the engine has no way to change it.
//
//go:linkname stateStoreSync github.com/renezander030/draftcat/internal/state.storeSync
var stateStoreSync string

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		stateStoreSync = "OFF"
	}
	os.Exit(m.Run())
}
