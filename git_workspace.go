package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const gitWorkspaceTimeout = 15 * time.Second

func openGitWorkspace(ctx context.Context, pr project) (*gitReview, bool, error) {
	root, err := projectRoot(pr)
	if err != nil {
		return nil, false, err
	}
	_ = root.Close()
	review := &gitReview{directory: pr.Path}
	repository, err := review.discover(ctx)
	return review, repository, err
}

type gitBranchInfo struct {
	Name         string `json:"name"`
	Current      bool   `json:"current"`
	Upstream     string `json:"upstream,omitempty"`
	Ahead        int    `json:"ahead"`
	Behind       int    `json:"behind"`
	CheckedOutAt string `json:"checkedOutAt,omitempty"`
}

type gitBranchList struct {
	Repository bool            `json:"repository"`
	Current    string          `json:"current"`
	Branches   []gitBranchInfo `json:"branches"`
}

func gitCurrentBranch(ctx context.Context, review *gitReview) (string, error) {
	ref, err := review.readRef(ctx, "symbolic-ref", "--quiet", "HEAD")
	return strings.TrimPrefix(ref, "refs/heads/"), err
}

func gitLocalBranches(ctx context.Context, review *gitReview, current string) ([]gitBranchInfo, error) {
	out, _, err := review.run(ctx, 1<<20, "for-each-ref", "--sort=refname",
		"--format=%(refname:strip=2)%09%(upstream:short)%09%(upstream:track)", "refs/heads/")
	if err != nil || out.truncated {
		return nil, gitReviewError(ctx)
	}
	branches := []gitBranchInfo{}
	for line := range strings.SplitSeq(out.buf.String(), "\n") {
		fields := strings.Split(strings.TrimSuffix(line, "\r"), "\t")
		if len(fields) != 3 {
			continue
		}
		branch := gitBranchInfo{Name: fields[0], Current: fields[0] == current, Upstream: fields[1]}
		for tracking := range strings.SplitSeq(strings.Trim(fields[2], "[]"), ", ") {
			kind, count, _ := strings.Cut(tracking, " ")
			switch kind {
			case "ahead":
				branch.Ahead, _ = strconv.Atoi(count)
			case "behind":
				branch.Behind, _ = strconv.Atoi(count)
			}
		}
		branches = append(branches, branch)
	}
	return branches, nil
}

func gitBranchesRPC(ctx context.Context, pr project) (gitBranchList, error) {
	ctx, cancel := context.WithTimeout(ctx, gitWorkspaceTimeout)
	defer cancel()
	review, repository, err := openGitWorkspace(ctx, pr)
	result := gitBranchList{Repository: repository, Branches: []gitBranchInfo{}}
	if err != nil || !repository {
		return result, err
	}
	result.Current, err = gitCurrentBranch(ctx, review)
	if err == nil {
		result.Branches, err = gitLocalBranches(ctx, review, result.Current)
	}
	return result, err
}

func validateGitBranch(ctx context.Context, review *gitReview, name string) error {
	if name == "" || name == "@" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 120 || strings.HasPrefix(name, "-") || strings.ContainsRune(name, 0) {
		return errors.New("请输入不超过 120 个字符的有效 Git 分支名")
	}
	out, _, err := review.run(ctx, 1024, "check-ref-format", "--branch", name)
	if ctx.Err() != nil {
		return gitReviewError(ctx)
	}
	// Git expands @{-1} in --branch mode. RPC callers must name a branch.
	if err != nil || out.truncated || strings.TrimRight(out.buf.String(), "\r\n") != name {
		return errors.New("Git 分支名无效")
	}
	return nil
}

func (review *gitReview) branchHead(ctx context.Context, ref string) (string, error) {
	if strings.ContainsRune(ref, 0) {
		return "", nil
	}
	if _, _, err := review.run(ctx, 1024, "check-ref-format", ref); err != nil {
		if ctx.Err() != nil {
			return "", gitReviewError(ctx)
		}
		return "", nil
	}
	return review.readRef(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

func gitBaseBranch(ctx context.Context, review *gitReview, name string) (label, head string, err error) {
	if name == "" || name == "HEAD" {
		head, err = review.head(ctx)
		if err == nil && name == "" {
			name, err = gitCurrentBranch(ctx, review)
		}
		if name == "" {
			name = "HEAD"
		}
		return name, head, err
	}
	refs := []string{"refs/heads/" + name, "refs/remotes/" + name}
	if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/remotes/") {
		refs = []string{name}
	}
	for _, ref := range refs {
		head, err := review.branchHead(ctx, ref)
		if err != nil {
			return "", "", err
		}
		if head != "" {
			return strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/remotes/"), head, nil
		}
	}
	return "", "", errors.New("基线分支不存在，请选择本地或远程跟踪分支")
}

func (a *agent) gitCheckoutRPC(ctx context.Context, pr project, q rpc) (gitReviewStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, gitWorkspaceTimeout)
	defer cancel()
	unlock, err := a.lockGit(ctx)
	if err != nil {
		return gitReviewStatus{}, err
	}
	defer unlock()
	pr, err = a.projects.project(pr.ID)
	if err != nil {
		return gitReviewStatus{}, err
	}
	review, repository, err := openGitWorkspace(ctx, pr)
	if err != nil {
		return gitReviewStatus{}, err
	}
	if !repository {
		return gitReviewStatus{}, errors.New("这个项目不在 Git 工作目录内")
	}
	if _, err := a.projects.permitted(review.root, false); err != nil {
		return gitReviewStatus{}, errors.New("请先授权 Git 仓库根目录，再切换分支")
	}
	if err := validateGitBranch(ctx, review, q.Name); err != nil {
		return gitReviewStatus{}, err
	}
	options := slices.Concat(review.config, []string{"-c", "submodule.recurse=false"})
	args := []string{"switch", "--no-guess", "--no-overwrite-ignore", "--", q.Name}
	fallback := []string{"checkout", "--no-overwrite-ignore", q.Name, "--"}
	if q.Allow {
		args = []string{"switch", "--no-overwrite-ignore", "-c", q.Name}
		fallback = []string{"checkout", "--no-overwrite-ignore", "-b", q.Name}
		if q.Target != "" {
			_, head, err := gitBaseBranch(ctx, review, q.Target)
			if err != nil {
				return gitReviewStatus{}, err
			}
			if head == "" {
				return gitReviewStatus{}, errors.New("基线分支尚无提交")
			}
			args, fallback = append(args, head), append(fallback, head)
		}
	} else {
		// The checkout fallback also accepts tags and commit IDs. Resolve a
		// local branch first so the operation cannot inadvertently detach HEAD.
		head, err := review.branchHead(ctx, "refs/heads/"+q.Name)
		if err != nil {
			return gitReviewStatus{}, err
		}
		if head == "" {
			return gitReviewStatus{}, errors.New("本地分支不存在")
		}
	}
	_, detail, err := runGit(review.command(ctx, slices.Concat(options, args)...), 4096)
	if err != nil && strings.Contains(detail, "'switch' is not a git command") {
		_, detail, err = runGit(review.command(ctx, slices.Concat(options, fallback)...), 4096)
	}
	if err != nil {
		return gitReviewStatus{}, gitWriteError(ctx, q.Op, detail)
	}
	a.broadcast(workEvent{Event: "fs", Project: pr.ID})
	if pr.Worktree != nil && pr.Worktree.Branch != q.Name {
		meta := *pr.Worktree
		meta.Branch = q.Name
		if _, err := a.projects.grantWorktree(pr.Path, meta); err != nil {
			return gitReviewStatus{}, err
		}
		a.stateChanged()
	}
	review.nestedWorktrees = a.projects.nestedManagedWorktrees(pr.Path)
	return review.overview(ctx)
}

type gitPrCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	URL        string `json:"url,omitempty"`
}

type gitPrSummary struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Pending int `json:"pending"`
}

type gitPrInfo struct {
	Number         int          `json:"number"`
	Title          string       `json:"title"`
	State          string       `json:"state"`
	URL            string       `json:"url"`
	IsDraft        bool         `json:"isDraft"`
	Mergeable      string       `json:"mergeable,omitempty"`
	ReviewDecision string       `json:"reviewDecision,omitempty"`
	HeadRefName    string       `json:"headRefName"`
	BaseRefName    string       `json:"baseRefName"`
	Checks         []gitPrCheck `json:"checks"`
	Summary        gitPrSummary `json:"summary"`
}

type gitPrStatus struct {
	Available bool       `json:"available"`
	Found     bool       `json:"found"`
	Reason    string     `json:"reason,omitempty"`
	PR        *gitPrInfo `json:"pr,omitempty"`
}

func gitPrStatusRPC(ctx context.Context, pr project) (gitPrStatus, error) {
	root, err := projectRoot(pr)
	if err != nil {
		return gitPrStatus{}, err
	}
	_ = root.Close()
	gh, err := exec.LookPath("gh")
	if err != nil {
		return gitPrStatus{Reason: "未安装 gh CLI"}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, "pr", "view", "--json",
		"number,title,state,url,isDraft,mergeable,reviewDecision,headRefName,baseRefName,statusCheckRollup")
	cmd.Dir = pr.Path
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GH_PROMPT_DISABLED=1", "NO_COLOR=1", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1="+os.DevNull,
		"GH_NO_UPDATE_NOTIFIER=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1")
	configureCommand(cmd)
	cmd.WaitDelay = time.Second
	out, detail, err := runGit(cmd, 1<<20)
	if err != nil {
		detail = strings.ToLower(detail)
		switch {
		case ctx.Err() != nil:
			return gitPrStatus{Reason: "查询 Pull Request 超时或已取消"}, nil
		case strings.Contains(detail, "no pull request found"), strings.Contains(detail, "no pull requests found"):
			return gitPrStatus{Available: true, Reason: "当前分支没有 Pull Request"}, nil
		case strings.Contains(detail, "gh auth login"), strings.Contains(detail, "not logged"),
			strings.Contains(detail, "http 401"), strings.Contains(detail, "http 403"):
			return gitPrStatus{Reason: "gh CLI 尚未登录或无法访问此仓库"}, nil
		case strings.Contains(detail, "git remote"), strings.Contains(detail, "not a git repository"),
			strings.Contains(detail, "not a github repository"):
			return gitPrStatus{Reason: "未找到可用的 GitHub 远程仓库"}, nil
		default:
			return gitPrStatus{Reason: "暂时无法查询 Pull Request 状态"}, nil
		}
	}
	var raw struct {
		gitPrInfo
		Rollup []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			DetailsURL string `json:"detailsUrl"`
			Context    string `json:"context"`
			State      string `json:"state"`
			TargetURL  string `json:"targetUrl"`
		} `json:"statusCheckRollup"`
	}
	if out.truncated || json.Unmarshal(out.buf.Bytes(), &raw) != nil || raw.Number <= 0 {
		return gitPrStatus{Reason: "无法读取 gh CLI 返回的 Pull Request 状态"}, nil
	}
	info := raw.gitPrInfo
	info.Checks = make([]gitPrCheck, 0, len(raw.Rollup))
	info.Summary = gitPrSummary{Total: len(raw.Rollup)}
	for _, item := range raw.Rollup {
		check := gitPrCheck{item.Name, strings.ToUpper(item.Status), strings.ToUpper(item.Conclusion), item.DetailsURL}
		if item.Context != "" {
			check.Name, check.URL = item.Context, item.TargetURL
			switch state := strings.ToUpper(item.State); state {
			case "SUCCESS", "FAILURE", "ERROR":
				check.Status, check.Conclusion = "COMPLETED", state
			default:
				check.Status, check.Conclusion = "PENDING", ""
			}
		}
		if check.Status != "COMPLETED" {
			info.Summary.Pending++
		} else {
			switch check.Conclusion {
			case "SUCCESS", "SKIPPED", "NEUTRAL":
				info.Summary.Passed++
			case "FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE":
				info.Summary.Failed++
			default:
				info.Summary.Pending++
			}
		}
		info.Checks = append(info.Checks, check)
	}
	return gitPrStatus{Available: true, Found: true, PR: &info}, nil
}

const scriptFileLimit = 128 << 10

type projectScript struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Command string `json:"command"`
	Source  string `json:"source"`
	Kind    string `json:"kind"`
}

type projectScriptList struct {
	Scripts []projectScript `json:"scripts"`
}

var (
	packageScriptName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:@/-]*$`)
	makeTargetName    = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9_.-]*):`)
)

func regularProjectFile(root *os.Root, name string) bool {
	info, err := root.Stat(name)
	return err == nil && info.Mode().IsRegular()
}

func readScriptFile(root *os.Root, name string) []byte {
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > scriptFileLimit {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, scriptFileLimit))
	if err != nil {
		return nil
	}
	return data
}

func projectScriptKind(name string) string {
	part := strings.ToLower(name)
	if i := strings.IndexAny(part, ":-_."); i >= 0 {
		part = part[:i]
	}
	switch part {
	case "test", "tests":
		return "test"
	case "build", "compile", "dist":
		return "build"
	case "lint", "check", "typecheck", "format":
		return "lint"
	case "dev", "start", "serve", "watch", "preview":
		return "dev"
	default:
		return "script"
	}
}

func projectScriptsRPC(pr project) (projectScriptList, error) {
	root, err := projectRoot(pr)
	if err != nil {
		return projectScriptList{}, err
	}
	defer root.Close()
	result := projectScriptList{Scripts: []projectScript{}}
	seen := map[string]bool{}
	add := func(name, command, source, kind string) {
		if seen[command] || len(result.Scripts) == 24 {
			return
		}
		seen[command] = true
		result.Scripts = append(result.Scripts, projectScript{
			ID: digest([]byte(command))[:16], Name: name, Command: command, Source: source, Kind: kind,
		})
	}
	var manifest struct {
		Scripts map[string]json.RawMessage `json:"scripts"`
	}
	if json.Unmarshal(readScriptFile(root, "package.json"), &manifest) == nil {
		manager := "npm"
		switch {
		case regularProjectFile(root, "pnpm-lock.yaml"):
			manager = "pnpm"
		case regularProjectFile(root, "yarn.lock"):
			manager = "yarn"
		case regularProjectFile(root, "bun.lock"), regularProjectFile(root, "bun.lockb"):
			manager = "bun"
		}
		names := make([]string, 0, len(manifest.Scripts))
		for name, value := range manifest.Scripts {
			if packageScriptName.MatchString(name) && len(value) > 0 && value[0] == '"' {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			add(name, manager+" run "+name, "package.json", projectScriptKind(name))
		}
	}
	if regularProjectFile(root, "go.mod") {
		add("go test", "go test ./...", "go.mod", "test")
		add("go build", "go build ./...", "go.mod", "build")
	}
	if regularProjectFile(root, "Cargo.toml") {
		add("cargo test", "cargo test", "Cargo.toml", "test")
		add("cargo check", "cargo check", "Cargo.toml", "lint")
		add("cargo build", "cargo build", "Cargo.toml", "build")
	}
	makeTargets := map[string]bool{}
	for line := range strings.SplitSeq(string(readScriptFile(root, "Makefile")), "\n") {
		match := makeTargetName.FindStringSubmatch(line)
		if match == nil || strings.HasPrefix(line[len(match[0]):], "=") || strings.HasPrefix(line[len(match[0]):], ":=") || makeTargets[match[1]] {
			continue
		}
		name := match[1]
		makeTargets[name] = true
		add(name, "make "+name, "Makefile", projectScriptKind(name))
		if len(makeTargets) == 12 {
			break
		}
	}
	if manifest := string(readScriptFile(root, "pyproject.toml")); manifest != "" {
		if pythonToolPresent(manifest, "pytest") {
			add("pytest", "pytest", "pyproject.toml", "test")
		}
		if pythonToolPresent(manifest, "ruff") {
			add("ruff", "ruff check .", "pyproject.toml", "lint")
		}
	}
	return result, nil
}

var pythonToolPatterns = map[string]*regexp.Regexp{
	"pytest": regexp.MustCompile(`(?:^\[\s*tool\.pytest[.\s\]]|^pytest\s*=|["']pytest(?:["'\s<>=!~;@]|\[))`),
	"ruff":   regexp.MustCompile(`(?:^\[\s*tool\.ruff[.\s\]]|^ruff\s*=|["']ruff(?:["'\s<>=!~;@]|\[))`),
}

func pythonToolPresent(manifest, tool string) bool {
	for line := range strings.SplitSeq(manifest, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if pythonToolPatterns[tool].MatchString(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}
