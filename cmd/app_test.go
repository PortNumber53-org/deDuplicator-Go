package cmd

import "testing"

// The update command parses flags["update"]. A missing entry used to crash the
// command with a nil pointer dereference before it read any input.
func TestFlagSetsIncludeUpdate(t *testing.T) {
	sets := CreateFlagSets("1.0.0")
	if sets["update"] == nil {
		t.Fatal("flags[\"update\"] is missing; `deduplicator update` would panic")
	}
}
