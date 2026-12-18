package execution

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckoutPinnedGitUsesRequestedCommitAndCleansFailedWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	repo, workspaces := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = repo
		command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--template=", "--object-format=sha1")
	for _, content := range []string{"pinned\n", "newer\n"} {
		if err := os.WriteFile(filepath.Join(repo, "fixture.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "fixture.txt")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--quiet", "-m", strings.TrimSpace(content))
	}
	commit, tree := git("rev-parse", "HEAD^"), git("rev-parse", "HEAD^^{tree}")
	remote := (&url.URL{Scheme: "file", Path: repo}).String()
	got, err := checkoutPinnedGit(ctx, workspaces, remote, commit, "file")
	if err != nil || got.Commit != commit || got.Tree != tree || filepath.Dir(got.Root) != workspaces {
		t.Fatalf("checkout = %+v, %v; want fresh checkout of %s with tree %s", got, err, commit, tree)
	}
	if raw, err := os.ReadFile(filepath.Join(got.Root, "fixture.txt")); err != nil || string(raw) != "pinned\n" {
		t.Fatalf("checked-out file = %q, %v; want pinned content", raw, err)
	}
	if got, err := checkoutPinnedGit(ctx, workspaces, remote, strings.Repeat("f", 40), "file"); err == nil || got != (GitCheckout{}) {
		t.Fatalf("unknown commit returned %+v, %v", got, err)
	}
	if entries, err := os.ReadDir(workspaces); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(got.Root) {
		t.Fatalf("workspace entries = %v, %v; want only the successful checkout", entries, err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if got, err := checkoutPinnedGit(canceled, workspaces, remote, commit, "file"); !errors.Is(err, context.Canceled) || got != (GitCheckout{}) {
		t.Fatalf("canceled checkout returned %+v, %v", got, err)
	}
}
