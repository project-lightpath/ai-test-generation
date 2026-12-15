package executioncatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/materialization"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
)

func TestSpringSmokeCatalogOffline(t *testing.T) {
	image := os.Getenv("ATG_TEST_MAVEN_FIXTURE_IMAGE")
	if image == "" {
		t.Skip("requires a digest-pinned Maven fixture image")
	}
	_, imageDigest, ok := strings.Cut(image, "@")
	if !ok || !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(imageDigest) {
		t.Fatal("smoke fixture requires an immutable registry image reference")
	}
	engine := os.Getenv("ATG_TEST_CONTAINER_ENGINE")
	if engine != "podman" && engine != "docker" {
		t.Fatal("smoke fixture requires Podman or Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	const repository = "https://github.com/lzspangler/spring-boot-example-application"
	const commit = "83b6f931c08071133678284548ff19b13f6f8db0"
	const tree = "9aeb0934e7bf25a24a646a447e73f16054b64579"
	const class = "com.redhat.lightwell.service.ATGStandaloneSmokeTest"
	const testID = class + "#accountRetainsOpeningBalance"
	const testPath = "src/test/java/com/redhat/lightwell/service/ATGStandaloneSmokeTest.java"
	const content = `package com.redhat.lightwell.service;

import com.redhat.lightwell.model.Account;
import com.redhat.lightwell.model.AccountType;
import java.math.BigDecimal;
import org.junit.jupiter.api.Test;
import static org.junit.jupiter.api.Assertions.assertEquals;

class ATGStandaloneSmokeTest {
    @Test
    void accountRetainsOpeningBalance() {
        var balance = new BigDecimal("25.00");
        var account = new Account("SMOKE-01", AccountType.CHECKING, balance, null);
        assertEquals(balance, account.getBalance());
    }
}
`
	subject := execution.Subject{
		Source:   execution.Source{Locator: repository, Identity: execution.Identity{Kind: "git-commit", ID: commit, Digest: artifact.Digest([]byte(commit))}},
		Identity: execution.Identity{Kind: "source-tree", ID: tree, Digest: artifact.Digest([]byte(tree))},
	}
	profile := fixtureProfile(repository)
	profile.ProfileID = "spring-standalone-smoke"
	profile.Target.FrameworkVersion = "2.7.18"
	profile.Target.BuildTool.Version = "3.10.0"
	profile.WorkerImage.Digest = imageDigest
	profile.Limits.CPUMillis = 500
	profile.Commands[0].Argv[4] = "-Dtest=" + class
	profile.TestSelection.Selector = class
	store := &catalogArtifactStore{objects: map[string][]byte{}}
	document, request, _, _ := buildCatalogFixture(t, store, subject, profile, testPath, content, testID, time.Now().UTC().Truncate(time.Second))
	encode := func(value any) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	raw := encode(document)
	catalog, err := New(ctx, raw, artifact.Digest(raw), store, store)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := catalog.ResolvePair(ctx, httpapi.Principal{}, request)
	if err != nil {
		t.Fatal(err)
	}
	// Both roles have the same immutable source, tests, image and command. Run
	// one locally; the API smoke will submit both through the real scheduler.
	spec, err := execution.DecodeTaskSpec(pair.CandidateSpec)
	if err != nil {
		t.Fatal(err)
	}
	profileRef := spec.Profile.Artifact
	taskDigest := artifact.Digest(pair.CandidateSpec)
	store.objects[taskDigest] = pair.CandidateSpec
	taskRef, err := store.Resolve("application/json", taskDigest, int64(len(pair.CandidateSpec)))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := materialization.PrepareExecutionWorkspace(ctx, t.TempDir(), store, provider.SubmitRequest{
		TaskID: spec.TaskSpecID, AttemptID: "smoke-attempt", SubmissionToken: "smoke-token", TaskSpecDigest: taskDigest, TaskSpecArtifact: taskRef,
		ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, ProfileDigest: profileRef.Digest,
		ProfileArtifact: artifact.Reference{MediaType: profileRef.MediaType, URI: profileRef.URI, Digest: profileRef.Digest, SizeBytes: profileRef.SizeBytes},
	}, imageDigest)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := exec.CommandContext(ctx, "tar", "-C", prepared.Root, "--exclude=.git", "-cf", "-", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--rm", "--interactive", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--tmpfs", "/work:rw,mode=1777,size=1g", "--tmpfs", "/tmp:rw,mode=1777,size=64m", "--entrypoint", "/bin/sh", image, "-ec", `
test "$(id -u)" -ne 0
mkdir /work/source /work/home /work/m2
tar -xf - -C /work/source
cp -R /opt/atg/maven-repository/. /work/m2/
cd /work/source
report=$1; shift
env -i PATH="$PATH" JAVA_HOME="$JAVA_HOME" HOME=/work/home "$@" -Dmaven.repo.local=/work/m2 -Duser.home=/work/home >&2
cat "target/surefire-reports/TEST-$report.xml"`, "spring-smoke", class}
	command := exec.CommandContext(ctx, engine, append(args, profile.Commands[0].Argv...)...)
	command.Stdin = bytes.NewReader(archive)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	xml, err := command.Output()
	if err != nil {
		t.Fatalf("offline Spring smoke: %v\n%s", err, stderr.String())
	}
	summary, err := report.Parse(report.JUnitMediaType, xml, []string{testID}, report.MaxReportBytes)
	if err != nil || !summary.EvidenceComplete || !slices.Equal(summary.ExecutedTestIDs, []string{testID}) ||
		len(summary.FailedTestIDs)+len(summary.SkippedTestIDs)+len(summary.UnexpectedTestIDs) != 0 {
		t.Fatalf("expected exactly one passing smoke test, got %+v (%v)", summary, err)
	}
	if dir := os.Getenv("ATG_TEST_SMOKE_BUNDLE"); dir != "" {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string][]byte{"catalog.json": raw, "request.json": encode(request), "junit.xml": xml} {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		objects, err := artifact.NewFileStore(filepath.Join(dir, "artifacts"), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer objects.Close()
		for digest, content := range store.objects {
			if digest == taskDigest {
				continue // The controller publishes dispatch bytes using the actual bucket URI.
			}
			if _, err := objects.Put(ctx, content); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("Spring smoke passed offline; catalog pin %s", artifact.Digest(raw))
}
