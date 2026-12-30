package database

import (
	"os"
	"testing"
)

func TestStaleOwnerOnlyMatchesDeadLocalProcesses(t *testing.T) {
	dead := func(int) bool { return false }
	for owner, want := range map[string]bool{
		"here:10:ulid":  true,
		"there:10:ulid": false,
		"here:1:ulid":   false, // this process
		"here:x:ulid":   false,
		"here:10":       false,
	} {
		if got := staleOwner(owner, "here", 1, dead); got != want {
			t.Errorf("staleOwner(%q) = %v, want %v", owner, got, want)
		}
	}
	if staleOwner("here:10:ulid", "here", 1, func(int) bool { return true }) {
		t.Error("a live process must keep its locks")
	}
	if staleOwner("unknown:10:ulid", "unknown", 1, dead) {
		t.Error("an unknown host must not be reaped")
	}
	if !processAlive(os.Getpid()) {
		t.Error("current process reported dead")
	}
}
