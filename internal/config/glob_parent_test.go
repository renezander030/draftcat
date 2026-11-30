package config

import "testing"

func TestGlobRefusesParentSegments(t *testing.T) {
	for _, pattern := range []string{"/work/repo/*/n.md", "/work/repo/?./n.md", "/work/repo/[.][.]/n.md", "/work/repo/**/n.md"} {
		for _, value := range []string{"/work/repo/../n.md", `/work/repo/..\n.md`} {
			if ok, err := MatchGlob(pattern, value); ok || err != nil {
				t.Errorf("MatchGlob(%q, %q) = %v, %v; want refusal", pattern, value, ok, err)
			}
		}
	}
	if ok, err := MatchGlob("/work/repo/*/n.md", "/work/repo/src/n.md"); !ok || err != nil {
		t.Fatalf("ordinary path refused: %v, %v", ok, err)
	}
}
