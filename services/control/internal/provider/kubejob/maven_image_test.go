package kubejob

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
)

func TestOfflineMavenFixtureImage(t *testing.T) {
	image := os.Getenv("ATG_TEST_MAVEN_FIXTURE_IMAGE")
	if image == "" {
		t.Skip("requires a locally built offline Maven fixture image")
	}
	engine := os.Getenv("ATG_TEST_CONTAINER_ENGINE")
	if engine != "podman" && engine != "docker" {
		t.Fatal("offline Maven fixture requires Podman or Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	archive, want, subject := springFixtureArchive(t, ctx, "tar")
	// Only loopback is available. This exercises the same shell and Maven
	// invocation used by the Job, without requiring an enforcing cluster CNI.
	command := exec.CommandContext(ctx, engine, "run", "--rm", "--interactive", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--tmpfs", "/prepared:rw,mode=1777,size=64m", "--tmpfs", "/results:rw,mode=1777,size=1g", "--tmpfs", "/tmp:rw,mode=1777,size=64m",
		"--entrypoint", "/bin/sh", image, "-ec", `test "$(id -u)" -ne 0
test "$(ls /sys/class/net)" = lo
tar -xf - -C /prepared
runner="$1"; shift
/bin/sh -ec "$runner" atg-maven "$@" >&2
cat "/results/workspace/target/surefire-reports/TEST-`+springBaselineClass+`.xml"`,
		"fixture-test", mavenScript, "mvn", "-o", "-B", "-ntp", "-Dtest="+springBaselineClass, "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test")
	command.Stdin = bytes.NewReader(archive)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	xml, err := command.Output()
	if err != nil {
		t.Fatalf("offline Maven fixture: %v\n%s", err, stderr.String())
	}
	summary, err := report.Parse(report.JUnitMediaType, xml, want, report.MaxReportBytes)
	if err != nil || !summary.EvidenceComplete || !slices.Equal(summary.ExecutedTestIDs, want) || len(summary.FailedTestIDs) != 0 ||
		len(summary.SkippedTestIDs) != 0 || len(summary.UnexpectedTestIDs) != 0 {
		t.Fatalf("offline JUnit evidence = %+v, %v; want exact passing baseline %v", summary, err, want)
	}
	t.Logf("Pinned Spring fixture %s: all %d baseline tests passed without network", subject.Source.Identity.ID, len(want))
}

const springBaselineClass = "com.redhat.lightwell.service.StatementImportServiceTest"

func springFixtureArchive(t *testing.T, ctx context.Context, format string) ([]byte, []string, execution.Subject) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("ATG_TEST_REPOSITORY_ASSETS"), "workers", "java17-maven", "profile-unit-online.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Repository string              `json:"repository_url"`
		Commit     string              `json:"commit"`
		Baseline   map[string][]string `json:"baseline_tests"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil || len(fixture.Baseline) != 1 || len(fixture.Baseline[springBaselineClass]) != 7 {
		t.Fatalf("invalid Spring baseline fixture: %v", err)
	}
	repo := t.TempDir()
	git := func(args ...string) []byte {
		t.Helper()
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = repo
		command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
		var stderr bytes.Buffer
		command.Stderr = &stderr
		out, err := command.Output()
		if err != nil {
			t.Fatalf("git fixture %v: %v\n%s", args, err, stderr.String())
		}
		return out
	}
	git("init", "--quiet", "--template=")
	git("-c", "http.followRedirects=false", "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", fixture.Repository, fixture.Commit)
	var want []string
	for _, method := range fixture.Baseline[springBaselineClass] {
		want = append(want, springBaselineClass+"#"+method)
	}
	slices.Sort(want)
	tree := string(bytes.TrimSpace(git("rev-parse", fixture.Commit+"^{tree}")))
	return git("archive", "--format="+format, fixture.Commit), want, execution.Subject{
		Source:   execution.Source{Locator: fixture.Repository, Identity: execution.Identity{Kind: "git-commit", ID: fixture.Commit, Digest: artifact.Digest([]byte(fixture.Commit))}},
		Identity: execution.Identity{Kind: "source-tree", ID: tree, Digest: artifact.Digest([]byte(tree))},
	}
}
