package main

import "testing"

func TestChangedBookVersionSuppressesDuplicateReplayState(t *testing.T) {
	last := map[string]int64{"bybit": -1}
	if !changedBookVersion(last, "bybit", 1) {
		t.Fatal("first version must be applied")
	}
	if changedBookVersion(last, "bybit", 1) {
		t.Fatal("duplicate version must be suppressed")
	}
	if !changedBookVersion(last, "bybit", 2) {
		t.Fatal("new version must be applied")
	}
}
