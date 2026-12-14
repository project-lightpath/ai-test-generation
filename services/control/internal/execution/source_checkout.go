package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

// GitCheckout records observations from a fresh, worker-owned checkout. The
// caller must keep it isolated and remove it after use.
type GitCheckout struct {
	Root, Repository, Commit, Tree string
}

// AttestWorkspace supports the Git worker's identity form: git-commit and
// source-tree with full lowercase object IDs, empty versions, and SHA-256 of
// the textual IDs as identity digests. It does not attest a source archive.
func (c GitCheckout) AttestWorkspace(ctx context.Context, root string, expected Subject) (Subject, error) {
	if err := ctx.Err(); err != nil {
		return Subject{}, err
	}
	if root == "" || root != c.Root || c.Repository == "" || c.Repository != expected.Source.Locator ||
		!immutableGitCommit.MatchString(c.Commit) || !immutableGitCommit.MatchString(c.Tree) || len(c.Commit) != len(c.Tree) {
		return Subject{}, errors.New("workspace or source differs from the trusted checkout")
	}
	metadata, err := os.Lstat(filepath.Join(root, ".git"))
	if err != nil || !metadata.IsDir() {
		return Subject{}, errors.New("checkout does not have a local Git directory")
	}
	observed, err := workspaceGit(ctx, root, "", "rev-parse", "HEAD", "HEAD^{tree}")
	if err != nil {
		return Subject{}, fmt.Errorf("recheck checkout identity: %w", err)
	}
	ids := strings.Fields(string(observed))
	if len(ids) != 2 || ids[0] != c.Commit || ids[1] != c.Tree {
		return Subject{}, errors.New("checkout commit or tree changed before materialization")
	}
	status, err := workspaceGit(ctx, root, "", "status", "--porcelain=v1", "--untracked-files=all", "--ignored")
	if err != nil {
		return Subject{}, fmt.Errorf("inspect checkout status: %w", err)
	}
	if len(status) != 0 {
		return Subject{}, errors.New("checkout is not clean before materialization")
	}
	return Subject{
		Source:   Source{Locator: c.Repository, Identity: Identity{Kind: "git-commit", ID: c.Commit, Digest: artifact.Digest([]byte(c.Commit))}},
		Identity: Identity{Kind: "source-tree", ID: c.Tree, Digest: artifact.Digest([]byte(c.Tree))},
	}, nil
}

// CheckoutExecutionSource acquires an already-authorized source in a fresh
// workspace under a worker-owned parent. The caller supplies a bounded context
// and an environment that enforces the approved acquisition network policy.
func CheckoutExecutionSource(ctx context.Context, parent string, spec TaskSpec, profile ExecutionProfile) (GitCheckout, error) {
	if err := profile.Validate(); err != nil {
		return GitCheckout{}, err
	}
	if err := validateExecutionSource(spec.Subject.Source, profile.SourcePolicy); err != nil {
		return GitCheckout{}, err
	}
	if len(profile.CredentialPolicy.AcquisitionCredentialRefs) != 0 {
		return GitCheckout{}, errors.New("execution checkout does not support acquisition credentials")
	}
	return checkoutPinnedGit(ctx, parent, spec.Subject.Source.Locator, spec.Subject.Source.Identity.ID, "https")
}

func checkoutPinnedGit(ctx context.Context, parent, repository, commit, protocol string) (checkout GitCheckout, err error) {
	if _, bounded := ctx.Deadline(); !bounded || parent == "" {
		return GitCheckout{}, errors.New("execution checkout requires a deadline and a workspace parent")
	}
	if err := ctx.Err(); err != nil {
		return GitCheckout{}, err
	}
	root, err := os.MkdirTemp(parent, "atg-checkout-")
	if err != nil {
		return GitCheckout{}, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(root))
		}
	}()
	git := func(args ...string) ([]byte, error) {
		return workspaceGit(ctx, root, protocol, args...)
	}
	format := "sha1"
	if len(commit) == 64 {
		format = "sha256"
	}
	if _, err := git("init", "--quiet", "--template=", "--object-format="+format); err != nil {
		return GitCheckout{}, fmt.Errorf("initialize execution checkout: %w", err)
	}
	if _, err := git("fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--depth=1", "--", repository, commit); err != nil {
		return GitCheckout{}, fmt.Errorf("fetch pinned execution commit: %w", err)
	}
	if _, err := git("checkout", "--quiet", "--detach", "FETCH_HEAD"); err != nil {
		return GitCheckout{}, fmt.Errorf("check out pinned execution commit: %w", err)
	}
	observed, err := git("rev-parse", "HEAD", "HEAD^{tree}")
	if err != nil {
		return GitCheckout{}, fmt.Errorf("inspect execution checkout: %w", err)
	}
	ids := strings.Fields(string(observed))
	if len(ids) != 2 || ids[0] != commit || len(ids[1]) != len(commit) || !immutableGitCommit.MatchString(ids[1]) {
		return GitCheckout{}, errors.New("execution checkout did not resolve to the pinned commit and tree")
	}
	return GitCheckout{Root: root, Repository: repository, Commit: ids[0], Tree: ids[1]}, nil
}

func workspaceGit(ctx context.Context, root, protocol string, args ...string) ([]byte, error) {
	options := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.allow=never", "-c", "http.followRedirects=false"}
	if protocol != "" {
		options = append(options, "-c", "protocol."+protocol+".allow=always")
	}
	command := exec.CommandContext(ctx, "git", append(options, args...)...)
	command.Dir = root
	command.WaitDelay = time.Second
	// Do not inherit object-store credentials, Git configuration or helpers.
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	out, err := command.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}
