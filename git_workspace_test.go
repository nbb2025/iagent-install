package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGitBranchesAndCheckoutRPC(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	branches := func() gitBranchList {
		return workspaceCall[gitBranchList](t, p, pr, rpc{Op: "git.branches"})
	}
	if result := branches(); result.Repository || result.Current != "" || result.Branches == nil {
		t.Fatalf("non-repository: %+v", result)
	}
	seedWorkspaceGit(t, pr)
	base := reviewGit(t, pr.Path, "rev-parse", "HEAD")
	reviewGit(t, pr.Path, "remote", "add", "origin", "https://github.com/example/repo.git")
	reviewGit(t, pr.Path, "switch", "-c", "upstream-fixture")
	reviewGit(t, pr.Path, "commit", "--allow-empty", "-qm", "remote progress")
	reviewGit(t, pr.Path, "update-ref", "refs/remotes/origin/main", "HEAD")
	reviewGit(t, pr.Path, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	reviewGit(t, pr.Path, "switch", "main")
	reviewGit(t, pr.Path, "branch", "--set-upstream-to=origin/main", "main")
	reviewGit(t, pr.Path, "commit", "--allow-empty", "-qm", "local progress")
	// Force an index refresh opportunity to detect optional writes from reads.
	path := filepath.Join(pr.Path, "shared.txt")
	changed := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(pr.Path, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	result := branches()
	if !result.Repository || result.Current != "main" || len(result.Branches) != 2 || result.Branches[0] != (gitBranchInfo{Name: "main", Current: true, Upstream: "origin/main", Ahead: 1, Behind: 1}) {
		t.Fatalf("branch tracking: %+v", result)
	}
	listed := workspaceCall[worktreeList](t, p, pr, rpc{Op: "worktree.list"})
	if listed.DefaultBranch != "main" || listed.Worktrees[0].Dirty {
		t.Fatalf("repository list: %+v", listed)
	}
	if after, err := os.ReadFile(index); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("branch read changed index: %v", err)
	}
	if afterInfo, err := os.Stat(index); err != nil || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("branch read rewrote index: %v", err)
	}
	for _, name := range []string{"--force", "@", "@{-1}", "HEAD", "x\x00y", "foo bar", strings.Repeat("b", 121)} {
		rejectWorkspaceCall(t, p, pr, rpc{Op: "git.checkout", Name: name, Allow: true}, "分支名")
	}
	rejectWorkspaceCall(t, p, pr, rpc{Op: "git.checkout", Name: base}, "本地分支不存在")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "git.checkout", Name: "new", Target: "main^", Allow: true}, "基线分支不存在")
	if status := workspaceCall[gitReviewStatus](t, p, pr, rpc{Op: "git.checkout", Name: "upstream-fixture"}); status.Branch != "upstream-fixture" || !status.Repository || status.Head == base {
		t.Fatalf("checkout: %+v", status)
	}
	select {
	case e := <-p.events:
		if e.Event != "fs" || e.Project != pr.ID {
			t.Fatalf("checkout event: %+v", e)
		}
	default:
		t.Fatal("checkout did not broadcast a filesystem change")
	}
	status := workspaceCall[gitReviewStatus](t, p, pr, rpc{Op: "git.checkout", Name: "feat/test", Target: "origin/main", Allow: true})
	if status.Branch != "feat/test" || status.Head != reviewGit(t, pr.Path, "rev-parse", "refs/remotes/origin/main") || len(status.Changes) != 0 {
		t.Fatalf("create branch: %+v", status)
	}
	if result := branches(); result.Current != "feat/test" || len(result.Branches) != 3 {
		t.Fatalf("branch list after checkout: %+v", result)
	}
	// A worktree can be based on a remote ref without fetching or changing its parent.
	created := workspaceCall[worktreeCreateResult](t, p, pr, rpc{Op: "worktree.create", Name: "remote-base", Target: "refs/remotes/origin/main"})
	if created.BaseBranch != "origin/main" || reviewGit(t, created.Path, "rev-parse", "HEAD") != status.Head {
		t.Fatalf("remote base: %+v", created)
	}
	workspaceCall[gitReviewStatus](t, p, created.Project, rpc{Op: "git.checkout", Name: "switched", Allow: true})
	if stored, err := w.project(created.Project.ID); err != nil || stored.Worktree == nil || stored.Worktree.Branch != "switched" || stored.Worktree.BaseBranch != "origin/main" {
		t.Fatalf("checkout metadata: %+v, %v", stored.Worktree, err)
	}
}

func TestGitCheckoutPreservesIgnoredFiles(t *testing.T) {
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	reviewFile(t, filepath.Join(pr.Path, ".gitignore"), "local.env\n")
	reviewGit(t, pr.Path, "add", ".gitignore")
	reviewGit(t, pr.Path, "commit", "-qm", "ignore local settings")
	reviewGit(t, pr.Path, "switch", "-c", "tracked-settings")
	path := filepath.Join(pr.Path, "local.env")
	reviewFile(t, path, "tracked\n")
	reviewGit(t, pr.Path, "add", "-f", "local.env")
	reviewGit(t, pr.Path, "commit", "-qm", "tracked settings")
	reviewGit(t, pr.Path, "switch", "main")
	reviewFile(t, path, "local settings\n")
	p := workspacePeer(t, w)
	rejectWorkspaceCall(t, p, pr, rpc{Op: "git.checkout", Name: "tracked-settings"}, "local.env")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "git.checkout", Name: "new-settings", Target: "tracked-settings", Allow: true}, "local.env")
	if data, err := os.ReadFile(path); err != nil || string(data) != "local settings\n" {
		t.Fatalf("checkout overwrote the ignored file: %q, %v", data, err)
	}
	if branch := reviewGit(t, pr.Path, "branch", "--show-current"); branch != "main" {
		t.Fatalf("failed checkout changed branch to %s", branch)
	}
}

func TestProjectScriptsDetection(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	write := func(name, content string) { reviewFile(t, filepath.Join(pr.Path, name), content) }
	write("package.json", `{"scripts":{"test":"touch SHOULD_NOT_EXIST","build:prod":"build","lint":"lint","dev":"start","deploy":"deploy","bad;name":"run","--evil":"run","invalid":2}}`)
	write("go.mod", "module demo\n")
	write("Cargo.toml", "[package]\nname = 'demo'\n")
	write("Makefile", ".PHONY: test build _hidden\ntest: prep\n\ttouch SHOULD_NOT_EXIST\nbuild:\ntest-unit:\n_hidden:\nX:=a\nSPECIAL::=b\nbuild: again\ninstall docs:\nignored/$thing:\n")
	write("pyproject.toml", "# [tool.pytest]\n[project]\ndependencies = [\n  'pytest>=8',\n]\n[tool.ruff.lint]\nselect = ['E']\n")
	list := func() map[string]projectScript {
		scripts := workspaceCall[projectScriptList](t, p, pr, rpc{Op: "scripts.list"}).Scripts
		byCommand := make(map[string]projectScript)
		for _, script := range scripts {
			if script.ID == "" || script.Name == "" || script.Source == "" || byCommand[script.Command].ID != "" {
				t.Fatalf("invalid or duplicate script: %+v", script)
			}
			byCommand[script.Command] = script
		}
		return byCommand
	}
	npm := list()
	want := map[string]string{
		"npm run test": "test", "npm run build:prod": "build", "npm run lint": "lint", "npm run dev": "dev", "npm run deploy": "script",
		"go test ./...": "test", "go build ./...": "build", "cargo test": "test", "cargo build": "build", "cargo check": "lint",
		"make test": "test", "make build": "build", "make test-unit": "test", "pytest": "test", "ruff check .": "lint",
	}
	if len(npm) != len(want) {
		t.Fatalf("unexpected scripts: %+v", npm)
	}
	for command, kind := range want {
		if npm[command].Kind != kind {
			t.Errorf("%s: %+v, want %s", command, npm[command], kind)
		}
	}
	for _, setup := range []struct{ lock, manager string }{
		{"bun.lockb", "bun"}, {"yarn.lock", "yarn"}, {"pnpm-lock.yaml", "pnpm"},
	} {
		write(setup.lock, "lock")
		got := list()
		if script := got[setup.manager+" run test"]; script.Source != "package.json" || script.Name != "test" || got["npm run test"].ID != "" || got["go test ./..."].ID != npm["go test ./..."].ID {
			t.Fatalf("%s scripts: %+v", setup.manager, got)
		}
	}
	write("package.json", `{"scripts":{"ignored":`)
	if got := list(); len(got) != len(want)-5 || got["make test"].Source != "Makefile" || got["go test ./..."].Source != "go.mod" {
		t.Fatalf("invalid JSON discarded other discoveries: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(pr.Path, "SHOULD_NOT_EXIST")); !os.IsNotExist(err) {
		t.Fatalf("listing scripts ran project code: %v", err)
	}
}

func TestProjectScriptsBoundsAndRoot(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	outside := filepath.Join(t.TempDir(), "package.json")
	reviewFile(t, outside, `{"scripts":{"external":"run"}}`)
	manifestPath := filepath.Join(pr.Path, "package.json")
	if err := os.Symlink(outside, manifestPath); err == nil {
		if got := workspaceCall[projectScriptList](t, p, pr, rpc{Op: "scripts.list"}); got.Scripts == nil || len(got.Scripts) != 0 {
			t.Fatalf("read external manifest: %+v", got)
		}
		if err := os.Remove(manifestPath); err != nil {
			t.Fatal(err)
		}
	}
	reviewFile(t, manifestPath, `{"scripts":{"oversized":"`+strings.Repeat("x", scriptFileLimit)+`"}}`)
	var makefile strings.Builder
	for i := range 20 {
		fmt.Fprintf(&makefile, "target-%02d:\n", i)
	}
	reviewFile(t, filepath.Join(pr.Path, "Makefile"), makefile.String())
	got := workspaceCall[projectScriptList](t, p, pr, rpc{Op: "scripts.list"})
	if len(got.Scripts) != 12 || got.Scripts[11].Command != "make target-11" {
		t.Fatalf("Makefile limit and oversized manifest: %+v", got)
	}
	scripts := map[string]string{}
	for i := range 34 {
		scripts[fmt.Sprintf("script-%02d", i)] = "run"
	}
	raw, err := json.Marshal(map[string]any{"scripts": scripts})
	if err != nil {
		t.Fatal(err)
	}
	reviewFile(t, manifestPath, string(raw))
	if got := workspaceCall[projectScriptList](t, p, pr, rpc{Op: "scripts.list"}); len(got.Scripts) != 24 {
		t.Fatalf("script limit: %+v", got)
	}
}

func TestGitPrStatusMissingCLI(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	t.Setenv("PATH", t.TempDir())
	if status := workspaceCall[gitPrStatus](t, p, pr, rpc{Op: "git.prStatus"}); status.Available || status.Found || status.PR != nil || status.Reason != "未安装 gh CLI" {
		t.Fatalf("missing gh: %+v", status)
	}
}

func TestGitPrStatusProbeAndChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake gh CLI uses a POSIX shell")
	}
	for _, fixture := range []struct {
		name, body, reason string
		available, found   bool
	}{
		{"no_pr", `printf '%s\n' 'no pull requests found for branch "main"' >&2; exit 1`, "当前分支没有 Pull Request", true, false},
		{"not_logged_in", `printf '%s\n' 'run gh auth login' >&2; exit 4`, "gh CLI 尚未登录或无法访问此仓库", false, false},
		{"other_host", `printf '%s\n' 'none of the git remotes configured for this repository point to a known GitHub host' >&2; exit 1`, "未找到可用的 GitHub 远程仓库", false, false},
		{"empty_checks", `printf '%s\n' '{"number":8,"statusCheckRollup":null}'`, "", true, true},
		{"checks", `printf '%s\n' '{"number":7,"title":"Feature","state":"OPEN","url":"https://github.com/example/repo/pull/7","isDraft":true,"mergeable":"MERGEABLE","reviewDecision":"APPROVED","headRefName":"feature","baseRefName":"main","statusCheckRollup":[{"name":"test","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/example/repo/actions/runs/7"},{"name":"build","status":"IN_PROGRESS"},{"context":"legacy","state":"FAILURE","targetUrl":"https://example.org/status"},{"context":"waiting","state":"EXPECTED"},{"name":"skipped","status":"COMPLETED","conclusion":"SKIPPED"}]}'`, "", true, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			w, pr := projectForTest(t)
			p := workspacePeer(t, w)
			bin := t.TempDir()
			gh := filepath.Join(bin, "gh")
			script := `#!/bin/sh
test "$GH_PROMPT_DISABLED" = 1 && test "$NO_COLOR" = 1 && test "$GIT_OPTIONAL_LOCKS" = 0 || exit 2
test "$PWD" = "$EXPECTED_GH_DIR" && test "$1/$2/$3" = pr/view/--json || exit 3
test "$4" = number,title,state,url,isDraft,mergeable,reviewDecision,headRefName,baseRefName,statusCheckRollup || exit 4
`
			reviewFile(t, gh, script+fixture.body+"\n")
			if err := os.Chmod(gh, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("EXPECTED_GH_DIR", pr.Path)
			status := workspaceCall[gitPrStatus](t, p, pr, rpc{Op: "git.prStatus"})
			if status.Available != fixture.available || status.Found != fixture.found || status.Reason != fixture.reason || (status.PR != nil) != fixture.found {
				t.Fatalf("probe: %+v", status)
			}
			if pr := status.PR; pr != nil && fixture.name == "empty_checks" {
				if pr.Checks == nil || len(pr.Checks) != 0 || pr.Summary != (gitPrSummary{}) {
					t.Fatalf("empty checks: %+v", pr)
				}
			} else if pr != nil {
				if pr.Number != 7 || pr.Title != "Feature" || pr.State != "OPEN" || !pr.IsDraft || pr.Mergeable != "MERGEABLE" || pr.ReviewDecision != "APPROVED" || pr.HeadRefName != "feature" || pr.BaseRefName != "main" || len(pr.Checks) != 5 || pr.Summary != (gitPrSummary{Total: 5, Passed: 2, Failed: 1, Pending: 2}) {
					t.Fatalf("normalized PR: %+v", pr)
				}
				if pr.Checks[0].URL != "https://github.com/example/repo/actions/runs/7" || pr.Checks[2] != (gitPrCheck{Name: "legacy", Status: "COMPLETED", Conclusion: "FAILURE", URL: "https://example.org/status"}) || pr.Checks[3].Status != "PENDING" {
					t.Fatalf("normalized checks: %+v", pr.Checks)
				}
			}
		})
	}
}
