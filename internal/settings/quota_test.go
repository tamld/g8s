package settings

import (
	"math"
	"path/filepath"
	"testing"
)

func TestRouteQuotaCeiling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	mgr, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if mgr.RouteQuotaCeiling() != 90 {
		t.Fatal("wrong default")
	}
	const key = "route_quota_ceiling_pct"
	for _, v := range []any{0, -1, 100.01, "NaN", math.Inf(1), true, "90%", nil} {
		if err := mgr.Set(key, v); err == nil {
			t.Errorf("accepted %v", v)
		}
	}
	for _, v := range []any{100, 0.1, "86.5"} {
		if err := mgr.Set(key, v); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err = NewManager(path)
	if err != nil || mgr.RouteQuotaCeiling() != 86.5 {
		t.Fatalf("stored ceiling: %v", err)
	}
}
