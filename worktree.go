package main

import (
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
	"time"
)

type worktreeEntry struct {
	Path          string `json:"path"`
	ProjectID     string `json:"projectId,omitempty"`
	Branch        string `json:"branch"`
	Head          string `json:"head"`
	Main          bool   `json:"main"`
	Managed       bool   `json:"managed"`
	Dirty         bool   `json:"dirty"`
	BaseBranch    string `json:"baseBranch,omitempty"`
	ParentProject string `json:"parentProject,omitempty"`
	bare          bool
	lockReason    *string
}

type worktreeList struct {
	Repository    bool            `json:"repository"`
	RepoRoot      string          `json:"repoRoot,omitempty"`
	CurrentBranch string          `json:"currentBranch,omitempty"`
	DefaultBranch string          `json:"defaultBranch,omitempty"`
	Branches      []gitBranchInfo `json:"branches"`
	Worktrees     []worktreeEntry `json:"worktrees"`
}

func (a *agent) worktreeRPC(ctx context.Context, pr project, q rpc) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, gitWorkspaceTimeout)
	defer cancel()
	switch q.Op {
	case "worktree.create", "worktree.remove", "worktree.merge":
		unlock, err := a.lockGit(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
		current, err := a.projects.project(pr.ID)
		if err != nil {
			return nil, err
		}
		pr = current
	}
	switch q.Op {
	case "worktree.list":
		return a.listWorktrees(ctx, pr)
	case "worktree.create":
		return a.createWorktree(ctx, pr, q)
	case "worktree.remove":
		if err := a.removeWorktree(ctx, pr, q.Allow); err != nil {
			return nil, err
		}
		a.stateChanged()
		return map[string]any{"removed": true, "parentProject": pr.Worktree.ParentProject}, nil
	case "worktree.mergePreview":
		preview, _, err := a.previewWorktreeMerge(ctx, pr, q.Target)
		return preview, err
	case "worktree.merge":
		return a.mergeWorktree(ctx, pr, q)
	default:
		return nil, errors.New("未知 Worktree 操作")
	}
}

func (review *gitReview) gitPath(ctx context.Context, args ...string) (string, error) {
	out, _, err := review.run(ctx, 64<<10, append([]string{"rev-parse"}, args...)...)
	if err != nil || out.truncated {
		return "", gitReviewError(ctx)
	}
	path := filepath.FromSlash(strings.TrimSuffix(strings.TrimSuffix(out.buf.String(), "\n"), "\r"))
	if !filepath.IsAbs(path) {
		path = filepath.Join(review.directory, path)
	}
	return filepath.Clean(path), nil
}

func (review *gitReview) commonDir(ctx context.Context) (string, error) {
	path, err := review.gitPath(ctx, "--git-common-dir")
	if err != nil {
		return "", err
	}
	return canonical(path)
}

func (review *gitReview) repoWorktrees(ctx context.Context) ([]worktreeEntry, error) {
	out, detail, err := review.run(ctx, 1<<20, "worktree", "list", "--porcelain", "-z")
	separator := "\x00"
	if err != nil && ctx.Err() == nil && (strings.Contains(detail, "unknown switch") || strings.Contains(detail, "unknown option")) {
		out, _, err = review.run(ctx, 1<<20, "worktree", "list", "--porcelain")
		separator = "\n"
	}
	if err != nil || out.truncated {
		return nil, gitReviewError(ctx)
	}
	entries := []worktreeEntry{}
	var entry *worktreeEntry
	for line := range strings.SplitSeq(out.buf.String(), separator) {
		if line == "" {
			entry = nil
			continue
		}
		key, value, _ := strings.Cut(line, " ")
		if key == "worktree" && entry == nil {
			if separator == "\n" && strings.HasPrefix(value, `"`) {
				if unquoted, err := strconv.Unquote(value); err == nil {
					value = unquoted
				}
			}
			entries = append(entries, worktreeEntry{Path: filepath.FromSlash(value), Main: len(entries) == 0})
			entry = &entries[len(entries)-1]
		}
		if entry == nil {
			continue
		}
		switch key {
		case "HEAD":
			entry.Head = value
		case "branch":
			entry.Branch = strings.TrimPrefix(value, "refs/heads/")
		case "bare":
			entry.bare = true
		case "locked":
			entry.lockReason = &value
		}
	}
	if len(entries) == 0 || !filepath.IsAbs(entries[0].Path) {
		return nil, gitReviewError(ctx)
	}
	return entries, nil
}

func gitDefaultBranch(ctx context.Context, review *gitReview, fallback string) (string, error) {
	remote, err := review.readRef(ctx, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", err
	}
	for _, name := range []string{strings.TrimPrefix(remote, "refs/remotes/origin/"), "main", "master"} {
		if name == "" {
			continue
		}
		head, err := review.branchHead(ctx, "refs/heads/"+name)
		if err != nil || head != "" {
			return name, err
		}
	}
	return fallback, nil
}

func (w *workspaces) projectsByPath() map[string]project {
	byPath := make(map[string]project)
	for _, pr := range w.projects() {
		byPath[pathKey(pr.Path)] = pr
	}
	return byPath
}

func (w *workspaces) nestedManagedWorktrees(path string) []string {
	var nested []string
	if w == nil {
		return nested
	}
	for _, pr := range w.projects() {
		if pr.Worktree == nil || !pr.Worktree.Managed {
			continue
		}
		if rel, err := filepath.Rel(path, pr.Path); err == nil && rel != "." && filepath.IsLocal(rel) {
			nested = append(nested, filepath.ToSlash(rel))
		}
	}
	return nested
}

func gitWorktreeDirty(ctx context.Context, review *gitReview, projects map[string]project) (bool, error) {
	dirty, _, err := gitWorktreeChanges(ctx, review, projects, false)
	return dirty, err
}

func gitWorktreeChanges(ctx context.Context, review *gitReview, projects map[string]project, checkIgnored bool) (dirty, hasIgnored bool, err error) {
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty", "--no-renames"}
	if checkIgnored {
		args = append(args, "--ignored=matching")
	}
	out, _, err := review.run(ctx, 1<<20, append(args, "--")...)
	if err != nil {
		return true, false, err
	}
	dirty = out.truncated
	for record := range strings.SplitSeq(out.buf.String(), "\x00") {
		if record == "" {
			continue
		}
		if strings.HasPrefix(record, "!! ") {
			return dirty, true, nil
		}
		// The default projects directory can itself be a repository. Ignore
		// only the nested, registered worktrees that Git reports as untracked.
		if path, untracked := strings.CutPrefix(record, "?? "); untracked && strings.HasSuffix(path, "/") {
			absolute := filepath.Join(review.directory, filepath.FromSlash(path))
			if meta := projects[pathKey(absolute)].Worktree; meta != nil && meta.Managed {
				continue
			}
		}
		dirty = true
	}
	if !dirty {
		dirty, err = gitSubmodulesDirty(ctx, review)
	}
	return dirty, false, err
}

func gitSubmodulesDirty(ctx context.Context, review *gitReview) (bool, error) {
	// Recursive Git status inherits our overrides but can load new filters from
	// each submodule. Inspect initialized submodules with their own overrides.
	var submodules []string
	err := review.readRepoRecords(ctx, []string{"ls-files", "--stage", "-z"}, func(record []byte) {
		meta, path, _ := strings.Cut(strings.TrimSuffix(string(record), "\x00"), "\t")
		if strings.HasPrefix(meta, "160000 ") {
			submodules = append(submodules, path)
		}
	})
	if err != nil {
		return true, err
	}
	for _, submodule := range submodules {
		name, err := relPath(submodule)
		if err != nil || name == "." {
			return true, err
		}
		dir := filepath.Join(review.root, name)
		if _, err := os.Lstat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return true, err
		}
		child, repo, err := openGitWorkspace(ctx, project{Path: dir})
		if err != nil || !repo || pathKey(child.root) != pathKey(dir) {
			return true, err
		}
		if dirty, err := gitWorktreeDirty(ctx, child, nil); dirty || err != nil {
			return true, err
		}
	}
	return false, nil
}

func (a *agent) listWorktrees(ctx context.Context, pr project) (worktreeList, error) {
	review, repo, err := openGitWorkspace(ctx, pr)
	result := worktreeList{Repository: repo, Branches: []gitBranchInfo{}, Worktrees: []worktreeEntry{}}
	if err != nil || !repo {
		return result, err
	}
	result.CurrentBranch, err = gitCurrentBranch(ctx, review)
	if err != nil {
		return result, err
	}
	result.Branches, err = gitLocalBranches(ctx, review, result.CurrentBranch)
	if err != nil {
		return result, err
	}
	result.Worktrees, err = review.repoWorktrees(ctx)
	if err != nil {
		return result, err
	}
	main := result.Worktrees[0]
	result.RepoRoot = main.Path
	defaultBranch := main.Branch
	if defaultBranch == "" {
		defaultBranch = result.CurrentBranch
	}
	result.DefaultBranch, err = gitDefaultBranch(ctx, review, defaultBranch)
	if err != nil {
		return result, err
	}
	common, err := review.commonDir(ctx)
	if err != nil {
		return result, err
	}
	projects := a.projects.projectsByPath()
	checkouts := make(map[string]string, len(result.Worktrees))
	for i := range result.Worktrees {
		entry := &result.Worktrees[i]
		registered := projects[pathKey(entry.Path)]
		entry.ProjectID = registered.ID
		if meta := registered.Worktree; meta != nil {
			entry.Managed, entry.BaseBranch, entry.ParentProject = meta.Managed, meta.BaseBranch, meta.ParentProject
		}
		if _, ok := checkouts[entry.Branch]; !ok && entry.Branch != "" {
			checkouts[entry.Branch] = entry.Path
		}
		if !entry.bare {
			entry.Dirty = a.listedWorktreeDirty(ctx, entry.Path, common, projects)
		}
	}
	if ctx.Err() != nil {
		return result, gitReviewError(ctx)
	}
	for i := range result.Branches {
		result.Branches[i].CheckedOutAt = checkouts[result.Branches[i].Name]
	}
	return result, nil
}

func (a *agent) listedWorktreeDirty(ctx context.Context, path, common string, projects map[string]project) bool {
	path, err := a.projects.projectDirectory(path)
	if err != nil {
		return true
	}
	review, repo, err := openGitWorkspace(ctx, project{Path: path})
	if err != nil || !repo || pathKey(review.root) != pathKey(path) {
		return true
	}
	dir, err := review.commonDir(ctx)
	if err != nil || pathKey(common) != pathKey(dir) {
		return true
	}
	dirty, err := gitWorktreeDirty(ctx, review, projects)
	return dirty || err != nil
}

func worktreeSlug(name, fallback string) string {
	var slug strings.Builder
	for _, ch := range name {
		if slug.Len() == 48 {
			break
		}
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
			slug.WriteByte(byte(ch))
		default:
			slug.WriteByte('-')
		}
	}
	if name := strings.Trim(slug.String(), "-"); name != "" {
		return name
	}
	return fallback
}

func reserveWorktreePath(root *os.Root, repoRoot, branch string) (string, error) {
	repo := worktreeSlug(filepath.Base(repoRoot), "repo") + "-" + digest([]byte(pathKey(repoRoot)))[:8]
	parent := filepath.Join(".worktrees", repo)
	for _, dir := range []string{".worktrees", parent} {
		if err := root.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		info, err := root.Lstat(dir)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errors.New("Worktree 存储位置不是普通目录")
		}
	}
	for range 8 {
		name := filepath.Join(parent, worktreeSlug(branch, "branch")+"-"+randomID(3))
		if err := root.Mkdir(name, 0700); !errors.Is(err, os.ErrExist) {
			return name, err
		}
	}
	return "", errors.New("无法分配 Worktree 目录，请重试")
}

type worktreeCreateResult struct {
	Project    project `json:"project"`
	Branch     string  `json:"branch"`
	BaseBranch string  `json:"baseBranch"`
	Path       string  `json:"path"`
}

func (a *agent) createWorktree(ctx context.Context, pr project, q rpc) (worktreeCreateResult, error) {
	var result worktreeCreateResult
	review, repo, err := openGitWorkspace(ctx, pr)
	if err != nil {
		return result, err
	}
	if !repo {
		return result, errors.New("这个项目不在 Git 工作目录内")
	}
	if _, err := a.projects.permitted(review.root, false); err != nil {
		return result, errors.New("请先授权 Git 仓库根目录，再创建 Worktree")
	}
	if err := validateGitBranch(ctx, review, q.Name); err != nil {
		return result, err
	}
	head, err := review.head(ctx)
	if err != nil {
		return result, err
	}
	if head == "" {
		existing, err := review.readRef(ctx, "rev-list", "--all", "--max-count=1")
		if err != nil {
			return result, err
		}
		if existing == "" {
			return result, errors.New("当前仓库尚无提交，请先完成首次提交后再创建 Worktree")
		}
		if q.Target == "" || q.Target == "HEAD" {
			return result, errors.New("当前分支尚无提交，请选择已有提交的基线分支")
		}
	}
	branchRef := "refs/heads/" + q.Name
	if existing, err := review.branchHead(ctx, branchRef); err != nil {
		return result, err
	} else if existing != "" {
		return result, errors.New("分支已存在，请换一个分支名")
	}
	base, baseHead, err := gitBaseBranch(ctx, review, q.Target)
	if err != nil {
		return result, err
	}
	entries, err := review.repoWorktrees(ctx)
	if err != nil {
		return result, err
	}
	repoRoot, err := a.projects.projectDirectory(entries[0].Path)
	if err != nil {
		return result, err
	}
	root, err := projectRoot(project{Path: a.projects.defaultPath})
	if err != nil {
		return result, err
	}
	defer root.Close()
	name, err := reserveWorktreePath(root, repoRoot, q.Name)
	if err != nil {
		return result, err
	}
	path := filepath.Join(a.projects.defaultPath, name)
	branchCreated, registered := false, false
	defer func() {
		if registered {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if branchCreated {
			remaining, err := review.repoWorktrees(cleanup)
			if err != nil {
				return
			}
			if i := slices.IndexFunc(remaining, func(entry worktreeEntry) bool {
				return !entry.Main && pathKey(entry.Path) == pathKey(path)
			}); i >= 0 {
				entry := remaining[i]
				if entry.Branch != "" && (entry.Branch != q.Name || entry.Head != baseHead) {
					return
				}
				args := []string{"worktree", "remove", "--force"}
				// Git leaves this internal lock behind if checkout was killed.
				if entry.lockReason != nil && *entry.lockReason == "initializing" {
					args = append(args, "--force")
				}
				args = append(args, "--", path)
				if _, _, err := runGit(review.command(cleanup, args...), 4096); err != nil {
					return
				}
			}
		}
		_ = root.RemoveAll(name)
		if branchCreated {
			remaining, err := review.repoWorktrees(cleanup)
			if err == nil && !slices.ContainsFunc(remaining, func(entry worktreeEntry) bool { return entry.Branch == q.Name }) {
				_, _, _ = runGit(review.command(cleanup, "update-ref", "-d", branchRef, baseHead), 4096)
			}
		}
	}()
	if dir, err := a.projects.projectDirectory(path); err != nil || pathKey(dir) != pathKey(path) {
		return result, errors.New("Worktree 存储位置已变化，请重试")
	}
	// Git can create the branch even when worktree add fails. Claim the ref
	// explicitly so rollback can distinguish it from a concurrent creation.
	if _, detail, err := runGit(review.command(ctx, "update-ref", branchRef, baseHead, ""), 4096); err != nil {
		return result, gitWriteError(ctx, q.Op, detail)
	}
	branchCreated = true
	args := []string{"-c", "submodule.recurse=false", "worktree", "add", "--", path, q.Name}
	if _, detail, err := runGit(review.command(ctx, slices.Concat(review.config, args)...), 4096); err != nil {
		return result, gitWriteError(ctx, q.Op, detail)
	}
	checkout, repo, err := openGitWorkspace(ctx, project{Path: path})
	if err != nil {
		return result, err
	}
	if !repo || pathKey(checkout.root) != pathKey(path) {
		return result, errors.New("Worktree 存储位置已变化，请重试")
	}
	branch, err := gitCurrentBranch(ctx, checkout)
	if err != nil {
		return result, err
	}
	checkedHead, err := checkout.head(ctx)
	if err != nil {
		return result, err
	}
	if branch != q.Name || checkedHead != baseHead {
		return result, errors.New("分支状态已变化，请刷新后重试")
	}
	newProject, err := a.projects.grantWorktree(path, projectWorktree{
		ParentProject: pr.ID, RepoRoot: repoRoot, Branch: q.Name, BaseBranch: base, Managed: true,
	})
	if err != nil {
		return result, fmt.Errorf("无法登记工作树: %w", err)
	}
	registered = true
	a.stateChanged()
	return worktreeCreateResult{Project: newProject, Branch: q.Name, BaseBranch: base, Path: newProject.Path}, nil
}

func (a *agent) mainWorktreeReview(ctx context.Context, path string) (*gitReview, error) {
	allowed, err := a.projects.permitted(path, false)
	if err != nil || pathKey(allowed) != pathKey(path) {
		return nil, errors.New("请先授权 Git 主工作目录")
	}
	review, repo, err := openGitWorkspace(ctx, project{Path: path})
	if err != nil {
		return nil, err
	}
	if !repo || pathKey(review.root) != pathKey(path) {
		return nil, errors.New("Git 主工作目录已变化，请刷新后重试")
	}
	return review, nil
}

func sameWorktreeRepo(ctx context.Context, main, source *gitReview) error {
	mainDir, err := main.commonDir(ctx)
	if err != nil {
		return err
	}
	sourceDir, err := source.commonDir(ctx)
	if err != nil {
		return err
	}
	if pathKey(mainDir) != pathKey(sourceDir) || pathKey(main.root) == pathKey(source.root) {
		return errors.New("工作树与原 Git 仓库不匹配")
	}
	return nil
}

func (a *agent) removeWorktree(ctx context.Context, pr project, force bool) error {
	if pr.Worktree == nil || !pr.Worktree.Managed {
		return errors.New("只能移除由 Agent 创建的托管工作树")
	}
	// A linked project authorizes removing its own registered checkout even if
	// the main checkout has no project grant or the repository is bare.
	repoRoot, err := a.projects.projectDirectory(pr.Worktree.RepoRoot)
	if err != nil || pathKey(repoRoot) != pathKey(pr.Worktree.RepoRoot) {
		return errors.New("Git 主工作目录已变化，请检查后重试")
	}
	main, _, err := openGitWorkspace(ctx, project{Path: repoRoot})
	if err != nil {
		return err
	}
	entries, err := main.repoWorktrees(ctx)
	if err != nil {
		return err
	}
	if pathKey(entries[0].Path) != pathKey(repoRoot) {
		return errors.New("工作树与原 Git 仓库不匹配")
	}
	_, pathErr := os.Lstat(pr.Path)
	if pathErr != nil && !errors.Is(pathErr, os.ErrNotExist) {
		return pathErr
	}
	linked := slices.IndexFunc(entries, func(entry worktreeEntry) bool {
		return !entry.Main && pathKey(entry.Path) == pathKey(pr.Path)
	})
	if linked < 0 {
		if errors.Is(pathErr, os.ErrNotExist) {
			return a.revokeProject(pr.ID)
		}
		return errors.New("目录已不在 Git 工作树列表中，请检查后重试")
	}
	options := main.config
	if pathErr == nil {
		source, repo, err := openGitWorkspace(ctx, pr)
		if err != nil {
			return err
		}
		if !repo || pathKey(source.root) != pathKey(pr.Path) {
			return errors.New("工作树目录已变化，请检查后重试")
		}
		if err := sameWorktreeRepo(ctx, main, source); err != nil {
			return err
		}
		options = slices.Concat(main.config, source.config)
		if !force {
			dirty, ignored, err := gitWorktreeChanges(ctx, source, nil, true)
			if err != nil {
				return gitReviewError(ctx)
			}
			if ignored {
				return errors.New("工作树包含被忽略的本地文件（如 .env），请先备份或勾选强制清理")
			}
			if dirty {
				return errors.New("工作树包含未提交改动，请先提交或勾选强制清理")
			}
		}
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", pr.Path)
	if runtime.GOOS == "windows" && pathErr == nil && entries[linked].lockReason == nil {
		if ctx.Err() != nil {
			return gitWriteError(ctx, "worktree.remove", "")
		}
		// A live shell's current directory can block Git from deleting the worktree.
		resume := a.pauseProjectTerminals(pr.ID)
		defer resume()
	}
	if _, detail, err := runGit(main.command(ctx, slices.Concat(options, args)...), 4096); err != nil {
		return gitWriteError(ctx, "worktree.remove", detail)
	}
	return a.revokeProject(pr.ID)
}

type worktreeMergeFile struct {
	Status string `json:"status"`
	Path   string `json:"path"`
}

type worktreeMergePreview struct {
	SourceBranch     string              `json:"sourceBranch"`
	TargetBranch     string              `json:"targetBranch"`
	SourceHead       string              `json:"sourceHead"`
	TargetHead       string              `json:"targetHead"`
	TargetCheckedOut bool                `json:"targetCheckedOut"`
	SourceDirty      bool                `json:"sourceDirty"`
	TargetDirty      bool                `json:"targetDirty"`
	Ahead            int                 `json:"ahead"`
	Behind           int                 `json:"behind"`
	Conflicts        []string            `json:"conflicts"`
	Files            []worktreeMergeFile `json:"files"`
	CanMerge         bool                `json:"canMerge"`
	Version          string              `json:"version"`
}

func (a *agent) previewWorktreeMerge(ctx context.Context, pr project, target string) (worktreeMergePreview, *gitReview, error) {
	var result worktreeMergePreview
	if pr.Worktree == nil {
		return result, nil, errors.New("请选择要合并的工作树项目")
	}
	source, repo, err := openGitWorkspace(ctx, pr)
	if err != nil {
		return result, nil, err
	}
	if !repo || pathKey(source.root) != pathKey(pr.Path) {
		return result, nil, errors.New("工作树目录已变化，请检查后重试")
	}
	main, err := a.mainWorktreeReview(ctx, pr.Worktree.RepoRoot)
	if err != nil {
		return result, nil, err
	}
	if err := sameWorktreeRepo(ctx, main, source); err != nil {
		return result, nil, err
	}
	result.SourceBranch, err = gitCurrentBranch(ctx, source)
	if err != nil {
		return result, nil, err
	}
	if result.SourceBranch == "" {
		return result, nil, errors.New("工作树未检出本地分支，请先切换分支后再合并")
	}
	result.SourceHead, err = source.head(ctx)
	if err != nil {
		return result, nil, err
	}
	if result.SourceHead == "" {
		return result, nil, errors.New("工作树分支尚无提交")
	}
	result.TargetBranch, result.TargetHead, err = gitMergeTarget(ctx, main, target, pr.Worktree.BaseBranch)
	if err != nil {
		return result, nil, err
	}
	current, err := gitCurrentBranch(ctx, main)
	if err != nil {
		return result, nil, err
	}
	result.TargetCheckedOut = current == result.TargetBranch
	projects := a.projects.projectsByPath()
	result.SourceDirty, err = gitWorktreeDirty(ctx, source, projects)
	if err != nil {
		return result, nil, gitReviewError(ctx)
	}
	result.TargetDirty, err = gitWorktreeDirty(ctx, main, projects)
	if err != nil {
		return result, nil, gitReviewError(ctx)
	}
	result.Version = result.SourceHead + ":" + result.TargetHead
	comparison := result.TargetHead + "..." + result.SourceHead
	out, _, err := main.run(ctx, 4096, "rev-list", "--left-right", "--count", comparison, "--")
	if err != nil || out.truncated {
		return result, nil, gitReviewError(ctx)
	}
	if n, err := fmt.Fscan(strings.NewReader(out.buf.String()), &result.Behind, &result.Ahead); err != nil || n != 2 {
		return result, nil, gitReviewError(ctx)
	}
	result.Files, err = worktreeMergeFiles(ctx, main, comparison)
	if err != nil {
		return result, nil, err
	}
	result.Conflicts = []string{}
	conflicted := false
	if result.Ahead > 0 && result.Behind > 0 {
		result.Conflicts, conflicted, err = mergeTreePreview(ctx, main, result.TargetHead, result.SourceHead)
		if err != nil {
			return result, nil, err
		}
	}
	result.CanMerge = result.TargetCheckedOut && !result.SourceDirty && !result.TargetDirty && !conflicted && result.Ahead > 0
	return result, main, nil
}

func gitMergeTarget(ctx context.Context, main *gitReview, target, base string) (string, string, error) {
	if target == "" && base != "" && base != "HEAD" {
		head, err := main.branchHead(ctx, "refs/heads/"+base)
		if err != nil || head != "" {
			return base, head, err
		}
	}
	if target == "" {
		current, err := gitCurrentBranch(ctx, main)
		if err != nil {
			return "", "", err
		}
		target, err = gitDefaultBranch(ctx, main, current)
		if err != nil {
			return "", "", err
		}
	}
	target = strings.TrimPrefix(target, "refs/heads/")
	head, err := main.branchHead(ctx, "refs/heads/"+target)
	if err == nil && head == "" {
		err = errors.New("目标分支不存在，请选择本地分支")
	}
	return target, head, err
}

func worktreeMergeFiles(ctx context.Context, review *gitReview, comparison string) ([]worktreeMergeFile, error) {
	out, detail, err := review.run(ctx, 1<<20, "diff", "--name-status", "-z", "--find-renames", "--no-relative",
		"--no-ext-diff", "--no-textconv", "--ignore-submodules=none", comparison, "--")
	if err != nil || out.truncated {
		if strings.Contains(detail, "no merge base") {
			return nil, errors.New("两个分支没有共同的提交历史")
		}
		return nil, gitReviewError(ctx)
	}
	files := []worktreeMergeFile{}
	fields := strings.Split(out.buf.String(), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			i++
			if i+1 >= len(fields) {
				return nil, gitReviewError(ctx)
			}
			path = fields[i+1]
		}
		files = append(files, worktreeMergeFile{Status: status, Path: path})
	}
	return files, nil
}

func gitMergeDriverOptions(ctx context.Context, review *gitReview) ([]string, error) {
	out, _, err := review.run(ctx, 64<<10, "config", "--includes", "--name-only", "--null", "--get-regexp", `^merge\..*\.driver$`)
	var exit *exec.ExitError
	if out.truncated || err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return nil, gitReviewError(ctx)
	}
	var options []string
	for key := range strings.SplitSeq(out.buf.String(), "\x00") {
		if key != "" {
			if strings.ContainsRune(key, '=') {
				return nil, errors.New("仓库的 Git 合并驱动配置无法安全读取")
			}
			// Treat files that need an external merge driver as conflicts.
			options = append(options, "-c", key+"=exit 1")
		}
	}
	return options, nil
}

func mergeTreePreview(ctx context.Context, review *gitReview, target, source string) ([]string, bool, error) {
	objects, err := review.gitPath(ctx, "--git-path", "objects")
	if err != nil {
		return nil, false, err
	}
	temporary, err := os.MkdirTemp("", "iagent-merge-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(temporary)
	options, err := gitMergeDriverOptions(ctx, review)
	if err != nil {
		return nil, false, err
	}
	cmd := review.readCommand(ctx, append(options, "merge-tree", "--write-tree", "--name-only", "-z", target, source)...)
	// Even a preview can create blobs and trees. Keep them out of the repository.
	cmd.Env = slices.Concat(cmd.Env, []string{"GIT_OBJECT_DIRECTORY=" + temporary, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(objects)})
	out, detail, err := runGit(cmd, 1<<20)
	if err == nil {
		return []string{}, false, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || ctx.Err() != nil || out.truncated {
		return nil, false, gitReviewError(ctx)
	}
	if exit.ExitCode() == 129 && (strings.Contains(detail, "usage: git merge-tree") || strings.Contains(detail, "write-tree")) {
		return nil, false, errors.New("当前 Git 版本仅支持快进合并预览，请升级 Git 后预览已分叉的分支")
	}
	if exit.ExitCode() != 1 {
		return nil, false, gitReviewError(ctx)
	}
	_, tail, ok := strings.Cut(out.buf.String(), "\x00")
	if !ok {
		return nil, false, gitReviewError(ctx)
	}
	conflicts := []string{}
	for path := range strings.SplitSeq(tail, "\x00") {
		if path == "" {
			break
		}
		conflicts = append(conflicts, path)
	}
	return conflicts, true, nil
}

func (a *agent) mergeWorktree(ctx context.Context, pr project, q rpc) (any, error) {
	preview, main, err := a.previewWorktreeMerge(ctx, pr, q.Target)
	if err != nil {
		return nil, err
	}
	if q.Version == "" || q.Version != preview.Version {
		return nil, errors.New("分支状态已变化，请刷新合并预览后重试")
	}
	switch {
	case !preview.TargetCheckedOut:
		return nil, errors.New("主工作目录当前不在目标分支，请先切换后再合并")
	case preview.SourceDirty:
		return nil, errors.New("当前工作树有未提交改动，请先提交")
	case preview.TargetDirty:
		return nil, errors.New("目标主目录有未提交改动，请先处理")
	case preview.Ahead == 0:
		return nil, errors.New("当前工作树没有可合并的新提交")
	case !preview.CanMerge:
		return nil, errors.New("分支存在合并冲突，请先解决冲突")
	}
	branch, err := gitCurrentBranch(ctx, main)
	if err != nil {
		return nil, err
	}
	if branch != preview.TargetBranch {
		return nil, errors.New("主工作目录当前不在目标分支，请先切换后再合并")
	}
	head, err := main.head(ctx)
	if err != nil {
		return nil, err
	}
	if head != preview.TargetHead {
		return nil, errors.New("分支状态已变化，请刷新合并预览后重试")
	}
	mergeHead, err := main.gitPath(ctx, "--git-path", "MERGE_HEAD")
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(mergeHead); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("主工作目录已有未完成的合并，请先处理")
	}
	options, err := gitMergeDriverOptions(ctx, main)
	if err != nil {
		return nil, err
	}
	options = slices.Concat(main.config, options, []string{"-c", "submodule.recurse=false", "-c", "merge.autostash=false"})
	if strings.ContainsRune(branch, '=') {
		return nil, errors.New("目标分支的 Git 合并选项无法安全读取")
	}
	options = append(options, "-c", "branch."+branch+".mergeOptions=")
	// Merge the exact commit the caller approved, even if its branch is moved
	// by another Git client between validation and the merge command.
	args := []string{"merge", "--no-edit", "--no-squash", "--commit", "--no-overwrite-ignore", "--no-gpg-sign", "-m",
		"Merge branch '" + preview.SourceBranch + "'", "--", preview.SourceHead}
	_, detail, err := runGit(main.command(ctx, slices.Concat(options, args)...), 4096)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitWorkspaceTimeout)
	defer cancel()
	if err != nil {
		_, _, _ = runGit(main.command(finish, slices.Concat(options, []string{"merge", "--abort"})...), 4096)
		return nil, gitWriteError(ctx, q.Op, detail)
	}
	commit, err := main.readRef(finish, "rev-parse", "--short", "HEAD")
	removed := false
	if q.Allow && pr.Worktree.Managed {
		// A cleanup failure after a successful merge leaves the project available
		// for a later removal. Never force removal when merging.
		source, repo, checkErr := openGitWorkspace(finish, pr)
		if checkErr == nil && repo {
			branch, branchErr := gitCurrentBranch(finish, source)
			head, headErr := source.head(finish)
			if branchErr == nil && headErr == nil && branch == preview.SourceBranch && head == preview.SourceHead {
				removed = a.removeWorktree(finish, pr, false) == nil
			}
		}
	}
	a.broadcast(workEvent{Event: "fs", Project: pr.Worktree.ParentProject})
	a.stateChanged()
	if err != nil {
		return nil, err
	}
	return map[string]any{"merged": true, "commit": commit, "targetBranch": preview.TargetBranch,
		"removedWorktree": removed, "parentProject": pr.Worktree.ParentProject}, nil
}
