package localworker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

const (
	newSourceTest    = "src/test/java/example/NewTest.java"
	hiddenSourceTest = "src/test/java/example/HiddenTest.java"
)

type sourceFixtureReader map[string][]byte

func (r sourceFixtureReader) Get(_ context.Context, ref string, _ int64) ([]byte, error) {
	if raw, ok := r[ref]; ok {
		return raw, nil // The verifier must enforce bounds even if the reader does not.
	}
	return nil, os.ErrNotExist
}

func (r sourceFixtureReader) retain(e Evidence, name string, raw []byte) {
	ref := artifact.Digest(raw)
	r[ref], e.Artifacts[name] = raw, ref
}

func gitSourceFixture(t *testing.T, format string) (Evidence, sourceFixtureReader) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir,
			"-c", "user.name=Test Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	git("init", "--object-format="+format, "--template=")
	files := map[string]string{
		".gitattributes":               "HiddenTest.java export-ignore\nignored export-ignore\n",
		"example.txt":                  "A benign fixture.\n",
		hiddenSourceTest:               "class HiddenTest {}\n",
		"src/test/java/blocked":        "Regular file in place of a directory.\n",
		"src/test/java/ignored/A.java": "class A {}\n",
		"src/test/java/example/DirectoryTest.java/item": "Fixtures for a directory with a Java file name.\n",
	}
	for name, content := range files {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("example", filepath.Join(dir, "src/test/java/linked")); err != nil {
		t.Fatal(err)
	}
	git("add", "--all")
	tree := strings.TrimSpace(string(git("write-tree")))
	commit := strings.TrimSpace(string(git("commit-tree", tree, "-m", "Ordinary source fixture")))
	e := Evidence{SchemaVersion: "1", SourceCommit: commit, Phase: "source", Succeeded: true, Artifacts: map[string]string{}}
	r := sourceFixtureReader{}
	r.retain(e, "source-identity", git("rev-parse", commit, commit+"^{tree}"))
	r.retain(e, "source-commit", git("cat-file", "commit", commit))
	r.retain(e, "source-tree", git("ls-tree", "-r", "-t", "-z", "--full-tree", commit))
	r.retain(e, "source.tar.gz", git("archive", "--format=tar.gz", commit))
	return e, r
}

func TestMaterializeSourceBaselineRequiresPinnedTreeAbsence(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			e, reader := gitSourceFixture(t, format)
			rawTar := fixtureGunzip(t, reader[e.Artifacts["source.tar.gz"]])
			if !bytes.Contains(rawTar, []byte("example.txt")) || bytes.Contains(rawTar, []byte(hiddenSourceTest)) || bytes.Contains(rawTar, []byte("src/test/java/ignored")) {
				t.Fatal("fixture must demonstrate Git archive omits export-ignored tracked files and directories")
			}
			got, err := MaterializeSourceBaseline(t.Context(), reader, e, e.SourceCommit, []string{newSourceTest, "src/test/java/ignored/NewTest.java"})
			if err != nil || string(got) != "{}" {
				t.Fatalf("new tests: baseline = %q, error = %v", got, err)
			}
			for _, tc := range []struct{ path, diagnostic string }{
				{hiddenSourceTest, "already exists"},
				{"src/test/java/example/DirectoryTest.java", "already exists"},
				{"src/test/java/linked/NewTest.java", "non-directory ancestor"},
				{"src/test/java/blocked/NewTest.java", "non-directory ancestor"},
				{"src/main/java/example/NewTest.java", "unique Java tests"},
				{"src/test/java/../example/NewTest.java", "unique Java tests"},
			} {
				got, err := MaterializeSourceBaseline(t.Context(), reader, e, e.SourceCommit, []string{tc.path})
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Errorf("%s: baseline = %q, error = %v; want %q", tc.path, got, err, tc.diagnostic)
				}
			}
		})
	}
}

func TestSourceBaselineAndArtifactShareCanonicalFileBound(t *testing.T) {
	evidence, reader := gitSourceFixture(t, "sha1")
	for _, count := range []int{0, 1, 10, 11, 32, 33} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			paths := make([]string, count)
			files := make([]TestFile, count)
			ids := make([]string, count)
			for i := range count {
				paths[i] = fmt.Sprintf("src/test/java/example/Generated%dTest.java", i)
				files[i] = TestFile{Path: paths[i], Content: "class GeneratedTest {}\n"}
				ids[i] = fmt.Sprintf("example.Generated%dTest#test1", i)
			}
			// Baseline materialization stays on the execution-lane bound so
			// already-admitted runs with 11-32 changed paths still execute.
			valid := count >= 1 && count <= 32
			baseline, err := MaterializeSourceBaseline(t.Context(), reader, evidence, evidence.SourceCommit, paths)
			if (err == nil) != valid || valid && string(baseline) != "{}" {
				t.Fatalf("baseline for %d files: %q, %v", count, baseline, err)
			}
			raw, _ := json.Marshal(TestArtifact{SchemaVersion: "1", Files: files, ExpectedTestIDs: ids})
			if _, err := DecodeTestArtifact(raw); (err == nil) != valid {
				t.Fatalf("artifact for %d files: %v", count, err)
			}
		})
	}
}

func TestMaterializeSourceBaselineRejectsIncompleteOrUnboundEvidence(t *testing.T) {
	evidence, reader := gitSourceFixture(t, "sha1")
	for _, tc := range []struct {
		name       string
		mutate     func(*Evidence, sourceFixtureReader)
		diagnostic string
		cause      error
	}{
		{"partial", func(e *Evidence, _ sourceFixtureReader) { e.Partial = true }, "completed source evidence", nil},
		{"wrong receipt commit", func(e *Evidence, _ sourceFixtureReader) { e.SourceCommit = strings.Repeat("1", 40) }, "pinned commit", nil},
		{"missing tree", func(e *Evidence, _ sourceFixtureReader) { delete(e.Artifacts, "source-tree") }, "source-tree digest", nil},
		{"noncanonical identity", func(e *Evidence, r sourceFixtureReader) {
			r.retain(*e, "source-identity", append(bytes.Clone(r[e.Artifacts["source-identity"]]), '\n'))
		}, "invalid pinned source commit/tree identity", nil},
		{"unbound commit", func(e *Evidence, r sourceFixtureReader) {
			r.retain(*e, "source-commit", append(bytes.Clone(r[e.Artifacts["source-commit"]]), 'x'))
		}, "source commit object does not bind", nil},
		{"digest mismatch", func(e *Evidence, r sourceFixtureReader) { r[e.Artifacts["source-tree"]] = nil }, "source-tree", artifact.ErrCorrupt},
		{"oversized compressed bytes", func(e *Evidence, r sourceFixtureReader) {
			r[e.Artifacts["source.tar.gz"]] = make([]byte, maxSourceArchive+1)
		}, "source.tar.gz", artifact.ErrTooLarge},
		{"incomplete record", func(e *Evidence, r sourceFixtureReader) {
			listing := r[e.Artifacts["source-tree"]]
			r.retain(*e, "source-tree", listing[:len(listing)-1])
		}, "truncated or oversized source tree", nil},
		{"missing complete record", func(e *Evidence, r sourceFixtureReader) {
			listing := r[e.Artifacts["source-tree"]]
			start := bytes.Index(listing, []byte("\t"+hiddenSourceTest+"\x00"))
			if start < 0 {
				t.Fatal("missing hidden path in real Git listing")
			}
			before := bytes.LastIndexByte(listing[:start], 0) + 1
			after := start + 1 + len(hiddenSourceTest) + 1
			r.retain(*e, "source-tree", append(bytes.Clone(listing[:before]), listing[after:]...))
		}, "does not reconstruct the pinned tree", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, r := evidence, maps.Clone(reader)
			e.Artifacts = maps.Clone(e.Artifacts)
			tc.mutate(&e, r)
			got, err := MaterializeSourceBaseline(t.Context(), r, e, evidence.SourceCommit, []string{newSourceTest})
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Fatalf("baseline = %q, error = %v; want %q (%v)", got, err, tc.diagnostic, tc.cause)
			}
		})
	}
}

func TestMaterializeSourceBaselineRejectsAmbiguousOrTruncatedArchive(t *testing.T) {
	e, reader := gitSourceFixture(t, "sha1")
	compressed := reader[e.Artifacts["source.tar.gz"]]
	rawTar := fixtureGunzip(t, compressed)
	// Find the physical first end block independently of Git's extra padding.
	sourceReader := bytes.NewReader(rawTar)
	tr := tar.NewReader(sourceReader)
	var firstEntryEnd int
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && firstEntryEnd == 0 {
			firstEntryEnd = len(rawTar) - sourceReader.Len() + int((h.Size+511)/512)*512
		}
	}
	end := len(rawTar) - sourceReader.Len()
	if firstEntryEnd != 2048 { // global header + first regular file, each two blocks
		t.Fatalf("unexpected first file boundary: %d", firstEntryEnd)
	}
	for _, tc := range []struct {
		name, diagnostic string
		content          func(t *testing.T) []byte
	}{
		{"wrong commit record", "unambiguous pinned commit", func(t *testing.T) []byte {
			return fixtureGzip(t, bytes.Replace(rawTar, []byte(e.SourceCommit), []byte(strings.Repeat("2", 40)), 1))
		}},
		{"missing second end block", "truncated source tar terminator", func(t *testing.T) []byte {
			return fixtureGzip(t, rawTar[:end-512])
		}},
		{"truncated entry", "truncated or corrupt source tar entry", func(t *testing.T) []byte {
			return fixtureGzip(t, rawTar[:1537])
		}},
		{"duplicate entry", "duplicate or untracked source tar entry", func(t *testing.T) []byte {
			withDuplicate := append(bytes.Clone(rawTar[:firstEntryEnd]), rawTar[1024:firstEntryEnd]...)
			return fixtureGzip(t, append(withDuplicate, rawTar[firstEntryEnd:]...))
		}},
		{"corrupt gzip footer", "corrupt source gzip", func(_ *testing.T) []byte {
			b := bytes.Clone(compressed)
			b[len(b)-8] ^= 1
			return b
		}},
		{"two gzip members", "trailing data", func(_ *testing.T) []byte { return append(bytes.Clone(compressed), compressed...) }},
		{"oversized decompression", "exceeds configured size limit", func(t *testing.T) []byte {
			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			if _, err := gz.Write(rawTar[:end]); err != nil {
				t.Fatal(err)
			}
			zeros := make([]byte, 1<<20)
			for range maxSourceTar / len(zeros) {
				if _, err := gz.Write(zeros); err != nil {
					t.Fatal(err)
				}
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			return b.Bytes()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := maps.Clone(reader)
			modified := e
			modified.Artifacts = maps.Clone(e.Artifacts)
			r.retain(modified, "source.tar.gz", tc.content(t))
			got, err := MaterializeSourceBaseline(t.Context(), r, modified, e.SourceCommit, []string{newSourceTest})
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("baseline = %q, error = %v; want %q", got, err, tc.diagnostic)
			}
		})
	}
}

func fixtureGunzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	out, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func fixtureGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
