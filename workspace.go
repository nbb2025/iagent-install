package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fsnotify/fsnotify"
	ignore "github.com/sabhiram/go-gitignore"
)

const maxFileSize = 2 << 20

var (
	errFileConflict = errors.New("工作区条目已发生变化")
	errFileText     = errors.New("工作区文件不是可编辑的文本")
)

type fileConflictError struct{ message string }

func (e *fileConflictError) Error() string { return e.message }
func (e *fileConflictError) Unwrap() error { return errFileConflict }

type fileTextError struct{ message string }

func (e *fileTextError) Error() string { return e.message }
func (e *fileTextError) Unwrap() error { return errFileText }

type projectWorktree struct {
	ParentProject string `json:"parentProject"`
	RepoRoot      string `json:"repoRoot"`
	Branch        string `json:"branch"`
	BaseBranch    string `json:"baseBranch,omitempty"`
	Managed       bool   `json:"managed"`
}

type project struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Path     string           `json:"path"`
	Worktree *projectWorktree `json:"worktree,omitempty"`
}
type fileItem struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
}
type fileText struct {
	Text    string `json:"text"`
	Version string `json:"version"`
}
type workEvent struct {
	Revision uint64           `json:"revision,omitempty"`
	Activity *sessionActivity `json:"activity,omitempty"`
	Chat     string           `json:"chat,omitempty"`
	Receipt  *approvalReceipt `json:"receipt,omitempty"`
	Timing   *turnTiming      `json:"timing,omitempty"`
	Event    string           `json:"event"`
	Project  string           `json:"project,omitempty"`
	Path     string           `json:"path,omitempty"`
	Terminal string           `json:"terminal,omitempty"`
}
type workspaces struct {
	dir, home, defaultPath, private string
	mu                              sync.Mutex
	watched                         map[string]map[string]bool
	watchMu                         sync.Mutex
	watcher                         workspaceWatcher
	emit                            func(workEvent)
}

type workspaceWatcher interface {
	Add(string) error
	Remove(string) error
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func pathKey(s string) string {
	s = filepath.Clean(s)
	if runtime.GOOS == "windows" {
		return strings.ToLower(s)
	}
	return s
}
func inside(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	if err == nil && (rel == "." || filepath.IsLocal(rel)) {
		return true
	}
	// On a case-insensitive macOS volume paths can use different spellings.
	if runtime.GOOS != "darwin" {
		return false
	}
	root, err := os.Stat(base)
	if err != nil {
		return false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		if item, e := os.Stat(dir); e == nil && os.SameFile(root, item) {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}
func canonical(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("请输入绑定电脑上的绝对目录路径")
	}
	p, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("所选路径不是目录")
	}
	return filepath.Clean(p), nil
}
func newWorkspaces(ctx context.Context, data, base string, emit func(workEvent)) (*workspaces, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if base == "" {
		base = filepath.Join(home, "iAgent Projects")
	}
	if err = os.MkdirAll(base, 0700); err != nil {
		return nil, err
	}
	dir := filepath.Join(data, "workspaces")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	private, err := canonical(data)
	if err != nil {
		return nil, err
	}
	w := &workspaces{dir: dir, home: home, private: private, watched: make(map[string]map[string]bool), emit: emit}
	p, err := w.grant(base)
	if err != nil {
		return nil, err
	}
	w.defaultPath = p.Path
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w.watcher = watcher
	go w.watch(watcher.Events, watcher.Errors)
	context.AfterFunc(ctx, func() {
		w.watchMu.Lock()
		defer w.watchMu.Unlock()
		_ = watcher.Close()
		w.watcher = nil
	})
	return w, nil
}
func (w *workspaces) grant(path string) (project, error) {
	return w.grantProject(path, nil)
}

func (w *workspaces) grantWorktree(path string, meta projectWorktree) (project, error) {
	return w.grantProject(path, &meta)
}

func (w *workspaces) projectDirectory(path string) (string, error) {
	path, err := canonical(path)
	if err != nil {
		return "", err
	}
	if inside(path, w.private) || inside(w.private, path) || filepath.Dir(path) == path {
		return "", errors.New("请选择具体项目目录，避免包含 Agent 私有数据或整个磁盘")
	}
	return path, nil
}

func (w *workspaces) grantProject(path string, meta *projectWorktree) (project, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	checked, err := w.projectDirectory(path)
	if err != nil {
		return project{}, err
	}
	if meta != nil && pathKey(checked) != pathKey(path) {
		return project{}, errors.New("Worktree 存储位置已变化，请重试")
	}
	path = checked
	p := project{ID: digest([]byte(pathKey(path)))[:32], Name: filepath.Base(path), Path: path}
	if meta == nil {
		if existing, err := w.project(p.ID); err == nil {
			meta = existing.Worktree
		}
	}
	if meta != nil {
		p.Name, p.Worktree = filepath.Base(meta.RepoRoot), meta
	}
	raw, _ := json.Marshal(p)
	err = savePrivateFile(filepath.Join(w.dir, p.ID+".json"), raw)
	return p, err
}

func validProjectID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

func (w *workspaces) revoke(id string) error {
	if !validProjectID(id) {
		return errors.New("请先选择项目目录")
	}
	w.watchMu.Lock()
	defer w.watchMu.Unlock()
	w.mu.Lock()
	if err := os.Remove(filepath.Join(w.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		w.mu.Unlock()
		return err
	}
	var removed []string
	for path, ids := range w.watched {
		delete(ids, id)
		if len(ids) == 0 {
			delete(w.watched, path)
			removed = append(removed, path)
		}
	}
	w.mu.Unlock()
	if w.watcher != nil {
		for _, path := range removed {
			_ = w.watcher.Remove(path)
		}
	}
	return nil
}

func (w *workspaces) project(id string) (project, error) {
	if !validProjectID(id) {
		return project{}, errors.New("请先选择项目目录")
	}
	buf, err := os.ReadFile(filepath.Join(w.dir, id+".json"))
	if err != nil {
		return project{}, errors.New("未授权的项目目录")
	}
	var p project
	if json.Unmarshal(buf, &p) != nil || p.ID != id || digest([]byte(pathKey(p.Path)))[:32] != id {
		return project{}, errors.New("项目记录无效")
	}
	return p, nil
}
func (w *workspaces) projects() []project {
	entries, _ := os.ReadDir(w.dir)
	result := []project{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			p, err := w.project(strings.TrimSuffix(e.Name(), ".json"))
			if err == nil {
				result = append(result, p)
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}
func (w *workspaces) permitted(path string, local bool) (string, error) {
	dir, err := canonical(path)
	if err != nil {
		return "", err
	}
	if inside(w.private, dir) {
		return "", errors.New("无法浏览 Agent 私有目录")
	}
	if local {
		return dir, nil
	}
	for _, p := range w.projects() {
		registered, e := canonical(p.Path)
		if e == nil && pathKey(registered) == pathKey(p.Path) && inside(registered, dir) {
			return dir, nil
		}
	}
	return "", errors.New("请先在设备上授权这个目录，或在已授权的项目下选择")
}
func (w *workspaces) browse(path string, local bool) (any, error) {
	if path == "" {
		if local {
			path = w.home
		} else {
			path = w.defaultPath
		}
	}
	dir, err := w.permitted(path, local)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	dirs := []string{}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !inside(w.private, filepath.Join(dir, e.Name())) {
			dirs = append(dirs, e.Name())
		}
	}
	parent := ""
	if d := filepath.Dir(dir); d != dir {
		if _, e := w.permitted(d, local); e == nil {
			parent = d
		}
	}
	return map[string]any{"path": dir, "parent": parent, "directories": dirs, "separator": string(filepath.Separator)}, nil
}
func relPath(s string) (string, error) {
	if s == "" || s == "." {
		return ".", nil
	}
	if !fs.ValidPath(s) || strings.ContainsAny(s, "\\:\x00") {
		return "", errors.New("无效的项目相对路径")
	}
	for _, part := range strings.Split(s, "/") {
		if strings.EqualFold(part, ".git") {
			return "", errors.New("Git 内部目录不可修改")
		}
	}
	return filepath.Localize(s)
}
func bridgeRelativePath(path string) (string, error) {
	for part := range strings.SplitSeq(path, "/") {
		folded := strings.Map(func(char rune) rune {
			if unicode.Is(unicode.Cf, char) {
				return -1
			}
			return unicode.ToLower(char)
		}, part)
		folded = strings.TrimRight(folded, ". ")
		if folded == ".git" || (runtime.GOOS == "windows" && strings.HasPrefix(folded, "git~")) {
			return "", newBridgeError("FORBIDDEN", "Git internals cannot be accessed as workspace files")
		}
	}
	name, err := relPath(path)
	if err != nil {
		return "", newBridgeError("INVALID_ARGUMENT", "Invalid project-relative path")
	}
	return name, nil
}

// Resolve workspace links through the rooted handle. Validation runs again
// after every link so an in-root alias cannot expose Git metadata.
func bridgeWorkspacePath(root *os.Root, path string, keepFinalLink bool) (string, error) {
	name, err := bridgeRelativePath(path)
	if err != nil {
		return "", err
	}
	gitDirs := bridgeWorkspaceGitDirs(root)
	var finalLink string
	for range 16 {
		if bridgeGitPathContains(gitDirs, name) {
			return "", newBridgeError("FORBIDDEN", "Git internals cannot be accessed as workspace files")
		}
		resolved, link, err := bridgeResolveLink(root, name)
		if err != nil {
			return "", err
		}
		if link == "" {
			if finalLink != "" {
				return finalLink, nil
			}
			return resolved, nil
		}
		if keepFinalLink && finalLink == "" && link == name {
			finalLink = name
		}
		name = resolved
	}
	return "", newBridgeError("FORBIDDEN", "The workspace path contains too many filesystem links")
}

func bridgeResolveLink(root *os.Root, name string) (resolved, link string, err error) {
	current := "."
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return name, "", nil
		}
		if err != nil {
			return "", "", bridgeFileError(err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(current)
			if err != nil || filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
				return "", "", newBridgeError("FORBIDDEN", "The link leaves the authorized workspace")
			}
			target = filepath.Join(filepath.Dir(current), target)
			if !filepath.IsLocal(target) {
				return "", "", newBridgeError("FORBIDDEN", "The link leaves the authorized workspace")
			}
			rest := filepath.Join(parts[i+1:]...)
			resolved, err := bridgeRelativePath(filepath.ToSlash(target))
			if err == nil {
				resolved, err = bridgeRelativePath(filepath.ToSlash(filepath.Join(resolved, rest)))
			}
			return resolved, current, err
		}
		if info.Mode()&os.ModeIrregular != 0 {
			return "", "", newBridgeError("FORBIDDEN", "The workspace path is irregular")
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", "", newBridgeError("INVALID_ARGUMENT", "A parent path is not a directory")
		}
	}
	return name, "", nil
}

// Git must use its real metadata directories, including while it loads config.
func bridgeCheckGitPath(root *os.Root, name string) error {
	current := "."
	for part := range strings.SplitSeq(filepath.ToSlash(name), "/") {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if err != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return bridgeGitDenied()
		}
	}
	return nil
}

func singleName(s string) (string, error) {
	p, e := relPath(s)
	if e != nil || p == "." || filepath.Base(p) != p {
		return "", errors.New("请输入单个文件或目录名称")
	}
	return p, nil
}
func (w *workspaces) selectPath(path, name string, local bool) (project, error) {
	parent, err := w.permitted(path, local)
	if err != nil {
		return project{}, err
	}
	if name != "" {
		part, err := singleName(name)
		if err != nil {
			return project{}, err
		}
		root, err := os.OpenRoot(parent)
		if err != nil {
			return project{}, err
		}
		defer root.Close()
		if err = root.Mkdir(part, 0755); err != nil {
			return project{}, err
		}
		parent = filepath.Join(parent, part)
	}
	checked, e := w.permitted(parent, local)
	if e != nil {
		return project{}, e
	}
	return w.grant(checked)
}
func projectRoot(p project) (*os.Root, error) {
	current, err := canonical(p.Path)
	if err != nil {
		return nil, err
	}
	if pathKey(current) != pathKey(p.Path) {
		return nil, errors.New("项目目录已移动，请重新选择")
	}
	return os.OpenRoot(p.Path)
}
func fileContents(root *os.Root, name string) (fileText, error) {
	i, err := root.Stat(name)
	if err != nil {
		return fileText{}, err
	}
	if !i.Mode().IsRegular() || i.Size() > maxFileSize {
		return fileText{}, &fileTextError{"仅支持不超过 2 MiB 的普通文本文件"}
	}
	f, err := root.Open(name)
	if err != nil {
		return fileText{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return fileText{}, err
	}
	if len(b) > maxFileSize || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return fileText{}, &fileTextError{"文件不是可编辑的 UTF-8 文本"}
	}
	return fileText{string(b), digest(b)}, nil
}
func readIgnoreRules(root *os.Root, path string) *ignore.GitIgnore {
	const limit = 128 << 10
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	f, err := root.OpenFile(path, ignoreFileOpenFlags, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return nil
	}
	return ignore.CompileIgnoreLines(strings.Split(string(b), "\n")...)
}

func ignoreRules(root *os.Root, dir string) map[string]*ignore.GitIgnore {
	rules := map[string]*ignore.GitIgnore{}
	for {
		if rule := readIgnoreRules(root, filepath.Join(dir, ".gitignore")); rule != nil {
			rules[dir] = rule
		}
		if dir == "." {
			break
		}
		dir = filepath.Dir(dir)
	}
	return rules
}
func ignored(name string, dir bool, rules map[string]*ignore.GitIgnore) bool {
	base := filepath.Base(name)
	if base == ".git" || base == "node_modules" || strings.HasPrefix(base, ".iagent-save-") {
		return true
	}
	for d := filepath.Dir(name); ; d = filepath.Dir(d) {
		if rule := rules[d]; rule != nil {
			rel, _ := filepath.Rel(d, name)
			s := filepath.ToSlash(rel)
			if dir {
				s += "/"
			}
			if match, pattern := rule.MatchesPathHow(s); pattern != nil {
				return match
			}
		}
		if d == "." {
			return false
		}
	}
}
func (w *workspaces) listDir(p project, root *os.Root, dir string) ([]fileItem, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	all, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	rules := ignoreRules(root, dir)
	out := []fileItem{}
	for _, e := range all {
		if e.Type()&os.ModeSymlink != 0 || ignored(filepath.Join(dir, e.Name()), e.IsDir(), rules) {
			continue
		}
		out = append(out, fileItem{e.Name(), e.IsDir()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	w.watchDir(p.ID, filepath.Join(p.Path, dir))
	return out, nil
}

func (w *workspaces) watchDir(id, path string) {
	// Serialize backend changes while the event loop continues to drain events.
	w.watchMu.Lock()
	defer w.watchMu.Unlock()
	if w.watcher == nil {
		return
	}
	w.mu.Lock()
	if _, err := w.project(id); err != nil {
		w.mu.Unlock()
		return
	}
	if ids := w.watched[path]; ids != nil {
		ids[id] = true
		w.mu.Unlock()
		return
	}
	if len(w.watched) >= 1024 {
		w.mu.Unlock()
		return
	}
	w.watched[path] = map[string]bool{id: true}
	w.mu.Unlock()
	if err := w.watcher.Add(path); err != nil {
		w.mu.Lock()
		delete(w.watched, path)
		w.mu.Unlock()
	}
}
func (w *workspaces) watch(events <-chan fsnotify.Event, watchErrors <-chan error) {
	pending := map[workEvent]bool{}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				return
			}
			if strings.HasPrefix(filepath.Base(e.Name), ".iagent-save-") {
				continue
			}
			w.mu.Lock()
			for id := range w.watched[filepath.Dir(e.Name)] {
				if p, err := w.project(id); err == nil {
					dir, _ := filepath.Rel(p.Path, filepath.Dir(e.Name))
					pending[workEvent{Event: "fs", Project: id, Path: filepath.ToSlash(dir)}] = true
				}
			}
			if e.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				delete(w.watched, e.Name)
			}
			w.mu.Unlock()
		case _, ok := <-watchErrors:
			if !ok {
				return
			}
			pending[workEvent{Event: "fs"}] = true
		case <-tick.C:
			for e := range pending {
				w.emit(e)
				delete(pending, e)
			}
		}
	}
}
func (w *workspaces) files(p project, op, path, text, version, target string) (any, error) {
	name, err := relPath(path)
	if err != nil {
		return nil, err
	}
	root, err := projectRoot(p)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return w.filesAtRoot(p, root, op, name, text, version, target)
}

func (w *workspaces) filesAtRoot(p project, root *os.Root, op, name, text, version, target string) (any, error) {
	switch op {
	case "files.list":
		return w.listDir(p, root, name)
	case "files.read":
		file, err := fileContents(root, name)
		if err != nil {
			return nil, err
		}
		if file.Version == version {
			return map[string]any{"version": version, "unchanged": true}, nil
		}
		return file, nil
	}
	if name == "." {
		return nil, errors.New("请选择项目内的文件或子目录")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch op {
	case "files.mkdir":
		return nil, root.Mkdir(name, 0755)
	case "files.rename":
		dest, err := relPath(target)
		if err != nil || dest == "." {
			return nil, errors.New("目标名称无效")
		}
		if _, err := root.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			return nil, &fileConflictError{"目标已存在或无法访问"}
		}
		return nil, root.Rename(name, dest)
	case "files.remove":
		return nil, root.Remove(name)
	case "files.write":
		if len(text) > maxFileSize || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return nil, errors.New("只支持不超过 2 MiB 的 UTF-8 文本")
		}
		mode := os.FileMode(0644)
		info, statErr := root.Lstat(name)
		if version == "new" {
			if !errors.Is(statErr, os.ErrNotExist) {
				return nil, &fileConflictError{"文件已存在或无法访问"}
			}
		} else {
			if statErr != nil {
				return nil, statErr
			}
			if !info.Mode().IsRegular() {
				return nil, &fileTextError{"请选择普通文件"}
			}
			old, err := fileContents(root, name)
			if err != nil {
				return nil, err
			}
			if old.Text == text {
				return old, nil
			}
			if version != old.Version {
				return nil, &fileConflictError{"文件已在其他地方修改，请重新读取并对比改动"}
			}
			mode = info.Mode().Perm()
		}
		tmp := filepath.Join(filepath.Dir(name), ".iagent-save-"+randomID(12))
		f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_EXCL|os.O_CREATE, mode)
		if err != nil {
			return nil, err
		}
		defer root.Remove(tmp)
		_, err = io.WriteString(f, text)
		if err == nil {
			err = f.Sync()
		}
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return nil, err
		}
		if version == "new" {
			err = root.Link(tmp, name)
			if err != nil && !errors.Is(err, os.ErrExist) {
				// Some removable drives do not support hard links.
				var dst *os.File
				dst, err = root.OpenFile(name, os.O_WRONLY|os.O_EXCL|os.O_CREATE, mode)
				if err == nil {
					_, err = io.WriteString(dst, text)
					if err == nil {
						err = dst.Sync()
					}
					if closeErr := dst.Close(); err == nil {
						err = closeErr
					}
					if err != nil {
						_ = root.Remove(name)
					}
				}
			}
		} else {
			err = root.Rename(tmp, name)
		}
		if err != nil {
			return nil, fmt.Errorf("保存失败: %w", err)
		}
		return fileText{text, digest([]byte(text))}, nil
	default:
		return nil, errors.New("未知文件操作")
	}
}
