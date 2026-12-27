package state

import (
	"flag"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		SkipFsyncForShortTests()
	}
	os.Exit(m.Run())
}
