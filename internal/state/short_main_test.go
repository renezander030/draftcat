package state

import (
	"flag"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		storeSync = "OFF"
	}
	os.Exit(m.Run())
}
