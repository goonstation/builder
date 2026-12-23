package config

import (
	"strings"
	"testing"
	"time"
)

func TestPerServerRsc(t *testing.T) {
	t.Setenv("BUILDER_API_TOKEN", strings.Repeat("a", 32))
	t.Setenv("BUILDER_RSC_AUTO_ROTATE", "")
	for value, want := range map[string]bool{"": true, "false": false, "true": true, "1": true, "0": false} {
		t.Setenv("BUILDER_PER_SERVER_RSC", value)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.PerServerRsc != want || cfg.RscAutoRotate != want {
			t.Errorf("BUILDER_PER_SERVER_RSC=%q gave per-server=%v, rotation=%v", value, cfg.PerServerRsc, cfg.RscAutoRotate)
		}
	}
	t.Setenv("BUILDER_PER_SERVER_RSC", "")
	t.Setenv("BUILDER_RSC_AUTO_ROTATE", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.PerServerRsc || cfg.RscAutoRotate {
		t.Fatal("expected shared archive without rotation")
	}
	t.Setenv("BUILDER_PER_SERVER_RSC", "invalid")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BUILDER_PER_SERVER_RSC") {
		t.Errorf("invalid setting returned %v", err)
	}
}

func TestRscRotationConfig(t *testing.T) {
	t.Setenv("BUILDER_API_TOKEN", strings.Repeat("x", 32))
	t.Setenv("BUILDER_PER_SERVER_RSC", "true")
	t.Setenv("BUILDER_RSC_AUTO_ROTATE", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RscAutoRotate || cfg.RscRotateBytes != 20<<20 || cfg.RscRotatePercent != 10 || cfg.RscMinVersion != 1 {
		t.Fatal("incorrect rotation defaults")
	}
	for key, value := range map[string]string{"BUILDER_RSC_ROTATE_BYTES": "0", "BUILDER_RSC_ROTATE_PERCENT": "101", "BUILDER_RSC_MIN_VERSION": "-1", "BUILDER_PER_SERVER_RSC": "false"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := Load(); err == nil {
				t.Fatal("accepted invalid configuration")
			}
		})
	}
}

func TestDrainTimeout(t *testing.T) {
	t.Setenv("BUILDER_API_TOKEN", strings.Repeat("a", 32))
	for value, want := range map[string]time.Duration{"": 2 * time.Minute, "1m30s": 90 * time.Second, "0": 0, "-1s": 0, "bad": 0} {
		t.Setenv("BUILDER_DRAIN_TIMEOUT", value)
		cfg, err := Load()
		if want == 0 {
			if err == nil || !strings.Contains(err.Error(), "BUILDER_DRAIN_TIMEOUT") {
				t.Errorf("%q: expected timeout error, got %v", value, err)
			}
		} else if err != nil || cfg.DrainTimeout != want {
			t.Errorf("%q: expected %v, error %v", value, want, err)
		}
	}
}
