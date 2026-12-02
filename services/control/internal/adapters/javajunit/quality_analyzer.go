package javajunit

import (
	"bytes"
	_ "embed"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

//go:embed java_analyzer.go
var javaAnalyzerSource []byte

//go:embed quality_reports.go
var javaReportSource []byte

//go:embed artifact_evidence.go
var javaEvidenceSource []byte

func (Adapter) Identity() execution.Identity {
	return execution.Identity{
		Kind: "quality-analyzer", ID: "java-source", Version: quality.GateVersion,
		Digest: artifact.Digest(bytes.Join([][]byte{javaAnalyzerSource, javaReportSource, javaEvidenceSource}, []byte{0})),
	}
}

func (a Adapter) Analyze(testsBytes, baselineBytes []byte, testsDigest, baselineDigest string) quality.Analysis {
	identity := a.Identity()
	analysis, err := AnalyzeJavaArtifacts(testsBytes, baselineBytes, identity, testsDigest, baselineDigest)
	if err != nil {
		return quality.Analysis{
			Identity: identity, InputDigest: quality.AnalysisInputDigest(testsDigest, baselineDigest),
			Unsupported: err.Error(),
		}
	}
	return analysis
}

var _ quality.SourceAnalyzer = Adapter{}
