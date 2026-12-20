package main

import (
	"flag"
	"os"
	"testing"

	statestore "github.com/renezander030/draftcat/internal/state"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		statestore.SkipFsyncInShortTests()
	}
	os.Exit(m.Run())
}
