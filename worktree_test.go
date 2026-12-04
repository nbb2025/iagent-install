package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func workspacePeer(t *testing.T, w *workspaces) *peer {
	t.Helper()
	p := &peer{
		ctx: t.Context(), active: "relay", user: 1, validated: time.Now(),
		events: make(chan workEvent, 32), updates: make(chan struct{}, 1),
	}
	p.a = &agent{ctx: t.Context(), projects: w, peers: map[string]*peer{"test": p}}
	return p
}

func workspaceCall[T any](t *testing.T, p *peer, pr project, q rpc) T {
	t.Helper()
	q.Project = pr.ID
	value, err := p.call(q, p.active)
	if err != nil {
		t.Fatalf("%s: %v", q.Op, err)
	}
	result, ok := value.(T)
	if !ok {
		t.Fatalf("%s returned %T", q.Op, value)
	}
	return result
}

func rejectWorkspaceCall(t *testing.T, p *peer, pr project, q rpc, want string) {
	t.Helper()
	q.Project = pr.ID
	if got, err := p.call(q, p.active); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s = (%+v, %v), want error containing %q", q.Op, got, err, want)
	}
}

func seedWorkspaceGit(t *testing.T, pr project) {
	t.Helper()
	reviewGit(t, pr.Path, "init", "-b", "main")
	reviewGit(t, pr.Path, "config", "user.name", "iAgent Test")
	reviewGit(t, pr.Path, "config", "user.email", "test@localhost")
	reviewFile(t, filepath.Join(pr.Path, "shared.txt"), "base\n")
	reviewGit(t, pr.Path, "add", "shared.txt")
	reviewGit(t, pr.Path, "commit", "-qm", "base")
}

func TestManagedWorktreeLifecycle(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	list := func(pr project) worktreeList {
		return workspaceCall[worktreeList](t, p, pr, rpc{Op: "worktree.list"})
	}
	if raw, err := json.Marshal(list(pr)); err != nil || string(raw) != `{"repository":false,"branches":[],"worktrees":[]}` {
		t.Fatalf("non-repository response: %s, %v", raw, err)
	}
	seedWorkspaceGit(t, pr)
	create := rpc{Op: "worktree.create", Name: "feat/worktree", Target: "main"}
	result := workspaceCall[worktreeCreateResult](t, p, pr, create)
	worktree := result.Project
	wantMeta := projectWorktree{ParentProject: pr.ID, RepoRoot: pr.Path, Branch: "feat/worktree", BaseBranch: "main", Managed: true}
	if worktree.Worktree == nil || *worktree.Worktree != wantMeta || result.Path != worktree.Path || result.Branch != wantMeta.Branch || result.BaseBranch != "main" || worktree.Name != filepath.Base(pr.Path) {
		t.Fatalf("created worktree: %+v, metadata: %+v", result, worktree.Worktree)
	}
	rel, err := filepath.Rel(w.defaultPath, worktree.Path)
	components := strings.Split(rel, string(filepath.Separator))
	if err != nil || len(components) != 3 || components[0] != ".worktrees" || components[1] != "demo-"+digest([]byte(pathKey(pr.Path)))[:8] || !strings.HasPrefix(components[2], "feat-worktree-") || len(components[2]) != len("feat-worktree-")+4 {
		t.Fatalf("unexpected storage path %q (%v)", rel, err)
	}
	if again, err := w.grant(worktree.Path); err != nil || again.Worktree == nil || *again.Worktree != wantMeta || again.ID != worktree.ID {
		t.Fatalf("reopened worktree: %+v, %v", again, err)
	}
	select {
	case e := <-p.events:
		if e.Event != "state.changed" {
			t.Fatalf("create event: %+v", e)
		}
	default:
		t.Fatal("create did not broadcast a state change")
	}
	browse, err := w.browse(w.defaultPath, false)
	if err != nil || !reflect.DeepEqual(browse.(map[string]any)["directories"], []string{"demo"}) {
		t.Fatalf("browse managed storage: %+v, %v", browse, err)
	}
	externalPath := filepath.Join(t.TempDir(), "external tree")
	reviewGit(t, pr.Path, "worktree", "add", "--detach", externalPath)
	external, err := w.grant(externalPath)
	if err != nil {
		t.Fatal(err)
	}
	data := list(worktree)
	if !data.Repository || data.RepoRoot != pr.Path || data.CurrentBranch != "feat/worktree" || data.DefaultBranch != "main" || len(data.Worktrees) != 3 || len(data.Branches) != 2 {
		t.Fatalf("worktree list: %+v", data)
	}
	byPath := map[string]worktreeEntry{}
	for _, entry := range data.Worktrees {
		byPath[pathKey(entry.Path)] = entry
		if entry.Dirty || entry.Head == "" {
			t.Fatalf("expected a clean checkout: %+v", entry)
		}
	}
	if main := byPath[pathKey(pr.Path)]; !main.Main || main.ProjectID != pr.ID || main.Branch != "main" {
		t.Fatalf("main: %+v", main)
	}
	if entry := byPath[pathKey(worktree.Path)]; !entry.Managed || entry.Main || entry.ProjectID != worktree.ID || entry.Branch != wantMeta.Branch || entry.BaseBranch != wantMeta.BaseBranch || entry.ParentProject != pr.ID {
		t.Fatalf("registered checkout: %+v", entry)
	}
	if entry := byPath[pathKey(external.Path)]; entry.Managed || entry.Main || entry.ProjectID != external.ID || entry.Branch != "" {
		t.Fatalf("detached checkout: %+v", entry)
	}
	for _, branch := range data.Branches {
		wantCurrent := branch.Name == "feat/worktree"
		wantPath := pr.Path
		if wantCurrent {
			wantPath = worktree.Path
		}
		if branch.Current != wantCurrent || pathKey(branch.CheckedOutAt) != pathKey(wantPath) {
			t.Fatalf("branch: %+v", branch)
		}
	}
	rejectWorkspaceCall(t, p, pr, create, "分支已存在")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "worktree.create", Name: "bad-base", Target: "main~0"}, "基线分支不存在")
	rejectWorkspaceCall(t, p, external, rpc{Op: "worktree.remove", Allow: true}, "只能移除")
	if _, err = w.files(worktree, "files.list", ".", "", "", ""); err != nil {
		t.Fatal(err)
	}
	reviewFile(t, filepath.Join(worktree.Path, "untracked.txt"), "dirty")
	dirty := false
	for _, entry := range list(pr).Worktrees {
		dirty = dirty || (entry.ProjectID == worktree.ID && entry.Dirty)
	}
	if !dirty {
		t.Fatal("worktree list omitted untracked files")
	}
	rejectWorkspaceCall(t, p, worktree, rpc{Op: "worktree.remove"}, "工作树包含未提交改动")
	got := workspaceCall[map[string]any](t, p, worktree, rpc{Op: "worktree.remove", Allow: true})
	if got["removed"] != true || got["parentProject"] != pr.ID || len(list(pr).Worktrees) != 2 || reviewGit(t, pr.Path, "branch", "--list", wantMeta.Branch) == "" {
		t.Fatalf("removed worktree: %+v", got)
	}
	if _, err = w.project(worktree.ID); err == nil {
		t.Fatal("deleted worktree is still authorized")
	}
	if _, err = os.Stat(worktree.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed directory: %v", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ids := range w.watched {
		if ids[worktree.ID] {
			t.Fatal("deleted worktree is still watched")
		}
	}
}

func TestWorktreeMergeVerifiedAndRemoved(t *testing.T) {
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	featureName := "new file.txt"
	if runtime.GOOS != "windows" {
		featureName = "new\tfile.txt"
	}
	reviewFile(t, filepath.Join(source.Path, featureName), "feature\n")
	reviewGit(t, source.Path, "add", "--", featureName)
	reviewGit(t, source.Path, "commit", "-qm", "feature")
	preview := func(target string) worktreeMergePreview {
		return workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview", Target: target})
	}
	old := preview("")
	if !old.CanMerge || old.SourceDirty || old.TargetDirty || old.Ahead != 1 || old.Behind != 0 || old.TargetBranch != "main" || old.SourceBranch != "feature" || old.Version != old.SourceHead+":"+old.TargetHead || old.Conflicts == nil || !reflect.DeepEqual(old.Files, []worktreeMergeFile{{"A", featureName}}) {
		t.Fatalf("initial preview: %+v", old)
	}
	reviewGit(t, main.Path, "switch", "-c", "other")
	if blocked := preview("main"); blocked.CanMerge || blocked.TargetCheckedOut {
		t.Fatalf("preview allowed merging into a branch that is not checked out: %+v", blocked)
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Target: "main", Version: old.Version}, "主工作目录当前不在目标分支")
	reviewGit(t, main.Path, "switch", "main")
	reviewFile(t, filepath.Join(main.Path, "main.txt"), "main\n")
	reviewFile(t, filepath.Join(source.Path, "dirty.txt"), "dirty\n")
	if dirty := preview("main"); dirty.CanMerge || !dirty.SourceDirty || !dirty.TargetDirty {
		t.Fatalf("dirty preview: %+v", dirty)
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Version: old.Version}, "当前工作树有未提交改动")
	if err := os.Remove(filepath.Join(source.Path, "dirty.txt")); err != nil {
		t.Fatal(err)
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Version: old.Version}, "目标主目录有未提交改动")
	reviewGit(t, main.Path, "add", "main.txt")
	reviewGit(t, main.Path, "commit", "-qm", "main progress")
	beforeObjects := reviewGit(t, main.Path, "count-objects", "-v")
	indexPath := filepath.Join(main.Path, ".git", "index")
	beforeIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	current := preview("main")
	if !current.CanMerge || current.Ahead != 1 || current.Behind != 1 || current.Version == old.Version {
		t.Fatalf("divergent preview: %+v", current)
	}
	if after := reviewGit(t, main.Path, "count-objects", "-v"); after != beforeObjects {
		t.Fatalf("preview wrote objects\nbefore: %s\nafter: %s", beforeObjects, after)
	}
	if after, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(after, beforeIndex) {
		t.Fatalf("preview changed index: %v", err)
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Target: "main"}, "分支状态已变化")
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Target: "main", Version: old.Version, Allow: true}, "分支状态已变化")
	terminal, stopped, closed := terminalForTest(t, source)
	p.a.terminals = map[string]*workTerminal{terminal.id: terminal}
	merged := workspaceCall[map[string]any](t, p, source, rpc{Op: "worktree.merge", Target: "main", Version: current.Version, Allow: true})
	if merged["merged"] != true || merged["targetBranch"] != "main" || merged["removedWorktree"] != true || merged["parentProject"] != main.ID || merged["commit"] != reviewGit(t, main.Path, "rev-parse", "--short", "HEAD") {
		t.Fatalf("merge result: %+v", merged)
	}
	if got := reviewGit(t, main.Path, "rev-parse", "HEAD^2"); got != current.SourceHead {
		t.Fatalf("merged commit %s, want %s", got, current.SourceHead)
	}
	if _, err := w.project(source.ID); err == nil {
		t.Fatal("merge cleanup retained authorization")
	}
	if _, err := os.Stat(source.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merge cleanup retained path: %v", err)
	}
	select {
	case <-closed:
	default:
		t.Fatal("merge cleanup did not close the worktree PTY")
	}
	if stopped.Err() == nil || len(p.a.terminals) != 0 {
		t.Fatal("merge cleanup retained the terminal or its shell")
	}
	foundFS := false
	for len(p.events) > 0 {
		e := <-p.events
		foundFS = foundFS || (e.Event == "fs" && e.Project == main.ID)
	}
	if !foundFS {
		t.Fatal("merged parent did not receive its fs event")
	}
}

func TestWorktreePreservesIgnoredFilesUntilForcedRemoval(t *testing.T) {
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	reviewFile(t, filepath.Join(main.Path, ".gitignore"), ".env\n")
	reviewGit(t, main.Path, "add", ".gitignore")
	reviewGit(t, main.Path, "commit", "-qm", "ignore environment files")
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	reviewFile(t, filepath.Join(source.Path, "feature.txt"), "feature\n")
	reviewGit(t, source.Path, "add", "feature.txt")
	reviewGit(t, source.Path, "commit", "-qm", "feature")
	env := filepath.Join(source.Path, ".env")
	reviewFile(t, env, "LOCAL=value\n")
	checkEnv := func() {
		t.Helper()
		if data, err := os.ReadFile(env); err != nil || string(data) != "LOCAL=value\n" {
			t.Fatalf("ignored file was lost or changed: %q, %v", data, err)
		}
		if _, err := w.project(source.ID); err != nil {
			t.Fatalf("worktree project was revoked: %v", err)
		}
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.remove"}, "工作树包含被忽略的本地文件（如 .env），请先备份或勾选强制清理")
	checkEnv()
	preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"})
	if !preview.CanMerge {
		t.Fatalf("ignored file blocked merge preview: %+v", preview)
	}
	merged := workspaceCall[map[string]any](t, p, source, rpc{Op: "worktree.merge", Allow: true, Version: preview.Version})
	if merged["merged"] != true || merged["removedWorktree"] != false {
		t.Fatalf("merge with ignored files: %+v", merged)
	}
	if head := reviewGit(t, main.Path, "rev-parse", "HEAD"); head != preview.SourceHead {
		t.Fatalf("merge did not advance the target to %s: %s", preview.SourceHead, head)
	}
	checkEnv()
	workspaceCall[map[string]any](t, p, source, rpc{Op: "worktree.remove", Allow: true})
	if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit force did not remove the ignored file: %v", err)
	}
}

func TestWorktreeRevocationReclaimsTerminalQuota(t *testing.T) {
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "terminal"}).Project
	p.a.terminals = make(map[string]*workTerminal)
	for i := range terminalLimit - 2 {
		id := randomID(27)
		projectID := main.ID
		if i >= terminalProjectLimit-1 {
			projectID = "other-" + strconv.Itoa((i-terminalProjectLimit+1)/terminalProjectLimit)
		}
		p.a.terminals[id] = &workTerminal{id: id, project: projectID}
	}
	var tabs []*workTerminal
	t.Cleanup(func() {
		for _, tab := range tabs {
			tab.stop()
			<-tab.done
		}
	})
	for range 2 {
		id := randomID(27)
		workspaceCall[map[string]any](t, p, source, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
		p.a.workMu.Lock()
		tabs = append(tabs, p.a.terminals[id])
		p.a.workMu.Unlock()
	}
	open := rpc{Op: "terminal.open", Terminal: randomID(27), Cols: 80, Rows: 24}
	rejectWorkspaceCall(t, p, main, open, "设备终端过多")
	workspaceCall[map[string]any](t, p, source, rpc{Op: "worktree.remove"})
	for _, tab := range tabs {
		select {
		case <-tab.done:
		default:
			t.Fatalf("worktree removal left PTY %s running", tab.id)
		}
		rejectWorkspaceCall(t, p, source, rpc{Op: "terminal.attach", Terminal: tab.id}, "未授权的项目目录")
	}
	workspaceCall[map[string]any](t, p, main, open)
	if _, err := p.call(rpc{Op: "terminal.close", Project: main.ID, Terminal: open.Terminal}, p.active); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeMergeConflicts(t *testing.T) {
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature", Target: "HEAD"}).Project
	for _, pr := range []project{main, source} {
		reviewFile(t, filepath.Join(pr.Path, "shared.txt"), pr.Name+pr.ID+"\n")
		reviewGit(t, pr.Path, "commit", "-qam", "edit shared")
	}
	preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"})
	if preview.CanMerge || preview.SourceDirty || preview.TargetDirty || preview.TargetBranch != "main" || !reflect.DeepEqual(preview.Conflicts, []string{"shared.txt"}) || !reflect.DeepEqual(preview.Files, []worktreeMergeFile{{"M", "shared.txt"}}) {
		t.Fatalf("conflicting preview: %+v", preview)
	}
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.merge", Version: preview.Version, Allow: true}, "分支存在合并冲突")
	if head := reviewGit(t, main.Path, "rev-parse", "HEAD"); head != preview.TargetHead {
		t.Fatalf("conflict changed target to %s", head)
	}
}

func TestWorktreeUnbornAndWorkspaceBoundary(t *testing.T) {
	w, main := projectForTest(t)
	p := workspacePeer(t, w)
	reviewGit(t, main.Path, "init", "-b", "main")
	rejectWorkspaceCall(t, p, main, rpc{Op: "worktree.create", Name: "first"}, "当前仓库尚无提交，请先完成首次提交后再创建 Worktree")
	seedWorkspaceGit(t, main)
	reviewGit(t, main.Path, "switch", "--orphan", "orphan")
	rejectWorkspaceCall(t, p, main, rpc{Op: "worktree.create", Name: "first"}, "当前分支尚无提交")
	if result := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "first", Target: "main"}); result.Branch != "first" || result.BaseBranch != "main" {
		t.Fatalf("create from explicit base with unborn HEAD: %+v", result)
	}
	if _, err := w.grantWorktree(w.private, projectWorktree{Managed: true}); err == nil {
		t.Fatal("granted the Agent private directory")
	}
	outer := project{Path: t.TempDir()}
	seedWorkspaceGit(t, outer)
	subDir := filepath.Join(outer.Path, "sub")
	if err := os.Mkdir(subDir, 0700); err != nil {
		t.Fatal(err)
	}
	sub, err := w.grant(subDir)
	if err != nil {
		t.Fatal(err)
	}
	rejectWorkspaceCall(t, p, sub, rpc{Op: "worktree.create", Name: "feature"}, "请先授权 Git 仓库根目录")
	rejectWorkspaceCall(t, p, sub, rpc{Op: "git.checkout", Name: "feature", Allow: true}, "请先授权 Git 仓库根目录")
}

func TestWorktreeWithRepositoryAtDefaultProjectsPath(t *testing.T) {
	w, _ := projectForTest(t)
	main, err := w.grant(w.defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	reviewFile(t, filepath.Join(source.Path, "feature.txt"), "feature\n")
	reviewGit(t, source.Path, "add", "feature.txt")
	reviewGit(t, source.Path, "commit", "-qm", "feature")
	preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"})
	if !preview.CanMerge || preview.TargetDirty {
		t.Fatalf("nested worktree made the target appear dirty: %+v", preview)
	}
	merged := workspaceCall[map[string]any](t, p, source, rpc{Op: "worktree.merge", Version: preview.Version})
	if merged["merged"] != true || merged["removedWorktree"] != false {
		t.Fatalf("fast-forward: %+v", merged)
	}
	if preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"}); preview.CanMerge || preview.Ahead != 0 {
		t.Fatalf("already merged: %+v", preview)
	}
}

func TestWorktreeCleanupFromLinkedProject(t *testing.T) {
	w, _ := projectForTest(t)
	main := project{Path: t.TempDir()}
	seedWorkspaceGit(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	reviewGit(t, main.Path, "worktree", "add", "-b", "first", linked)
	pr, err := w.grant(linked)
	if err != nil {
		t.Fatal(err)
	}
	p := workspacePeer(t, w)
	created := workspaceCall[worktreeCreateResult](t, p, pr, rpc{Op: "worktree.create", Name: "second"})
	if created.BaseBranch != "first" || created.Project.Worktree == nil || created.Project.Worktree.ParentProject != pr.ID {
		t.Fatalf("created from linked worktree: %+v", created)
	}
	rejectWorkspaceCall(t, p, created.Project, rpc{Op: "worktree.mergePreview", Target: "main"}, "请先授权 Git 主工作目录")
	if result := workspaceCall[map[string]any](t, p, created.Project, rpc{Op: "worktree.remove"}); result["removed"] != true || result["parentProject"] != pr.ID {
		t.Fatalf("linked worktree removal: %+v", result)
	}
}

func TestGitStageAllSkipsNestedManagedWorktrees(t *testing.T) {
	w, _ := projectForTest(t)
	main, err := w.grant(w.defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	created := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"})
	nested, err := filepath.Rel(main.Path, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	nested = filepath.ToSlash(nested)
	reviewFile(t, filepath.Join(main.Path, "own[1].txt"), "parent change\n")
	status := workspaceCall[gitReviewStatus](t, p, main, rpc{Op: "git.status"})
	if len(status.Changes) != 1 || status.Changes[0].Path != "own[1].txt" {
		t.Fatalf("parent status included worktree storage: %+v", status.Changes)
	}
	rejectWorkspaceCall(t, p, main, rpc{Op: "git.stage", Path: nested}, "对应的 Worktree")
	staged := workspaceCall[gitReviewStatus](t, p, main, rpc{Op: "git.stage", Stage: "all"})
	if len(staged.Changes) != 1 || staged.Changes[0].Path != "own[1].txt" || staged.Changes[0].Group != "staged" {
		t.Fatalf("stage all included worktree storage: %+v", staged.Changes)
	}
	if got := reviewGit(t, main.Path, "diff", "--cached", "--name-only"); got != "own[1].txt" {
		t.Fatalf("unexpected staged paths: %q", got)
	}
}

func TestWorktreeCreateRollsBackFailedGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission fixture requires POSIX permissions")
	}
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	p := workspacePeer(t, w)
	if err := os.Chmod(w.dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(w.dir, 0700) })
	if f, err := os.CreateTemp(w.dir, "check-permissions-"); err == nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		t.Skip("running as a user that can bypass directory mode")
	}
	rejectWorkspaceCall(t, p, pr, rpc{Op: "worktree.create", Name: "rollback"}, "无法登记工作树")
	if got := workspaceCall[worktreeList](t, p, pr, rpc{Op: "worktree.list"}); len(got.Worktrees) != 1 || len(got.Branches) != 1 {
		t.Fatalf("failed grant left a checkout or branch: %+v", got)
	}
	parent := filepath.Join(w.defaultPath, ".worktrees", "demo-"+digest([]byte(pathKey(pr.Path)))[:8])
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("failed grant left files in the worktree storage: %v, %v", entries, err)
	}
}

func TestWorktreeCreateRollsBackFailedCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git wrapper uses a POSIX shell")
	}
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	reviewFile(t, wrapper, `#!/bin/sh
for arg do
    case "$operation:$arg" in
        :worktree) operation=worktree ;;
        worktree:add) operation=add ;;
        add:--) operation=path ;;
        path:*) printf 'fixture' > "$arg/occupied"; break ;;
    esac
done
exec "$REAL_GIT" "$@"
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := workspacePeer(t, w)
	rejectWorkspaceCall(t, p, pr, rpc{Op: "worktree.create", Name: "rollback"}, "already exists")
	if got := workspaceCall[worktreeList](t, p, pr, rpc{Op: "worktree.list"}); len(got.Worktrees) != 1 || len(got.Branches) != 1 {
		t.Fatalf("failed checkout left a worktree or branch: %+v", got)
	}
	parent := filepath.Join(w.defaultPath, ".worktrees", "demo-"+digest([]byte(pathKey(pr.Path)))[:8])
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("failed checkout left files in the worktree storage: %v, %v", entries, err)
	}
}

func TestWorktreeCreateRollsBackInterruptedInitialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git wrapper uses a POSIX shell")
	}
	w, pr := projectForTest(t)
	seedWorkspaceGit(t, pr)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	reviewFile(t, wrapper, `#!/bin/sh
for arg do
    case "$operation:$arg" in
        :worktree) operation=worktree ;;
        worktree:add) operation=add ;;
        add:--) operation=path ;;
        path:*)
            "$REAL_GIT" "$@" || exit $?
            "$REAL_GIT" -C "$arg" worktree lock --reason initializing -- "$arg" || exit $?
            printf 'checkout interrupted\n' >&2
            exit 1 ;;
    esac
done
exec "$REAL_GIT" "$@"
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := workspacePeer(t, w)
	rejectWorkspaceCall(t, p, pr, rpc{Op: "worktree.create", Name: "interrupted"}, "checkout interrupted")
	if got := workspaceCall[worktreeList](t, p, pr, rpc{Op: "worktree.list"}); len(got.Worktrees) != 1 || len(got.Branches) != 1 {
		t.Fatalf("interrupted checkout left a worktree registration or branch: %+v", got)
	}
	parent := filepath.Join(w.defaultPath, ".worktrees", "demo-"+digest([]byte(pathKey(pr.Path)))[:8])
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("interrupted checkout left files in the worktree storage: %v, %v", entries, err)
	}
}

func TestWorktreeReadsInspectSubmoduleWithoutRunningFilters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git filter fixture uses a POSIX shell")
	}
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	upstream := project{Path: t.TempDir()}
	seedWorkspaceGit(t, upstream)
	reviewFile(t, filepath.Join(upstream.Path, ".gitattributes"), "*.txt filter=probe\n")
	reviewGit(t, upstream.Path, "add", ".gitattributes")
	reviewGit(t, upstream.Path, "commit", "-qm", "filter attributes")
	reviewGit(t, main.Path, "-c", "protocol.file.allow=always", "submodule", "add", "--", upstream.Path, "module")
	reviewGit(t, main.Path, "commit", "-qam", "add submodule")
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	reviewGit(t, source.Path, "commit", "--allow-empty", "-qm", "feature")
	module := filepath.Join(main.Path, "module")
	reviewGit(t, module, "config", "filter.probe.clean", "touch FILTER_RAN; cat")
	reviewFile(t, filepath.Join(module, "shared.txt"), "submodule edit\n")
	index := filepath.Join(main.Path, ".git", "modules", "module", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	list := workspaceCall[worktreeList](t, p, main, rpc{Op: "worktree.list"})
	preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"})
	if !list.Worktrees[0].Dirty || !preview.TargetDirty || preview.CanMerge {
		t.Fatalf("worktree reads missed the submodule edit: %+v, %+v", list.Worktrees[0], preview)
	}
	if _, err := os.Stat(filepath.Join(module, "FILTER_RAN")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree reads ran the submodule filter: %v", err)
	}
	if after, err := os.ReadFile(index); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("worktree reads changed the submodule index: %v", err)
	}
}

func TestWorktreePreviewDisablesExternalMergeDrivers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("merge driver fixture uses a POSIX shell")
	}
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	reviewFile(t, filepath.Join(main.Path, ".gitattributes"), "*.txt merge=external\n")
	reviewGit(t, main.Path, "add", ".gitattributes")
	reviewGit(t, main.Path, "commit", "-qm", "custom merge attributes")
	reviewGit(t, main.Path, "config", "merge.external.driver", "touch DRIVER_RAN && exit 0")
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	for i, pr := range []project{main, source} {
		reviewFile(t, filepath.Join(pr.Path, "shared.txt"), []string{"main\n", "feature\n"}[i])
		reviewGit(t, pr.Path, "commit", "-qam", "edit shared")
	}
	preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"})
	if preview.CanMerge || !reflect.DeepEqual(preview.Conflicts, []string{"shared.txt"}) {
		t.Fatalf("merge requiring an external driver: %+v", preview)
	}
	for _, pr := range []project{main, source} {
		if _, err := os.Stat(filepath.Join(pr.Path, "DRIVER_RAN")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preview ran repository merge driver: %v", err)
		}
	}
}

func TestWorktreePreviewOnOlderGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("old Git fixture uses a POSIX shell")
	}
	w, main := projectForTest(t)
	seedWorkspaceGit(t, main)
	p := workspacePeer(t, w)
	source := workspaceCall[worktreeCreateResult](t, p, main, rpc{Op: "worktree.create", Name: "feature"}).Project
	reviewGit(t, source.Path, "commit", "--allow-empty", "-qm", "feature")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	reviewFile(t, wrapper, `#!/bin/sh
for arg do
    if test "$arg" = merge-tree; then
        printf '%s\n' 'usage: git merge-tree <base-tree> <branch1> <branch2>' >&2
        exit 129
    fi
done
exec "$REAL_GIT" "$@"
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if preview := workspaceCall[worktreeMergePreview](t, p, source, rpc{Op: "worktree.mergePreview"}); !preview.CanMerge || preview.Ahead != 1 || preview.Behind != 0 {
		t.Fatalf("fast-forward on older Git: %+v", preview)
	}
	reviewGit(t, main.Path, "commit", "--allow-empty", "-qm", "main progress")
	rejectWorkspaceCall(t, p, source, rpc{Op: "worktree.mergePreview"}, "当前 Git 版本仅支持快进合并预览")
}
