package application

import (
	"context"
	"errors"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type focusedQualityEvidenceRetainer interface {
	RetainFocusedQualityEvidence(context.Context, testgenflow.WorkRequest, string, string) (string, error)
}

func (s *Service) retainFocusedQualityEvidence(ctx context.Context, work testgenflow.WorkRequest, materializationRef, focusedRef string) (string, error) {
	retainer, ok := s.config.QualityFlow.(focusedQualityEvidenceRetainer)
	if !ok {
		return "", errors.New("quality flow cannot retain focused evidence")
	}
	return retainer.RetainFocusedQualityEvidence(ctx, work, materializationRef, focusedRef)
}
