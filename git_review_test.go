package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func reviewGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=iAgent Test", "-c", "user.email=test@localhost", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func reviewFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
func readReviewStatus(t *testing.T, p project) gitReviewStatus {
	t.Helper()
	got, err := gitReviewRPC(t.Context(), p, rpc{Op: "git.status"})
	if err != nil {
		t.Fatal(err)
	}
	return got.(gitReviewStatus)
}
func readReviewDiff(t *testing.T, p project, path, stage string, previous ...string) gitPatch {
	t.Helper()
	q := rpc{Op: "git.diff", Stage: stage, Path: path}
	if len(previous) > 0 {
		q.Target = previous[0]
	}
	got, err := gitReviewRPC(t.Context(), p, q)
	if err != nil {
		t.Fatal(path, stage, err)
	}
	return got.(gitPatch)
}

func TestGitReviewLargeStatusAndDiff(t *testing.T) {
	_, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	reviewGit(t, pr.Path, "config", "core.longpaths", "true")
	reviewFile(t, filepath.Join(pr.Path, "shared.txt"), strings.Repeat("很长的 Git 差异行，仍然保留 UTF-8 输出\n", 40000))
	dir := pr.Path
	for range 4 {
		dir = filepath.Join(dir, strings.Repeat("d", 175))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 1600 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d.txt", i)), []byte("change\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reviewGit(t, pr.Path, "add", "--", ".")
	status := readReviewStatus(t, pr)
	if !status.Truncated || len(status.Changes) != gitListLimit || !status.CanCommit || status.IndexHash == "" {
		t.Fatalf("large status did not return its capped list and complete index state: changes=%d truncated=%t canCommit=%t hash=%q",
			len(status.Changes), status.Truncated, status.CanCommit, status.IndexHash)
	}
	for _, change := range status.Changes {
		if _, err := os.Stat(filepath.Join(pr.Path, filepath.FromSlash(change.Path))); err != nil {
			t.Fatalf("status returned an incomplete path: %s: %v", change.Path, err)
		}
	}
	patch := readReviewDiff(t, pr, "shared.txt", "staged")
	if !patch.Truncated || patch.Binary || !utf8.ValidString(patch.Patch) || len(patch.Patch) > gitPatchLimit+utf8.UTFMax || !strings.Contains(patch.Patch, "差异行") {
		t.Fatalf("unexpected capped patch: size=%d truncated=%t binary=%t", len(patch.Patch), patch.Truncated, patch.Binary)
	}
}

func TestGitRecordWriterBoundsIncompleteRecords(t *testing.T) {
	var visited []string
	out := &gitRecordWriter{visit: func(record []byte) { visited = append(visited, string(record)) }}
	for _, chunk := range []string{"first\x00part", "ial\x00"} {
		if n, err := out.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("write returned %d, %v", n, err)
		}
	}
	if !slices.Equal(visited, []string{"first\x00", "partial\x00"}) {
		t.Fatalf("incorrect split records: %q", visited)
	}
	if _, err := out.Write(bytes.Repeat([]byte{'x'}, gitRecordLimit)); err != nil {
		t.Fatal(err)
	}
	if n, err := out.Write([]byte{0}); err == nil || n != 0 || len(visited) != 2 {
		t.Fatalf("oversized record was accepted: consumed=%d visits=%d err=%v", n, len(visited), err)
	}
}

func TestGitReadRepoRecordsWaitsBoundedTimeForInheritedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("inherited stdout fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "git-fixture")
	reviewFile(t, script, `#!/bin/sh
sleep 15 &
printf '%s' "$!" > child.pid
printf 'first\000second\000'
`)
	if err := os.Chmod(script, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		raw, err := os.ReadFile(filepath.Join(dir, "child.pid"))
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(string(raw))
		if err != nil {
			return
		}
		if child, err := os.FindProcess(pid); err == nil {
			_ = child.Kill()
			_ = child.Release()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	review := &gitReview{binary: script, directory: dir, root: dir}
	var visited []string
	err := review.readRepoRecords(ctx, nil, func(record []byte) { visited = append(visited, string(record)) })
	if !errors.Is(err, exec.ErrWaitDelay) || !slices.Equal(visited, []string{"first\x00", "second\x00"}) {
		t.Fatalf("read did not honor WaitDelay after the child exited: records=%q err=%v", visited, err)
	}
}

func TestGitReadsRejectUnsafeFilterOverrideKeys(t *testing.T) {
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	reviewGit(t, pr.Path, "config", "filter.with=equals.clean", "cat")
	p := workspacePeer(t, w)
	for _, q := range []rpc{
		{Op: "git.status"},
		{Op: "git.diff", Path: "shared.txt", Stage: "unstaged"},
		{Op: "git.branches"},
		{Op: "worktree.list"},
	} {
		rejectWorkspaceCall(t, p, pr, q, "Git 过滤器配置无法安全读取")
	}
}

func TestGitReviewScopesChangesAndSeparatesIndex(t *testing.T) {
	w, root := projectForTest(t)
	if none := readReviewStatus(t, root); none.Repository || none.Changes == nil {
		t.Fatalf("outside repo: %+v", none)
	}
	reviewGit(t, root.Path, "init", "-b", "main")
	if unborn := readReviewStatus(t, root); !unborn.Repository || unborn.Branch != "main" || len(unborn.Changes) != 0 {
		t.Fatalf("unborn: %+v", unborn)
	}
	dir := filepath.Join(root.Path, "scope")
	makeFile := func(name, content string) { reviewFile(t, filepath.Join(dir, name), content) }
	makeFile("both.txt", "base\n")
	makeFile("before.go", "first\nsecond\nthird\n")
	makeFile("gone.txt", "remove\n")
	makeFile("bin.dat", "\x00\x01")
	reviewFile(t, filepath.Join(root.Path, "secret.txt"), "outside\n")
	reviewGit(t, root.Path, "add", ".")
	reviewGit(t, root.Path, "commit", "-qm", "base")
	sub, err := w.grant(dir)
	if err != nil {
		t.Fatal(err)
	}
	makeFile("both.txt", "index\n")
	reviewGit(t, dir, "add", "both.txt")
	makeFile("both.txt", "worktree\n")
	reviewGit(t, dir, "mv", "before.go", "after.go")
	makeFile("bin.dat", "\x00\x02\x03")
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	makeFile("-new [x].txt", "正文\nsecond")
	makeFile("picture.dat", "\x00\x01")
	makeFile("big.txt", strings.Repeat("汉", gitPatchLimit))
	reviewFile(t, filepath.Join(root.Path, "secret.txt"), "outside edits\n")
	indexPath := filepath.Join(root.Path, ".git", "index")
	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	status := readReviewStatus(t, sub)
	if !status.Repository || status.Branch != "main" || status.Truncated || !status.CanCommit || len(status.IndexHash) != 64 {
		t.Fatalf("status: %+v", status)
	}
	all := map[string]gitChange{}
	for _, c := range status.Changes {
		all[c.Group+"/"+c.Path] = c
		if strings.Contains(c.Path, "secret") || strings.Contains(c.PreviousPath, "secret") {
			t.Fatal(c)
		}
	}
	if len(all) != 8 || all["staged/after.go"].PreviousPath != "before.go" || all["unstaged/gone.txt"].Status != "deleted" || all["staged/both.txt"].Status != "modified" || all["untracked/-new [x].txt"].Status != "untracked" {
		t.Fatalf("%#v", all)
	}
	if patch := readReviewDiff(t, sub, "both.txt", "staged"); !strings.Contains(patch.Patch, "-base\n+index") || strings.Contains(patch.Patch, "worktree") {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "both.txt", "unstaged"); !strings.Contains(patch.Patch, "-index\n+worktree") || strings.Contains(patch.Patch, "scope/") {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "after.go", "staged", "before.go"); !strings.Contains(patch.Patch, "rename from before.go") || !strings.Contains(patch.Patch, "rename to after.go") {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "gone.txt", "unstaged"); !strings.Contains(patch.Patch, "-remove") {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "-new [x].txt", "untracked"); !strings.Contains(patch.Patch, "+正文\n+second\n\\ No newline") {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "bin.dat", "unstaged"); !patch.Binary {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "picture.dat", "untracked"); !patch.Binary {
		t.Fatal(patch)
	}
	if patch := readReviewDiff(t, sub, "big.txt", "untracked"); !patch.Truncated || patch.Binary || len(patch.Patch) > gitPatchLimit+3 {
		t.Fatal("large UTF-8 preview", patch.Truncated, patch.Binary, len(patch.Patch))
	}
	for _, path := range []string{"../secret.txt", ".git/config", "secret.txt"} {
		if _, err := gitReviewRPC(t.Context(), sub, rpc{Op: "git.diff", Stage: "unstaged", Path: path}); err == nil {
			t.Fatal("accepted out-of-scope path", path)
		}
	}
	after, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("preview modified index", err)
	}
	afterInfo, err := os.Stat(indexPath)
	if err != nil || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("preview rewrote index", err)
	}
	if err := os.Remove(filepath.Join(dir, "-new [x].txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := gitReviewRPC(t.Context(), sub, rpc{Op: "git.diff", Stage: "untracked", Path: "-new [x].txt"}); err == nil {
		t.Fatal("missing change")
	}
	// A staged rename that crosses the project boundary must not reveal the old
	// name or any out-of-scope before-image.
	reviewGit(t, root.Path, "mv", "secret.txt", "scope/arrived.txt")
	changed := readReviewStatus(t, sub)
	for _, item := range changed.Changes {
		if item.Path == "arrived.txt" && item.PreviousPath != "" {
			t.Fatal(item)
		}
	}
	patch := readReviewDiff(t, sub, "arrived.txt", "staged")
	if strings.Contains(patch.Patch, "secret.txt") {
		t.Fatal("leaked outside name", patch.Patch)
	}
}

func TestGitReviewConflictAndNoExecution(t *testing.T) {
	_, pr := projectForTest(t)
	reviewGit(t, pr.Path, "init", "-b", "main")
	path := filepath.Join(pr.Path, "demo.txt")
	reviewFile(t, path, "base\n")
	reviewGit(t, pr.Path, "add", ".")
	reviewGit(t, pr.Path, "commit", "-qm", "base")
	reviewGit(t, pr.Path, "switch", "-c", "other")
	reviewFile(t, path, "other\n")
	reviewGit(t, pr.Path, "commit", "-qam", "other")
	reviewGit(t, pr.Path, "switch", "main")
	reviewFile(t, path, "ours\n")
	reviewGit(t, pr.Path, "commit", "-qam", "ours")
	cmd := exec.Command("git", "-c", "user.name=iAgent Test", "-c", "user.email=test@localhost", "merge", "other")
	cmd.Dir = pr.Path
	if err := cmd.Run(); err == nil {
		t.Fatal("fixture had no conflict")
	}
	conflicted := readReviewStatus(t, pr)
	found := false
	for _, c := range conflicted.Changes {
		if c.Path == "demo.txt" && c.Group == "conflict" {
			found = true
		}
	}
	if !found {
		t.Fatal("unmerged path missing")
	}
	if conflicted.CanCommit {
		t.Fatal("conflicted status allows committing")
	}
	rejectGitWrite(t, &agent{}, pr, rpc{Op: "git.commit", Text: "merge", Version: conflicted.Head + ":" + conflicted.IndexHash}, "存在未解决的合并冲突")
	if patch := readReviewDiff(t, pr, "demo.txt", "conflict"); !strings.Contains(patch.Patch, "ours") || !strings.Contains(patch.Patch, "other") {
		t.Fatal(patch)
	}
	reviewGit(t, pr.Path, "merge", "--abort")
	reviewGit(t, pr.Path, "checkout", "--detach")
	if readReviewStatus(t, pr).Branch != "HEAD（已分离）" {
		t.Fatal("detached branch")
	}
	if runtime.GOOS != "windows" {
		reviewFile(t, filepath.Join(pr.Path, ".gitattributes"), "*.txt filter=demo diff=probe\n")
		reviewGit(t, pr.Path, "config", "filter.demo.clean", "touch SHOULD_NOT_EXIST; cat")
		reviewGit(t, pr.Path, "config", "filter.demo.required", "true")
		reviewGit(t, pr.Path, "config", "diff.probe.textconv", "touch SHOULD_NOT_EXIST")
		reviewGit(t, pr.Path, "config", "core.fsmonitor", "./monitor")
		reviewFile(t, path, "worktree\n")
		patch := readReviewDiff(t, pr, "demo.txt", "unstaged")
		if !strings.Contains(patch.Patch, "worktree") {
			t.Fatal(patch)
		}
		if _, err := os.Stat(filepath.Join(pr.Path, "SHOULD_NOT_EXIST")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("preview ran external programs")
		}
		link := filepath.Join(pr.Path, "link")
		if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), link); err != nil {
			t.Fatal(err)
		}
		if patch := readReviewDiff(t, pr, "link", "untracked"); !strings.Contains(patch.Patch, "outside") {
			t.Fatal(patch)
		}
	}
}

func writeReviewStatus(t *testing.T, a *agent, pr project, q rpc) gitReviewStatus {
	t.Helper()
	value, err := a.gitWriteRPC(t.Context(), pr, q)
	if err != nil {
		t.Fatalf("%+v: %v", q, err)
	}
	return value.(gitReviewStatus)
}

func rejectGitWrite(t *testing.T, a *agent, pr project, q rpc, want string) {
	t.Helper()
	if _, err := a.gitWriteRPC(t.Context(), pr, q); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s should fail with %q, got %v", q.Op, want, err)
	}
}

func TestGitWriteStageAndUnstageScopedChanges(t *testing.T) {
	w, repo := projectForTest(t)
	reviewGit(t, repo.Path, "init", "-b", "main")
	dir := filepath.Join(repo.Path, "scope")
	for _, path := range []string{"scope/modified.txt", "scope/deleted.txt", "scope/before.txt", "outside.txt"} {
		reviewFile(t, filepath.Join(repo.Path, path), "base\n")
	}
	reviewGit(t, repo.Path, "add", ".")
	reviewGit(t, repo.Path, "commit", "-qm", "base")
	pr, err := w.grant(dir)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan workEvent, 8)
	a := &agent{peers: map[string]*peer{"review": {events: events}}}
	base := readReviewStatus(t, pr)
	reviewFile(t, filepath.Join(dir, "modified.txt"), "changed\n")
	if err := os.Remove(filepath.Join(dir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	reviewFile(t, filepath.Join(dir, "-new [x].txt"), "new\n")
	reviewFile(t, filepath.Join(repo.Path, "outside.txt"), "outside changed\n")
	if changed := readReviewStatus(t, pr); changed.IndexHash != base.IndexHash || changed.CanCommit {
		t.Fatalf("worktree changes affected the index version: %+v", changed)
	}
	previousHash := base.IndexHash
	for _, path := range []string{"modified.txt", "deleted.txt", "-new [x].txt"} {
		status := writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Path: path})
		if !status.CanCommit || status.Head != base.Head || status.IndexHash == previousHash {
			t.Fatalf("staging %s: %+v", path, status)
		}
		previousHash = status.IndexHash
	}
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-status"); cached != "A\tscope/-new [x].txt\nD\tscope/deleted.txt\nM\tscope/modified.txt" {
		t.Fatalf("single-file staging: %q", cached)
	}
	writeReviewStatus(t, a, pr, rpc{Op: "git.unstage", Path: "modified.txt"})
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-only"); strings.Contains(cached, "modified.txt") {
		t.Fatal(cached)
	}
	if err := os.Rename(filepath.Join(dir, "before.txt"), filepath.Join(dir, "after.txt")); err != nil {
		t.Fatal(err)
	}
	writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Path: "after.txt", Target: "before.txt"})
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-status", "-M"); !strings.Contains(cached, "R100\tscope/before.txt\tscope/after.txt") {
		t.Fatal(cached)
	}
	writeReviewStatus(t, a, pr, rpc{Op: "git.unstage", Path: "after.txt", Target: "before.txt"})
	all := writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Stage: "all"})
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-only", "--no-renames"); cached != "scope/-new [x].txt\nscope/after.txt\nscope/before.txt\nscope/deleted.txt\nscope/modified.txt" {
		t.Fatalf("stage all: %q", cached)
	}
	reviewGit(t, repo.Path, "add", "outside.txt")
	outsideStaged := readReviewStatus(t, pr)
	if outsideStaged.IndexHash == all.IndexHash || outsideStaged.CanCommit {
		t.Fatalf("out-of-scope staged content: %+v", outsideStaged)
	}
	rejectGitWrite(t, a, pr, rpc{Op: "git.commit", Text: "scoped", Version: outsideStaged.Head + ":" + outsideStaged.IndexHash}, "暂存区包含项目外的改动")
	writeReviewStatus(t, a, pr, rpc{Op: "git.unstage", Stage: "all"})
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-only"); cached != "outside.txt" {
		t.Fatalf("unstage all: %q", cached)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "modified.txt")); err != nil || string(data) != "changed\n" {
		t.Fatalf("unstage touched working tree: %q %v", data, err)
	}
	if len(events) != 8 {
		t.Fatalf("expected a file event per successful mutation, got %d", len(events))
	}
	for range 8 {
		if event := <-events; event.Event != "fs" || event.Project != pr.ID {
			t.Fatal(event)
		}
	}
	for _, path := range []string{"", ".", "..", "../outside", filepath.Join(dir, "modified.txt"), "nested/.GiT/index"} {
		rejectGitWrite(t, a, pr, rpc{Op: "git.stage", Path: path}, "请选择项目内的 Git 改动")
	}
	rejectGitWrite(t, a, pr, rpc{Op: "git.unstage", Stage: "all", Target: "../outside"}, "请选择项目内的 Git 改动")
}

func TestGitWriteUnbornIndex(t *testing.T) {
	_, pr := projectForTest(t)
	a := &agent{}
	reviewGit(t, pr.Path, "init", "-b", "main")
	path := filepath.Join(pr.Path, "new.txt")
	reviewFile(t, path, "")
	reviewFile(t, filepath.Join(pr.Path, "nested", "other.txt"), "another new file\n")
	empty := readReviewStatus(t, pr)
	if empty.Head != "" || empty.CanCommit || len(empty.IndexHash) != 64 {
		t.Fatal(empty)
	}
	reviewGit(t, pr.Path, "add", "-N", "new.txt")
	intent := readReviewStatus(t, pr)
	staged := writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Path: "new.txt"})
	if staged.Head != "" || !staged.CanCommit || intent.CanCommit || staged.IndexHash == intent.IndexHash {
		t.Fatalf("intent to add: %+v, staged: %+v", intent, staged)
	}
	reviewFile(t, path, "new working copy\n")
	if status := writeReviewStatus(t, a, pr, rpc{Op: "git.unstage", Path: "new.txt"}); status.IndexHash != empty.IndexHash || status.CanCommit {
		t.Fatal(status)
	}
	writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Stage: "all"})
	if files := reviewGit(t, pr.Path, "ls-files"); files != "nested/other.txt\nnew.txt" {
		t.Fatal(files)
	}
	if status := writeReviewStatus(t, a, pr, rpc{Op: "git.unstage", Stage: "all"}); status.IndexHash != empty.IndexHash || status.CanCommit {
		t.Fatal(status)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "new working copy\n" {
		t.Fatalf("unstage touched working tree: %q %v", got, err)
	}
	if files := reviewGit(t, pr.Path, "ls-files"); files != "" {
		t.Fatal(files)
	}
	reviewGit(t, pr.Path, "config", "user.name", "iAgent Test")
	reviewGit(t, pr.Path, "config", "user.email", "test@localhost")
	reviewGit(t, pr.Path, "config", "commit.gpgSign", "false")
	first := writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Stage: "all"})
	got, err := a.gitWriteRPC(t.Context(), pr, rpc{Op: "git.commit", Text: "第一次提交", Version: ":" + first.IndexHash})
	if err != nil || got.(gitCommitResult).Subject != "第一次提交" {
		t.Fatalf("unborn commit: %+v %v", got, err)
	}
	commit := got.(gitCommitResult).FullHash
	if parents := reviewGit(t, pr.Path, "rev-list", "--parents", "-1", "HEAD"); parents != commit {
		t.Fatalf("unborn commit did not create a root: %q", parents)
	}
	if status := reviewGit(t, pr.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty index after first commit: %q", status)
	}
}

func TestGitWriteCommitVerifiesIndexVersion(t *testing.T) {
	_, pr := projectForTest(t)
	reviewGit(t, pr.Path, "init", "-b", "main")
	reviewGit(t, pr.Path, "config", "user.name", "iAgent Test")
	reviewGit(t, pr.Path, "config", "user.email", "test@localhost")
	reviewGit(t, pr.Path, "config", "commit.gpgSign", "false")
	reviewGit(t, pr.Path, "commit", "--allow-empty", "-qm", "base")
	a := &agent{}
	file := filepath.Join(pr.Path, "file.txt")
	reviewFile(t, file, "before\n")
	initial := writeReviewStatus(t, a, pr, rpc{Op: "git.stage", Path: "file.txt"})
	q := rpc{Op: "git.commit", Text: "  提交内容\n\n正文\n", Version: initial.Head + ":" + initial.IndexHash}
	for _, text := range []string{" \n ", "first\x00line", strings.Repeat("字", 2731)} {
		invalid := q
		invalid.Text = text
		rejectGitWrite(t, a, pr, invalid, "提交说明")
	}
	missing := q
	missing.Version = ""
	rejectGitWrite(t, a, pr, missing, "暂存区或分支已发生变化")
	reviewFile(t, file, "updated index\n")
	reviewGit(t, pr.Path, "add", "file.txt")
	rejectGitWrite(t, a, pr, q, "暂存区或分支已发生变化")
	updated := readReviewStatus(t, pr)
	q.Version = updated.Head + ":" + updated.IndexHash
	reviewGit(t, pr.Path, "commit", "--only", "--allow-empty", "-qm", "external commit")
	advanced := readReviewStatus(t, pr)
	if updated.Head == advanced.Head || updated.IndexHash != advanced.IndexHash {
		t.Fatalf("external HEAD-only update: %+v, %+v", updated, advanced)
	}
	rejectGitWrite(t, a, pr, q, "暂存区或分支已发生变化")
	q.Version = advanced.Head + ":" + advanced.IndexHash
	reviewGit(t, pr.Path, "switch", "-c", "same-head")
	otherBranch := readReviewStatus(t, pr)
	if advanced.Head != otherBranch.Head || advanced.IndexHash == otherBranch.IndexHash {
		t.Fatalf("same-HEAD branch switch: %+v, %+v", advanced, otherBranch)
	}
	rejectGitWrite(t, a, pr, q, "暂存区或分支已发生变化")
	reviewGit(t, pr.Path, "switch", "main")
	reviewGit(t, pr.Path, "config", "user.useConfigOnly", "true")
	reviewGit(t, pr.Path, "config", "user.name", "")
	reviewGit(t, pr.Path, "config", "user.email", "")
	rejectGitWrite(t, a, pr, q, "尚未配置 Git 作者信息")
	reviewGit(t, pr.Path, "config", "user.name", "iAgent Test")
	reviewGit(t, pr.Path, "config", "user.email", "test@localhost")
	value, err := a.gitWriteRPC(t.Context(), pr, q)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(gitCommitResult)
	want := reviewGit(t, pr.Path, "rev-parse", "HEAD")
	if result.FullHash != want || result.Commit == "" || !strings.HasPrefix(want, result.Commit) ||
		result.Branch != "main" || result.Subject != "提交内容" || result.Status.Head != want || result.Status.CanCommit || len(result.Status.Changes) != 0 {
		t.Fatalf("commit result: %+v", result)
	}
	if got := reviewGit(t, pr.Path, "log", "-1", "--format=%B"); got != "提交内容\n\n正文" {
		t.Fatalf("commit message: %q", got)
	}
	q.Version = result.Status.Head + ":" + result.Status.IndexHash
	rejectGitWrite(t, a, pr, q, "没有已暂存的改动可提交")
}

func TestGitWritesSerializeConcurrentCommits(t *testing.T) {
	_, pr := projectForTest(t)
	reviewGit(t, pr.Path, "init", "-b", "main")
	reviewGit(t, pr.Path, "config", "user.name", "iAgent Test")
	reviewGit(t, pr.Path, "config", "user.email", "test@localhost")
	reviewGit(t, pr.Path, "config", "commit.gpgSign", "false")
	reviewFile(t, filepath.Join(pr.Path, "file.txt"), "staged content")
	reviewGit(t, pr.Path, "add", ".")
	staged := readReviewStatus(t, pr)
	q := rpc{Op: "git.commit", Text: "commit once", Version: staged.Head + ":" + staged.IndexHash}
	events := make(chan workEvent, 2)
	a := &agent{peers: map[string]*peer{"review": {events: events}}}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := a.gitWriteRPC(t.Context(), pr, q)
			results <- err
		}()
	}
	successes, stale := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if strings.Contains(err.Error(), "暂存区或分支已发生变化") {
			stale++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || stale != 1 || len(events) != 1 {
		t.Fatalf("commits=%d stale=%d events=%d", successes, stale, len(events))
	}
}

func TestGitCommitUsesVerifiedIndexSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git wrapper uses a POSIX shell")
	}
	w, repo := projectForTest(t)
	seedWorkspaceGit(t, repo)
	reviewFile(t, filepath.Join(repo.Path, "scope", "approved.txt"), "reviewed\n")
	reviewFile(t, filepath.Join(repo.Path, "unreviewed.txt"), "not in the approved project\n")
	pr, err := w.grant(filepath.Join(repo.Path, "scope"))
	if err != nil {
		t.Fatal(err)
	}
	reviewGit(t, repo.Path, "add", "scope/approved.txt")
	reviewGit(t, repo.Path, "update-index", "--split-index")
	staged := readReviewStatus(t, pr)
	if !staged.CanCommit {
		t.Fatalf("could not review scoped index: %+v", staged)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	reviewFile(t, wrapper, `#!/bin/sh
for arg do
    case "$arg" in
        write-tree|commit)
            (unset GIT_INDEX_FILE; "$REAL_GIT" -C "$REVIEW_REPO" add -- unreviewed.txt) || exit
            break ;;
    esac
done
exec "$REAL_GIT" "$@"
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("REVIEW_REPO", repo.Path)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := workspacePeer(t, w)
	result := workspaceCall[gitCommitResult](t, p, pr, rpc{Op: "git.commit", Text: "reviewed only", Version: staged.Head + ":" + staged.IndexHash})
	if committed := reviewGit(t, repo.Path, "diff-tree", "--no-commit-id", "--name-only", "-r", result.FullHash); committed != "scope/approved.txt" {
		t.Fatalf("commit used unreviewed staged content: %q", committed)
	}
	if cached := reviewGit(t, repo.Path, "diff", "--cached", "--name-only"); cached != "unreviewed.txt" {
		t.Fatalf("concurrent staging was lost: %q", cached)
	}
}

func TestGitCommitFromDetachedHead(t *testing.T) {
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	parent := reviewGit(t, pr.Path, "rev-parse", "HEAD")
	reviewGit(t, pr.Path, "checkout", "--detach", "HEAD")
	reviewFile(t, filepath.Join(pr.Path, "new.txt"), "detached update\n")
	p := workspacePeer(t, w)
	staged := workspaceCall[gitReviewStatus](t, p, pr, rpc{Op: "git.stage", Path: "new.txt"})
	result := workspaceCall[gitCommitResult](t, p, pr, rpc{Op: "git.commit", Text: "detached commit", Version: staged.Head + ":" + staged.IndexHash})
	if head := reviewGit(t, pr.Path, "rev-parse", "HEAD"); head != result.FullHash {
		t.Fatalf("detached HEAD = %s, want %s", head, result.FullHash)
	}
	if refs := reviewGit(t, pr.Path, "rev-parse", "refs/heads/main", "HEAD^"); refs != parent+"\n"+parent {
		t.Fatalf("detached commit moved the branch or used the wrong parent: %q", refs)
	}
	if status := reviewGit(t, pr.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty index after detached commit: %q", status)
	}
}

func TestGitWritesCancelWhileQueued(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	unlock, err := p.a.lockGit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// There is no Git binary to discover while a cancelled write waits.
	t.Setenv("PATH", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, operation := range []struct {
		name string
		call func() error
	}{
		{"git.stage", func() error {
			_, err := p.a.gitWriteRPC(ctx, pr, rpc{Op: "git.stage", Path: "file.txt"})
			return err
		}},
		{"git.checkout", func() error {
			_, err := p.a.gitCheckoutRPC(ctx, pr, rpc{Op: "git.checkout", Name: "main"})
			return err
		}},
		{"worktree.create", func() error {
			_, err := p.a.worktreeRPC(ctx, pr, rpc{Op: "worktree.create", Name: "feature"})
			return err
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- operation.call() }()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("queued operation invoked Git or returned the wrong error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("cancelled Git write kept waiting for the lock")
			}
		})
	}
}
