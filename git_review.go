package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	gitPatchLimit  = 128 << 10
	gitListLimit   = 1000
	gitRecordLimit = 1 << 20
)

type gitChange struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previousPath,omitempty"`
	Group        string `json:"group"`
	Status       string `json:"status"`
}

type gitReviewStatus struct {
	Repository bool        `json:"repository"`
	Branch     string      `json:"branch"`
	Changes    []gitChange `json:"changes"`
	Truncated  bool        `json:"truncated"`
	Head       string      `json:"head,omitempty"`
	IndexHash  string      `json:"indexHash,omitempty"`
	CanCommit  bool        `json:"canCommit,omitempty"`
}

type gitIndexState struct {
	ref, head, hash                        string
	hasStaged, hasConflicts, stagedOutside bool
}

type gitCommitResult struct {
	Commit   string          `json:"commit"`
	FullHash string          `json:"fullHash"`
	Branch   string          `json:"branch"`
	Subject  string          `json:"subject"`
	Status   gitReviewStatus `json:"status"`
}

type gitPatch struct {
	Patch     string `json:"patch"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
}

// Git can emit a large patch even for a single file. Keep stdout and stderr
// bounded independently, allowing a complete command to finish without SIGPIPE.
type gitOutput struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (out *gitOutput) Write(data []byte) (int, error) {
	size := len(data)
	if size > out.limit-out.buf.Len() {
		data = data[:out.limit-out.buf.Len()]
		out.truncated = true
	}
	out.buf.Write(data)
	return size, nil
}

type gitReview struct {
	binary, directory, root, prefix string
	config, env                     []string
	nestedWorktrees                 []string
	bridgeRoot                      *os.Root
	bridgeGitPaths                  []string
}

func (review *gitReview) command(ctx context.Context, args ...string) *exec.Cmd {
	options := []string{"--no-pager", "--literal-pathspecs", "-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "status.relativePaths=false", "-c", "color.ui=false"}
	if review.bridgeRoot != nil {
		options = append(options, "-c", "core.attributesFile="+os.DevNull, "-c", "core.excludesFile="+os.DevNull,
			"-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "maintenance.auto=false",
			"-c", "gc.auto=0", "-c", "submodule.recurse=false", "-c", "diff.ignoreSubmodules=all",
			"-c", "protocol.allow=never")
	}
	cmd := exec.CommandContext(ctx, review.binary, append(options, args...)...)
	cmd.Dir, cmd.Env = review.directory, review.env
	configureCommand(cmd)
	cmd.WaitDelay = time.Second
	return cmd
}

func (review *gitReview) readCommand(ctx context.Context, args ...string) *exec.Cmd {
	options := append([]string{"--no-optional-locks"}, review.config...)
	return review.command(ctx, append(options, args...)...)
}

func runGit(cmd *exec.Cmd, limit int) (*gitOutput, string, error) {
	stdout, stderr := &gitOutput{limit: limit}, &gitOutput{limit: 4096}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	return stdout, stderr.buf.String(), err
}

func (review *gitReview) run(ctx context.Context, limit int, args ...string) (*gitOutput, string, error) {
	return runGit(review.readCommand(ctx, args...), limit)
}

func gitReviewError(ctx context.Context) error {
	if ctx.Err() != nil {
		return errors.New("读取 Git 改动超时或连接已断开，请刷新重试")
	}
	return errors.New("设备未能读取这个 Git 仓库，请检查仓库是否可访问")
}

func (review *gitReview) discover(ctx context.Context) (bool, error) {
	binary, err := exec.LookPath("git")
	if err != nil {
		return false, errors.New("设备上未找到 Git，安装 Git 后再刷新")
	}
	review.binary = binary
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			review.env = append(review.env, entry)
		}
	}
	review.env = append(review.env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1")
	if review.bridgeRoot != nil {
		return review.discoverBridge(ctx)
	}
	top, detail, err := review.run(ctx, 64<<10, "rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(detail, "not a git repository") || strings.Contains(detail, "must be run in a work tree") {
			return false, nil
		}
		return false, gitReviewError(ctx)
	}
	root, err := canonical(filepath.FromSlash(strings.TrimSuffix(strings.TrimSuffix(top.buf.String(), "\n"), "\r")))
	if err != nil || top.truncated || !inside(root, review.directory) {
		return false, errors.New("Git 工作目录与已授权的项目不一致")
	}
	review.root = root
	rel, err := filepath.Rel(root, review.directory)
	if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
		return false, errors.New("无法定位已授权项目在仓库中的目录")
	}
	if rel != "." {
		review.prefix = filepath.ToSlash(rel) + "/"
	}

	// Even a working-tree diff can invoke an attributes filter while converting
	// file contents. This is a read-only preview and must not launch such tools.
	names, _, err := review.run(ctx, 64<<10, "config", "--includes", "--name-only", "--null", "--get-regexp", `^filter\..*\.(clean|smudge|process|required)$`)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) || names.truncated {
		return false, gitReviewError(ctx)
	}
	for _, key := range strings.Split(names.buf.String(), "\x00") {
		if key == "" {
			continue
		}
		if strings.ContainsRune(key, '=') {
			return false, errors.New("仓库的 Git 过滤器配置无法安全读取")
		}
		value := ""
		if strings.HasSuffix(key, ".required") {
			value = "false"
		}
		review.config = append(review.config, "-c", key+"="+value)
	}
	return true, nil
}

func (review *gitReview) localPath(raw string) (string, bool) {
	if !strings.HasPrefix(raw, review.prefix) {
		return "", false
	}
	path := strings.TrimSuffix(strings.TrimPrefix(raw, review.prefix), "/")
	if review.bridgeRoot != nil && bridgeGitPathContains(review.bridgeGitPaths, path) {
		return "", false
	}
	if _, err := relPath(path); err != nil || path == "" || path == "." || !utf8.ValidString(path) {
		return "", false
	}
	return path, true
}

var gitStatuses = map[byte]string{'M': "modified", 'A': "added", 'D': "deleted", 'R': "renamed", 'C': "copied", 'T': "typechange"}

func (review *gitReview) status(ctx context.Context, paths ...string) (gitReviewStatus, error) {
	result := gitReviewStatus{Repository: true, Changes: []gitChange{}}
	args := []string{"status", "--porcelain=v1", "--branch", "--no-ahead-behind", "-z", "--untracked-files=all", "--renames", "--ignore-submodules=dirty", "--"}
	if review.bridgeRoot != nil {
		args[len(args)-2] = "--ignore-submodules=all"
	}
	output, _, err := review.run(ctx, 1<<20, append(args, paths...)...)
	if err != nil {
		return result, gitReviewError(ctx)
	}
	// With -z both the destination and old name of a rename are NUL-delimited.
	// Never interpret a partial final pathname when the captured list was capped.
	result.Truncated = output.truncated
	data := output.buf.Bytes()
	for len(data) != 0 {
		line, rest, complete := bytes.Cut(data, []byte{0})
		if !complete {
			break
		}
		data = rest
		record := string(line)
		if len(record) < 4 {
			continue
		}
		xy := record[:2]
		if xy == "##" {
			label, _, _ := strings.Cut(record[3:], "...")
			label = strings.TrimPrefix(strings.TrimPrefix(label, "No commits yet on "), "Initial commit on ")
			if strings.HasPrefix(label, "HEAD (") {
				label = "HEAD（已分离）"
			}
			result.Branch = label
			continue
		}
		path, ok := review.localPath(record[3:])
		var old string
		if strings.ContainsAny(xy, "RC") {
			line, data, complete = bytes.Cut(data, []byte{0})
			if !complete {
				result.Truncated = true
				break
			}
			old, _ = review.localPath(string(line))
		}
		if !ok {
			result.Truncated = true
			continue
		}
		add := func(group, status, previous string) {
			if len(result.Changes) >= gitListLimit {
				result.Truncated = true
				return
			}
			result.Changes = append(result.Changes, gitChange{path, previous, group, status})
		}
		switch xy {
		case "??":
			if !slices.Contains(review.nestedWorktrees, path) {
				add("untracked", "untracked", "")
			}
		case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
			add("conflict", "conflict", "")
		default:
			for index, group := range []string{"staged", "unstaged"} {
				if label, found := gitStatuses[xy[index]]; found {
					previous := ""
					if xy[index] == 'R' || xy[index] == 'C' {
						previous = old
					}
					add(group, label, previous)
				}
			}
		}
	}
	return result, nil
}

func (review *gitReview) readRef(ctx context.Context, args ...string) (string, error) {
	out, _, err := review.run(ctx, 64<<10, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil || out.truncated {
		return "", gitReviewError(ctx)
	}
	return strings.TrimSpace(out.buf.String()), nil
}

func (review *gitReview) head(ctx context.Context) (string, error) {
	return review.readRef(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
}

type gitRecordWriter struct {
	pending []byte
	visit   func([]byte)
}

func (out *gitRecordWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) != 0 {
		end := bytes.IndexByte(data, 0)
		size := len(data)
		if end >= 0 {
			size = end + 1
		}
		if len(out.pending)+size > gitRecordLimit {
			return written, errors.New("Git 输出记录过大")
		}
		out.pending = append(out.pending, data[:size]...)
		if end >= 0 {
			out.visit(out.pending)
			out.pending = out.pending[:0]
		}
		written += size
		data = data[size:]
	}
	return written, nil
}

func (review *gitReview) readRepoRecords(ctx context.Context, args []string, visit func([]byte)) error {
	cmd := review.readCommand(ctx, args...)
	cmd.Dir = review.root
	records := &gitRecordWriter{visit: visit}
	cmd.Stdout = records
	// Let os/exec close the pipe if a descendant keeps it open after Git
	// exits. Reading StdoutPipe before Wait would bypass WaitDelay.
	if err := cmd.Run(); err != nil {
		return err
	}
	if len(records.pending) != 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (review *gitReview) indexState(ctx context.Context) (gitIndexState, error) {
	branch, err := review.readRef(ctx, "symbolic-ref", "--quiet", "HEAD")
	state := gitIndexState{ref: branch}
	if err != nil {
		return state, err
	}
	ref := branch
	if ref == "" {
		ref = "HEAD"
	}
	state.head, err = review.readRef(ctx, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return state, err
	}
	base := state.head
	if base == "" {
		// Pin the comparison to the empty tree even if HEAD is born while
		// the snapshot is being verified. Git supplies the repository's hash format.
		out, _, err := review.run(ctx, 1024, "hash-object", "-t", "tree", "--stdin")
		if err != nil || out.truncated {
			return state, gitReviewError(ctx)
		}
		base = strings.TrimSpace(out.buf.String())
	}
	// A commit consumes the whole index. Stream every entry, including conflict
	// stages, so the version and eligibility are independent of the display cap.
	// Scope the version to the target branch even when two refs share a HEAD.
	digest := sha256.New()
	io.WriteString(digest, branch)
	digest.Write([]byte{0})
	err = review.readRepoRecords(ctx, []string{"ls-files", "--stage", "-v", "-z"}, func(record []byte) {
		digest.Write(record)
		if meta, _, ok := bytes.Cut(record, []byte{'\t'}); ok && len(meta) != 0 && meta[len(meta)-1] != '0' {
			state.hasConflicts = true
		}
	})
	if err != nil {
		return state, gitReviewError(ctx)
	}
	// The cached diff also distinguishes an intent-to-add entry from a staged
	// empty file, which can have the same object ID in ls-files.
	digest.Write([]byte{0})
	err = review.readRepoRecords(ctx, []string{"diff", "--cached", "--name-only", "-z", "--no-renames", "--no-relative",
		"--ignore-submodules=dirty", "--no-ext-diff", "--no-textconv", "--ita-invisible-in-index", base, "--"}, func(record []byte) {
		digest.Write(record)
		if strings.HasPrefix(string(record), review.prefix) && !bridgeGitPathContains(review.bridgeGitPaths, string(record)) {
			state.hasStaged = true
		} else {
			state.stagedOutside = true
		}
	})
	if err != nil {
		return state, gitReviewError(ctx)
	}
	state.hash = hex.EncodeToString(digest.Sum(nil))
	return state, nil
}

func (review *gitReview) overview(ctx context.Context) (gitReviewStatus, error) {
	index, err := review.indexState(ctx)
	if err != nil {
		return gitReviewStatus{}, err
	}
	result, err := review.status(ctx, ".")
	result.Head, result.IndexHash = index.head, index.hash
	result.CanCommit = index.hasStaged && !index.hasConflicts && !index.stagedOutside
	return result, err
}

func gitHeaderPath(path string) string {
	if strings.ContainsAny(path, "\r\n\t\"\\") {
		return strconv.Quote(path)
	}
	return path
}

func untrackedPatch(root *os.Root, path string) (gitPatch, error) {
	name, err := relPath(path)
	if err != nil {
		return gitPatch{}, err
	}
	entry, err := root.Lstat(name)
	if err != nil {
		return gitPatch{}, errors.New("文件已变化，请刷新列表")
	}
	switch {
	case entry.IsDir():
		return gitPatch{Patch: "该目录为独立仓库，请选择该目录后查看改动。"}, nil
	case entry.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(name)
		if err != nil {
			return gitPatch{}, err
		}
		return newFilePatch(path, []byte(target), false), nil
	case !entry.Mode().IsRegular():
		return gitPatch{Patch: "该项目为特殊文件，无法显示文本差异。"}, nil
	}
	f, err := root.OpenFile(name, ignoreFileOpenFlags, 0)
	if err != nil {
		return gitPatch{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(entry, opened) {
		return gitPatch{}, errors.New("文件已变化，请刷新列表")
	}
	data, err := io.ReadAll(io.LimitReader(f, gitPatchLimit+1))
	if err != nil {
		return gitPatch{}, err
	}
	long := len(data) > gitPatchLimit
	if long {
		data = data[:gitPatchLimit]
		for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
			if utf8.RuneStart(data[i]) {
				if !utf8.FullRune(data[i:]) {
					data = data[:i]
				}
				break
			}
		}
	}
	return newFilePatch(path, data, long), nil
}

func newFilePatch(path string, data []byte, long bool) gitPatch {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return gitPatch{Binary: true}
	}
	header := "--- /dev/null\n+++ " + gitHeaderPath("b/"+path) + "\n"
	lineCount := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lineCount++
	}
	out := gitOutput{limit: gitPatchLimit}
	out.Write([]byte(header))
	if lineCount > 0 {
		// A clipped source has no known total line count. Describe just the
		// captured hunk, and tell the UI it is only a preview.
		out.Write([]byte("@@ -0,0 +1," + strconv.Itoa(lineCount) + " @@\n"))
		for line := range bytes.SplitAfterSeq(data, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			out.Write([]byte("+"))
			out.Write(line)
		}
		if !long && data[len(data)-1] != '\n' {
			out.Write([]byte("\n\\ No newline at end of file\n"))
		}
	}
	return gitPatch{Patch: strings.ToValidUTF8(out.buf.String(), "�"), Truncated: long || out.truncated}
}

func (review *gitReview) diff(ctx context.Context, root *os.Root, item gitChange) (gitPatch, error) {
	if item.Group == "untracked" {
		return untrackedPatch(root, item.Path)
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--relative", "--find-renames", "--ignore-submodules=dirty", "--submodule=short"}
	if review.bridgeRoot != nil {
		args[len(args)-2] = "--ignore-submodules=all"
	}
	if item.Group == "staged" {
		args = append(args, "--cached")
	}
	args = append(args, "--", item.Path)
	if item.PreviousPath != "" {
		args = append(args, item.PreviousPath)
	}
	out, _, err := review.run(ctx, gitPatchLimit, args...)
	if err != nil {
		return gitPatch{}, gitReviewError(ctx)
	}
	data := out.buf.Bytes()
	if bytes.IndexByte(data, 0) >= 0 || bytes.Contains(data, []byte("\nBinary files ")) || (!out.truncated && !utf8.Valid(data)) {
		return gitPatch{Binary: true}, nil
	}
	return gitPatch{Patch: strings.ToValidUTF8(out.buf.String(), "�"), Truncated: out.truncated}, nil
}

func gitReviewRPC(ctx context.Context, pr project, q rpc, nestedWorktrees ...string) (any, error) {
	root, err := projectRoot(pr)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	review := gitReview{directory: pr.Path, nestedWorktrees: nestedWorktrees}
	return review.reviewRPC(ctx, root, q)
}

func (review *gitReview) reviewRPC(ctx context.Context, root *os.Root, q rpc) (any, error) {
	paths := []string{"."}
	if q.Op == "git.diff" {
		if name, err := relPath(q.Path); err != nil || name == "." {
			return nil, errors.New("请选择项目内的 Git 改动")
		}
		paths = []string{q.Path}
		if q.Target != "" {
			if name, err := relPath(q.Target); err != nil || name == "." {
				return nil, errors.New("无效的 Git 变更原路径")
			}
			paths = append(paths, q.Target)
		}
	}
	repo, err := review.discover(ctx)
	if err != nil {
		return nil, err
	}
	if !repo {
		if q.Op == "git.status" {
			return gitReviewStatus{Changes: []gitChange{}}, nil
		}
		return nil, errGitNoWorktree
	}
	if q.Op == "git.status" {
		return review.overview(ctx)
	}
	status, err := review.status(ctx, paths...)
	if err != nil {
		return nil, err
	}
	for _, change := range status.Changes {
		if change.Path == q.Path && change.Group == q.Stage {
			return review.diff(ctx, root, change)
		}
	}
	return nil, errGitChangeStale
}

func stageGitPaths(paths, nestedWorktrees []string) ([]string, error) {
	if len(nestedWorktrees) == 0 {
		return append([]string{"add", "-A", "--"}, paths...), nil
	}
	args := []string{"--no-literal-pathspecs", "add", "-A", "--"}
	for _, path := range paths {
		for _, nested := range nestedWorktrees {
			if path == nested || strings.HasPrefix(path, nested+"/") {
				return nil, errors.New("请在对应的 Worktree 中暂存改动")
			}
		}
		args = append(args, ":(literal)"+path)
	}
	for _, nested := range nestedWorktrees {
		args = append(args, ":(exclude,literal)"+nested)
	}
	return args, nil
}

func (a *agent) gitWriteRPC(ctx context.Context, pr project, q rpc) (any, error) {
	text, err := gitWriteInputs(q)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitWorkspaceTimeout)
	defer cancel()
	unlock, err := a.lockGit(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	root, err := projectRoot(pr)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	review := gitReview{directory: pr.Path, nestedWorktrees: a.projects.nestedManagedWorktrees(pr.Path)}
	return review.writeRPC(ctx, q, text, func() { a.broadcast(workEvent{Event: "fs", Project: pr.ID}) })
}

func gitWriteInputs(q rpc) (string, error) {
	for _, path := range []string{q.Path, q.Target} {
		if path != "" {
			if _, err := relPath(path); err != nil || path == "." {
				return "", errors.New("请选择项目内的 Git 改动")
			}
		}
	}
	if q.Op != "git.commit" && q.Stage != "all" && q.Path == "" {
		return "", errors.New("请选择项目内的 Git 改动")
	}
	text := strings.TrimSpace(q.Text)
	if q.Op == "git.commit" {
		if text == "" {
			return "", errors.New("请输入提交说明")
		}
		if len(text) > 8192 || strings.ContainsRune(text, 0) {
			return "", errors.New("提交说明不能超过 8192 字节或包含空字符")
		}
	}

	return text, nil
}

func (review *gitReview) writeRPC(ctx context.Context, q rpc, text string, changed func()) (any, error) {
	repo, err := review.discover(ctx)
	if err != nil {
		return nil, err
	}
	if !repo {
		return nil, errGitNoWorktree
	}

	paths := []string{q.Path}
	if q.Stage == "all" {
		paths = []string{"."}
	} else if q.Target != "" {
		paths = append(paths, q.Target)
	}
	var cmd *exec.Cmd
	var commit string
	switch q.Op {
	case "git.stage":
		args, err := stageGitPaths(paths, review.nestedWorktrees)
		if err != nil {
			return nil, err
		}
		cmd = review.command(ctx, args...)
	case "git.unstage":
		head, err := review.head(ctx)
		if err != nil {
			return nil, err
		}
		if head != "" {
			cmd = review.command(ctx, append([]string{"restore", "--staged", "--"}, paths...)...)
		} else {
			// With no HEAD, remove only the index entry even if the worktree
			// file has been edited since staging.
			args := []string{"rm", "--cached", "--force", "--ignore-unmatch"}
			if q.Stage == "all" {
				args = append(args, "-r")
			}
			cmd = review.command(ctx, append(append(args, "--"), paths...)...)
		}
	case "git.commit":
		commit, err = review.commitIndex(ctx, q.Version, text)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("不支持的 Git 操作")
	}
	if cmd != nil {
		if _, detail, err := runGit(cmd, 4096); err != nil {
			return nil, gitWriteError(ctx, q.Op, detail)
		}
	}
	if changed != nil {
		changed()
	}
	if commit != "" {
		return review.commitResult(ctx, commit)
	}
	return review.overview(ctx)
}

var (
	errGitCommitStale = errors.New("暂存区或分支已发生变化，请刷新后再提交")
	errGitNoWorktree  = errors.New("这个项目不在 Git 工作目录内")
	errGitChangeStale = errors.New("改动已变化，请刷新列表")
	errGitAuthor      = errors.New("尚未配置 Git 作者信息（user.name / user.email），请在终端配置后重试")
)

func copyGitIndex(source, target string) error {
	in, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil // An unborn checkout may not have an index yet.
	}
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func (review *gitReview) commitIndex(ctx context.Context, version, message string) (string, error) {
	index, err := review.gitPath(ctx, "--git-path", "index")
	if err != nil {
		return "", err
	}
	temporary, err := os.MkdirTemp("", "iagent-index-")
	if err != nil {
		return "", gitWriteError(ctx, "git.commit", "")
	}
	defer os.RemoveAll(temporary)
	copyPath := filepath.Join(temporary, "index")
	if err := copyGitIndex(index, copyPath); err != nil {
		return "", gitWriteError(ctx, "git.commit", "")
	}
	// Git atomically replaces the real index. Verify the copy and write its
	// tree so subsequent staging cannot change the commit or be overwritten.
	snapshot := *review
	snapshot.env = slices.Concat(review.env, []string{"GIT_INDEX_FILE=" + copyPath})
	current, err := snapshot.indexState(ctx)
	if err != nil {
		return "", err
	}
	switch {
	case version == "" || version != current.head+":"+current.hash:
		return "", errGitCommitStale
	case current.hasConflicts:
		return "", errors.New("存在未解决的合并冲突，请先处理冲突")
	case !current.hasStaged:
		return "", errors.New("没有已暂存的改动可提交")
	case current.stagedOutside:
		return "", errors.New("暂存区包含项目外的改动，请在仓库根目录提交")
	}
	// An in-progress operation can need extra parents or sequencer cleanup.
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer"} {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(index), name)); !errors.Is(err, os.ErrNotExist) {
			return "", errors.New("仓库中有尚未完成的 Git 操作，请在终端完成后再提交")
		}
	}
	out, detail, err := snapshot.run(ctx, 4096, "-c", "core.splitIndex=false", "write-tree")
	if err != nil || out.truncated {
		return "", gitWriteError(ctx, "git.commit", detail)
	}
	args := []string{"commit-tree", strings.TrimSpace(out.buf.String()), "-F", "-"}
	if current.head != "" {
		args = append(args, "-p", current.head)
	}
	cmd := review.command(ctx, args...)
	cmd.Stdin = strings.NewReader(message + "\n")
	out, detail, err = runGit(cmd, 4096)
	if err != nil || out.truncated {
		return "", gitWriteError(ctx, "git.commit", detail)
	}
	commit := strings.TrimSpace(out.buf.String())
	branch, err := review.readRef(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	if branch != current.ref {
		return "", errGitCommitStale
	}
	ref := current.ref
	if ref == "" {
		ref = "HEAD"
	}
	subject, _, _ := strings.Cut(message, "\n")
	_, detail, err = runGit(review.command(ctx, "update-ref", "--no-deref", "-m", "commit: "+subject, ref, commit, current.head), 4096)
	if err != nil {
		if strings.Contains(detail, "but expected") || strings.Contains(detail, "reference already exists") {
			return "", errGitCommitStale
		}
		return "", gitWriteError(ctx, "git.commit", detail)
	}
	return commit, nil
}

func gitWriteError(ctx context.Context, op, detail string) error {
	if ctx.Err() != nil {
		return errors.New("Git 操作超时或连接已断开，请刷新后检查结果")
	}
	if op == "git.commit" && (strings.Contains(detail, "identity unknown") || strings.Contains(detail, "empty ident name") || strings.Contains(detail, "empty ident email") ||
		strings.Contains(detail, "unable to auto-detect email address")) {
		return errGitAuthor
	}
	if detail = strings.ToValidUTF8(strings.TrimSpace(detail), "�"); detail != "" {
		return errors.New(detail)
	}
	return errors.New("设备未能完成 Git 操作，请刷新后重试")
}

func (review *gitReview) commitResult(ctx context.Context, commit string) (gitCommitResult, error) {
	out, _, err := review.run(ctx, 16<<10, "log", "-1", "--no-show-signature", "--encoding=UTF-8", "--format=format:%h%x00%H%x00%s", commit, "--")
	parts := strings.SplitN(out.buf.String(), "\x00", 3)
	if err != nil || out.truncated || len(parts) != 3 {
		return gitCommitResult{}, gitReviewError(ctx)
	}
	status, err := review.overview(ctx)
	if err != nil {
		return gitCommitResult{}, err
	}
	return gitCommitResult{Commit: parts[0], FullHash: parts[1], Subject: parts[2], Branch: status.Branch, Status: status}, nil
}

func bridgeGit(ctx context.Context, root *os.Root, pr project, q rpc) (any, error) {
	for _, path := range []string{q.Path, q.Target} {
		if path == "" {
			continue
		}
		if _, err := bridgeWorkspacePath(root, path, false); err != nil {
			return nil, err
		}
	}
	review := gitReview{directory: pr.Path, bridgeRoot: root}
	var value any
	var err error
	switch q.Op {
	case "git.status", "git.diff":
		if q.Op == "git.diff" && (q.Path == "" || q.Path == ".") {
			return nil, newBridgeError("INVALID_ARGUMENT", "Select a Git change inside the workspace")
		}
		value, err = review.reviewRPC(ctx, root, q)
	case "git.branches":
		value, err = review.bridgeBranches(ctx)
	default:
		text, inputErr := gitWriteInputs(q)
		if inputErr != nil {
			return nil, newBridgeError("INVALID_ARGUMENT", "Invalid Git path or commit message")
		}
		value, err = review.writeRPC(ctx, q, text, nil)
	}
	var problem *bridgeProblem
	switch {
	case err == nil:
		return value, nil
	case ctx.Err() != nil:
		return nil, bridgeError(ctx.Err())
	case errors.As(err, &problem):
		return nil, problem
	case errors.Is(err, errGitCommitStale), errors.Is(err, errGitChangeStale):
		return nil, newBridgeError("CONFLICT", "The Git index or change has been updated")
	case errors.Is(err, errGitNoWorktree):
		return nil, newBridgeError("NOT_FOUND", "No Git worktree exists inside the authorized root")
	case errors.Is(err, errGitAuthor):
		return nil, newBridgeError("INVALID_ARGUMENT", "Configure user.name and user.email in the workspace Git repository")
	default:
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Git could not complete the workspace operation")
	}
}

func (review *gitReview) bridgeBranches(ctx context.Context) (gitBranchList, error) {
	repository, err := review.discover(ctx)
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

func bridgeGitDenied() error {
	return newBridgeError("FORBIDDEN", "The Git repository references an unsafe path or configuration")
}

type bridgeGitDirectories struct {
	git, common string // Relative to the already open workspace root.
}

func bridgeGitPathContains(dirs []string, path string) bool {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		relative, err := filepath.Rel(dir, path)
		if err == nil && (relative == "." || filepath.IsLocal(relative)) {
			return true
		}
	}
	return false
}

func bridgeWorkspaceGitDirs(root *os.Root) []string {
	dirs, repo, err := bridgeGitDirs(root, ".")
	if err != nil || !repo {
		return nil
	}
	return []string{dirs.git, dirs.common}
}

func (review *gitReview) discoverBridge(ctx context.Context) (bool, error) {
	root := review.bridgeRoot
	dirs, repository, err := bridgeGitDirs(root, ".")
	if err != nil || !repository {
		return false, err
	}
	review.env = append(review.env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1")
	checked := make(map[string]bool)
	if err := review.checkGitMetadata(ctx, dirs, ".", checked); err != nil {
		return false, err
	}
	// Git can inspect a nested repository while walking untracked files or
	// adding a directory. Validate its metadata before starting those walks.
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return bridgeGitDenied()
		}
		if path == "." {
			return nil
		}
		name := filepath.FromSlash(path)
		if name == dirs.git || name == dirs.common {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(entry.Name(), ".git") {
			return nil
		}
		nested, repository, err := bridgeGitDirs(root, filepath.Dir(name))
		if err != nil || !repository {
			return bridgeGitDenied()
		}
		if err := review.checkGitMetadata(ctx, nested, filepath.Dir(name), checked); err != nil {
			return err
		}
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for path := range checked {
		review.bridgeGitPaths = append(review.bridgeGitPaths, filepath.ToSlash(path))
	}
	slices.Sort(review.bridgeGitPaths)
	// An in-root gitfile may point at metadata with a name Git would otherwise
	// treat as untracked. Exclude these paths from staging.
	review.nestedWorktrees = review.bridgeGitPaths
	review.env = append(review.env,
		"GIT_DIR="+filepath.Join(review.directory, dirs.git),
		"GIT_COMMON_DIR="+filepath.Join(review.directory, dirs.common),
		"GIT_WORK_TREE="+review.directory,
	)
	review.root = review.directory
	return true, nil
}

func bridgeGitDirs(root *os.Root, worktree string) (bridgeGitDirectories, bool, error) {
	marker := filepath.Join(worktree, ".git")
	info, err := root.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return bridgeGitDirectories{}, false, nil
	}
	if err != nil {
		return bridgeGitDirectories{}, false, bridgeGitDenied()
	}
	gitDir := marker
	if !info.IsDir() {
		line, err := bridgeGitFile(root, marker, 64<<10)
		if err != nil {
			return bridgeGitDirectories{}, false, err
		}
		target, ok := strings.CutPrefix(strings.TrimRight(string(line), "\r\n"), "gitdir: ")
		if !ok {
			return bridgeGitDirectories{}, false, bridgeGitDenied()
		}
		gitDir, err = bridgeGitDirPath(root, worktree, target)
		if err != nil {
			return bridgeGitDirectories{}, false, err
		}
	}
	common := gitDir
	line, err := bridgeGitFile(root, filepath.Join(gitDir, "commondir"), 64<<10)
	if err == nil {
		common, err = bridgeGitDirPath(root, gitDir, strings.TrimRight(string(line), "\r\n"))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return bridgeGitDirectories{}, false, err
	}
	return bridgeGitDirectories{git: gitDir, common: common}, true, nil
}

func bridgeGitDirPath(root *os.Root, base, raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") || !utf8.ValidString(raw) {
		return "", bridgeGitDenied()
	}
	path := filepath.FromSlash(raw)
	if !filepath.IsAbs(path) {
		path = filepath.Join(root.Name(), base, path)
	}
	name, err := filepath.Rel(root.Name(), path)
	if err != nil || name == "." || !filepath.IsLocal(name) || bridgeCheckGitPath(root, name) != nil {
		return "", bridgeGitDenied()
	}
	if info, err := root.Lstat(name); err != nil || !info.IsDir() {
		return "", bridgeGitDenied()
	}
	return name, nil
}

func bridgeGitFile(root *os.Root, name string, limit int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, bridgeGitDenied()
	}
	file, err := root.OpenFile(name, ignoreFileOpenFlags, 0)
	if err != nil {
		return nil, bridgeGitDenied()
	}
	defer file.Close()
	if item, err := file.Stat(); err != nil || !os.SameFile(info, item) {
		return nil, bridgeGitDenied()
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, bridgeGitDenied()
	}
	return data, nil
}

func (review *gitReview) checkGitMetadata(ctx context.Context, dirs bridgeGitDirectories, worktree string, checked map[string]bool) error {
	root := review.bridgeRoot
	for _, dir := range []string{dirs.common, dirs.git} {
		if checked[dir] {
			continue
		}
		err := fs.WalkDir(root.FS(), filepath.ToSlash(dir), func(path string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return bridgeGitDenied()
			}
			if path == filepath.ToSlash(filepath.Join(dir, "hooks")) && entry.IsDir() {
				return fs.SkipDir
			}
			if entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 || (!entry.IsDir() && !entry.Type().IsRegular()) {
				return bridgeGitDenied()
			}
			lower := strings.ToLower(path)
			if strings.HasSuffix(lower, "/objects/info/alternates") || strings.HasSuffix(lower, "/objects/info/http-alternates") {
				return bridgeGitDenied()
			}
			return nil
		})
		if err != nil {
			return err
		}
		checked[dir] = true
	}
	if err := review.checkGitConfig(ctx, filepath.Join(dirs.common, "config"), dirs.git, worktree); err != nil {
		return err
	}
	return review.checkGitConfig(ctx, filepath.Join(dirs.git, "config.worktree"), dirs.git, worktree)
}

func (review *gitReview) checkGitConfig(ctx context.Context, path, gitDir, worktree string) error {
	config, err := bridgeGitFile(review.bridgeRoot, path, 256<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return bridgeGitDenied()
	}
	// Parse only the bytes we inspected. Disable discovery and include expansion
	// while asking Git to parse its own configuration syntax.
	cmd := review.command(ctx, "config", "--file", "-", "--no-includes", "--null", "--list")
	cmd.Env = append(cmd.Env, "GIT_DIR="+os.DevNull)
	cmd.Stdin = bytes.NewReader(config)
	output, _, err := runGit(cmd, 1<<20)
	if err != nil || output.truncated {
		return bridgeGitDenied()
	}
	for entry := range strings.SplitSeq(output.buf.String(), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		key = strings.ToLower(key)
		switch {
		case key == "include.path", strings.HasPrefix(key, "includeif."), strings.HasPrefix(key, "filter."),
			key == "core.alternaterefscommand":
			return bridgeGitDenied()
		case key == "core.worktree":
			directory := filepath.FromSlash(value)
			if !filepath.IsAbs(directory) {
				directory = filepath.Join(review.directory, gitDir, directory)
			}
			if pathKey(directory) != pathKey(filepath.Join(review.directory, worktree)) {
				return bridgeGitDenied()
			}
		}
	}
	return nil
}
