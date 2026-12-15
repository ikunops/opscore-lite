package handlers

import (
	"reflect"
	"testing"
)

func TestPingArgsByPlatform(t *testing.T) {
	if got, want := pingArgs("windows", 4, "127.0.0.1"), []string{"-n", "4", "-w", "3000", "127.0.0.1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("windows ping args = %v, want %v", got, want)
	}
	if got, want := pingArgs("linux", 4, "127.0.0.1"), []string{"-c", "4", "-W", "3", "127.0.0.1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("linux ping args = %v, want %v", got, want)
	}
}
