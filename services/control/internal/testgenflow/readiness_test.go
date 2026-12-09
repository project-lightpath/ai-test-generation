package testgenflow

import (
	"testing"
	"time"
)

func TestPlatformReadinessGatesOnlyRequiredOrRequestedChecks(t *testing.T) {
	for _, tc := range []struct {
		name, observed, capability, status string
		required, blocked                  bool
	}{
		{"ready", "pass", LocalGenerationCapability, "ready", true, false},
		{"required failure", "fail", "", "blocked", true, true},
		{"required not run", "not_run", "", "blocked", true, true},
		{"related degradation", "warn", LocalGenerationCapability, "degraded", false, true},
		{"unrelated degradation", "fail", "quality-evaluation", "degraded", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewPlatformReadiness([]ReadinessCheck{{Name: "probe", Category: "execution", Status: tc.observed, Required: tc.required, Capability: tc.capability}}, time.Now())
			if err != nil || r.Status != tc.status || r.blocks([]string{LocalGenerationCapability}) != tc.blocked {
				t.Fatalf("readiness=%#v err=%v, want status %q and admission blocked=%v", r, err, tc.status, tc.blocked)
			}
		})
	}
}
