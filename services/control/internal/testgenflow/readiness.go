package testgenflow

import (
	"fmt"
	"slices"
	"time"
)

type ReadinessCheck struct {
	Name        string            `json:"name"`
	Category    string            `json:"category"`
	Status      string            `json:"status"`
	Required    bool              `json:"required_check"`
	Capability  string            `json:"capability,omitempty"`
	CheckedAt   time.Time         `json:"checked_at"`
	Component   ReadinessIdentity `json:"component"`
	Limitations []string          `json:"limitations"`
}

type ReadinessIdentity struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type PlatformReadiness struct {
	Contract    string            `json:"contract"`
	Version     string            `json:"version"`
	ID          string            `json:"readiness_id"`
	EvaluatedAt time.Time         `json:"evaluated_at"`
	Checks      []ReadinessCheck  `json:"checks"`
	Status      string            `json:"status"`
	Service     ReadinessIdentity `json:"service"`
	Limitations []string          `json:"limitations"`
}

func NewPlatformReadiness(checks []ReadinessCheck, now time.Time) (PlatformReadiness, error) {
	id, err := NewRunID()
	if err != nil {
		return PlatformReadiness{}, err
	}
	r := PlatformReadiness{Contract: "atg.platform_readiness", Version: "1.0", ID: "readiness-" + id,
		EvaluatedAt: now.UTC(), Checks: slices.Clone(checks), Service: ReadinessIdentity{Kind: "atg-service", ID: "atg-control"}, Limitations: []string{}}
	for i := range r.Checks {
		check := &r.Checks[i]
		check.CheckedAt = r.EvaluatedAt
		check.Component = ReadinessIdentity{Kind: "component", ID: check.Name}
		check.Limitations = []string{}
	}
	r.Status = r.aggregate()
	return r, r.validate()
}

func (r PlatformReadiness) aggregate() string {
	status := "ready"
	for _, check := range r.Checks {
		if check.Required && (check.Status == "fail" || check.Status == "not_run") {
			return "blocked"
		}
		if check.Status != "pass" {
			status = "degraded"
		}
	}
	return status
}

func (r PlatformReadiness) validate() error {
	if len(r.Checks) == 0 || r.Status != r.aggregate() || !contractIDPattern.MatchString(r.ID) || r.EvaluatedAt.IsZero() ||
		r.Contract != "atg.platform_readiness" || r.Version != "1.0" || r.Service != (ReadinessIdentity{Kind: "atg-service", ID: "atg-control"}) || r.Limitations == nil || len(r.Limitations) != 0 {
		return fmt.Errorf("%w: invalid platform readiness snapshot", ErrInvalidRequest)
	}
	for _, check := range r.Checks {
		if !contractIDPattern.MatchString(check.Name) || (check.Capability != "" && !contractIDPattern.MatchString(check.Capability)) ||
			(check.Status != "pass" && check.Status != "fail" && check.Status != "warn" && check.Status != "not_run") ||
			(check.Category != "self_verification" && check.Category != "execution" && check.Category != "evidence") ||
			!check.CheckedAt.Equal(r.EvaluatedAt) || check.Component != (ReadinessIdentity{Kind: "component", ID: check.Name}) || check.Limitations == nil || len(check.Limitations) != 0 {
			return fmt.Errorf("%w: invalid platform readiness check", ErrInvalidRequest)
		}
	}
	return nil
}

func (r PlatformReadiness) blocks(capabilities []string) bool {
	if r.Status == "blocked" {
		return true
	}
	for _, check := range r.Checks {
		if check.Status != "pass" && check.Capability != "" {
			for _, capability := range capabilities {
				if capability == check.Capability {
					return true
				}
			}
		}
	}
	return false
}
