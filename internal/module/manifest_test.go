package module

import "testing"

func TestCoreModulesCoversAllManifestModules(t *testing.T) {
	want := map[string]string{
		"ansible":    "/ansible",
		"logmonitor": "/logmonitor",
		"containers": "/containers",
	}
	got := map[string]string{}
	for _, m := range CoreModules() {
		got[m.ID] = m.RoutePath
	}
	for id, route := range want {
		if got[id] != route {
			t.Errorf("CoreModules[%s].RoutePath = %q, want %q", id, got[id], route)
		}
	}
	if len(CoreModules()) != 11 {
		t.Errorf("CoreModules length = %d, want 11", len(CoreModules()))
	}
}
