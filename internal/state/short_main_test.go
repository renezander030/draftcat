package state

import (
	"flag"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		SkipFsyncInShortTests()
	}
	os.Exit(m.Run())
}
