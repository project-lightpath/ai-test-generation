package localworker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

const (
	maxSourceIdentity = 1024
	maxSourceCommit   = 1 << 20
	maxSourceTree     = 4 << 20
	maxSourceArchive  = 32 << 20
	maxSourceTar      = 64 << 20
	maxSourceEntries  = 10000
)

// MaterializeSourceBaseline proves that every changed path is a new Java test
// and returns the canonical empty path-to-content document. The caller selects
// the run-owned source receipt; this function verifies its pinned Git objects
// and archive without extracting anything onto the controller's filesystem.
func MaterializeSourceBaseline(ctx context.Context, reader testgenflow.ArtifactReader, evidence Evidence, expectedCommit string, changedPaths []string) ([]byte, error) {
	if reader == nil || !sourceObjectID(expectedCommit, len(expectedCommit)) || evidence.SchemaVersion != "1" || evidence.Phase != "source" || !evidence.Succeeded || evidence.Partial || evidence.ExitCode != 0 || evidence.SourceCommit != expectedCommit {
		return nil, fmt.Errorf("completed source evidence for the pinned commit is required")
	}
	changed := make(map[string]bool, len(changedPaths))
	if len(changedPaths) == 0 || len(changedPaths) > MaxTestArtifactFiles {
		return nil, fmt.Errorf("invalid changed test path inventory")
	}
	for _, name := range changedPaths {
		if len(name) > 240 || !javaPathPattern.MatchString(name) || changed[name] {
			return nil, fmt.Errorf("changed paths must identify unique Java tests")
		}
		changed[name] = true
	}
	read := func(name string, limit int64) ([]byte, error) {
		ref := evidence.Artifacts[name]
		if !strings.HasPrefix(ref, "sha256:") || !sourceObjectID(strings.TrimPrefix(ref, "sha256:"), 64) {
			return nil, fmt.Errorf("missing or invalid %s digest", name)
		}
		raw, err := reader.Get(ctx, ref, limit)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if int64(len(raw)) > limit {
			return nil, fmt.Errorf("%s: %w", name, artifact.ErrTooLarge)
		}
		if artifact.Digest(raw) != ref {
			return nil, fmt.Errorf("%s: %w", name, artifact.ErrCorrupt)
		}
		return raw, nil
	}
	identity, err := read("source-identity", maxSourceIdentity)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(identity), "\n")
	if len(parts) != 3 || parts[0] != expectedCommit || !sourceObjectID(parts[1], len(expectedCommit)) || parts[2] != "" {
		return nil, fmt.Errorf("invalid pinned source commit/tree identity")
	}
	commit, err := read("source-commit", maxSourceCommit)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(commit, []byte("tree "+parts[1]+"\n")) || gitObjectID("commit", commit, len(expectedCommit)) != expectedCommit {
		return nil, fmt.Errorf("source commit object does not bind the pinned tree")
	}
	listing, err := read("source-tree", maxSourceTree)
	if err != nil {
		return nil, err
	}
	entries, err := verifySourceTree(listing, parts[1])
	if err != nil {
		return nil, err
	}
	for _, name := range changedPaths {
		if _, exists := entries[name]; exists {
			return nil, fmt.Errorf("changed test path %q already exists in the pinned tree", name)
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if entry, exists := entries[parent]; exists && entry.mode != "040000" {
				return nil, fmt.Errorf("changed test path %q has a non-directory ancestor in the pinned tree", name)
			}
		}
	}
	archive, err := read("source.tar.gz", maxSourceArchive)
	if err != nil {
		return nil, err
	}
	if err := verifySourceArchive(archive, expectedCommit, entries); err != nil {
		return nil, err
	}
	return []byte("{}"), nil
}

func sourceObjectID(id string, width int) bool {
	if len(id) != width || (width != 40 && width != 64) {
		return false
	}
	for i := range len(id) {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func gitObjectID(kind string, content []byte, width int) string {
	var h hash.Hash
	if width == 40 {
		h = sha1.New() // Git SHA-1 object format, not the artifact store digest.
	} else {
		h = sha256.New()
	}
	fmt.Fprintf(h, "%s %d\x00", kind, len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

type sourceTreeEntry struct {
	mode string
	id   string
}

// Verify the full ls-tree inventory against the Git object IDs. The tar cannot
// prove absence by itself: Git honors export-ignore, including on directories.
func verifySourceTree(raw []byte, root string) (map[string]sourceTreeEntry, error) {
	entries := make(map[string]sourceTreeEntry)
	children := map[string][]string{".": nil}
	for len(raw) != 0 {
		record, rest, ok := bytes.Cut(raw, []byte{0})
		if !ok || len(entries) == maxSourceEntries {
			return nil, fmt.Errorf("truncated or oversized source tree inventory")
		}
		raw = rest
		metadata, name, ok := strings.Cut(string(record), "\t")
		if !ok || len(metadata) > 80 || !safeSourcePath(name) {
			return nil, fmt.Errorf("invalid source tree entry")
		}
		fields := strings.Split(metadata, " ")
		if len(fields) != 3 || !sourceObjectID(fields[2], len(root)) {
			return nil, fmt.Errorf("invalid source tree entry")
		}
		mode, kind, id := fields[0], fields[1], fields[2]
		switch mode + " " + kind {
		case "040000 tree":
			children[name] = nil
		case "100644 blob", "100755 blob", "120000 blob", "160000 commit":
		default:
			return nil, fmt.Errorf("unsupported source tree entry type")
		}
		if _, duplicate := entries[name]; duplicate {
			return nil, fmt.Errorf("duplicate source tree entry")
		}
		parent := path.Dir(name)
		if parent != "." && entries[parent].mode != "040000" {
			return nil, fmt.Errorf("missing or non-directory source tree parent")
		}
		entries[name] = sourceTreeEntry{mode: mode, id: id}
		// Git compares a directory name as though it ended in '/'.
		if mode == "040000" {
			name += "/"
		}
		children[parent] = append(children[parent], name)
	}
	var object bytes.Buffer
	for dir, names := range children {
		sort.Strings(names)
		object.Reset()
		for _, child := range names {
			name := strings.TrimSuffix(child, "/")
			e := entries[name]
			id, _ := hex.DecodeString(e.id) // Validated when reading the entry.
			fmt.Fprintf(&object, "%s %s\x00", strings.TrimPrefix(e.mode, "0"), path.Base(name))
			object.Write(id)
		}
		expected := root
		if dir != "." {
			expected = entries[dir].id
		}
		if gitObjectID("tree", object.Bytes(), len(root)) != expected {
			return nil, fmt.Errorf("source tree inventory does not reconstruct the pinned tree")
		}
	}
	return entries, nil
}

func safeSourcePath(name string) bool {
	if len(name) > 4095 || name == "" || name == "." || name == ".." || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || path.Clean(name) != name || strings.Contains(name, "\\") {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if strings.EqualFold(component, ".git") || strings.ContainsFunc(component, func(r rune) bool { return r < 32 || r == 127 }) {
			return false
		}
	}
	return true
}

func verifySourceArchive(raw []byte, commit string, entries map[string]sourceTreeEntry) error {
	compressed := bytes.NewReader(raw)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return fmt.Errorf("invalid source gzip: %w", err)
	}
	defer gz.Close()
	gz.Multistream(false)
	buffered := bufio.NewReader(gz)
	bounded := &io.LimitedReader{R: buffered, N: maxSourceTar + 1}
	stream := tar.NewReader(bounded)
	// Require the single canonical global PAX record written by git archive for
	// a commit. Peek at its bytes so duplicate PAX keys cannot be collapsed.
	comment := fmt.Sprintf("%d comment=%s\n", len(commit)+12, commit)
	start, err := buffered.Peek(1024)
	if err != nil || string(start[512:512+len(comment)]) != comment || !bytesAllZero(start[512+len(comment):]) {
		return fmt.Errorf("source tar has no unambiguous pinned commit record")
	}
	h, err := stream.Next()
	if err != nil || h.Typeflag != tar.TypeXGlobalHeader || h.Name != "pax_global_header" || len(h.PAXRecords) != 1 || h.PAXRecords["comment"] != commit || bounded.N != maxSourceTar+1-512-int64(len(comment)) {
		return fmt.Errorf("invalid source tar pinned commit record")
	}
	seen := make(map[string]bool)
	padding := int64(512 - len(comment))
	for {
		if pad, err := buffered.Peek(int(padding)); err != nil || !bytesAllZero(pad) {
			return fmt.Errorf("invalid source tar entry padding")
		}
		before := bounded.N
		h, err := stream.Next()
		if bounded.N == 0 {
			return artifact.ErrTooLarge
		}
		if err == io.EOF {
			if before-bounded.N != padding+1024 {
				return fmt.Errorf("truncated source tar terminator")
			}
			break
		}
		// Git may emit per-entry PAX extensions for names/link targets that do
		// not fit USTAR. They are not supported by this narrow proof format.
		if err != nil || before-bounded.N != padding+512 || len(h.PAXRecords) != 0 {
			return fmt.Errorf("invalid or unsupported source tar header")
		}
		name := h.Name
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		e := entries[name]
		validType := false
		switch h.Typeflag {
		case tar.TypeDir:
			validType = (e.mode == "040000" || e.mode == "160000") && h.Size == 0 && h.Linkname == ""
		case tar.TypeReg:
			validType = (e.mode == "100644" || e.mode == "100755") && h.Linkname == ""
		case tar.TypeSymlink:
			validType = e.mode == "120000" && h.Size == 0 && gitObjectID("blob", []byte(h.Linkname), len(commit)) == e.id
		}
		if !safeSourcePath(name) || seen[name] || !validType {
			return fmt.Errorf("unsafe, duplicate or untracked source tar entry %q", name)
		}
		seen[name] = true
		if _, err := io.Copy(io.Discard, stream); bounded.N == 0 {
			return artifact.ErrTooLarge
		} else if err != nil {
			return fmt.Errorf("truncated or corrupt source tar entry: %w", err)
		}
		padding = (512 - h.Size%512) % 512
	}
	// Read through the gzip checksum, allowing only complete zero tar blocks.
	var tail [512]byte
	for {
		n, err := io.ReadFull(bounded, tail[:])
		if bounded.N == 0 {
			return artifact.ErrTooLarge
		}
		if err == io.EOF && n == 0 && compressed.Len() == 0 {
			return nil
		}
		if err != nil || !bytesAllZero(tail[:]) {
			return fmt.Errorf("unexpected trailing data or corrupt source gzip")
		}
	}
}

func bytesAllZero(raw []byte) bool {
	for _, b := range raw {
		if b != 0 {
			return false
		}
	}
	return true
}
