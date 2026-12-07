package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const subagentsCapability = "subagents.v1"

type subagentAttribution struct {
	ChildID string `json:"childId"`
	Role    string `json:"role"`
	Title   string `json:"title"`
	Model   string `json:"model"`
}

type toolApprovalObserver struct{ changed func(bool) }

type proposal struct {
	ID           string               `json:"id"`
	Chat         string               `json:"chat"`
	Project      string               `json:"project"`
	Directory    string               `json:"directory"`
	Command      string               `json:"command"`
	Kind         string               `json:"kind,omitempty"`
	Options      string               `json:"options,omitempty"`
	TurnID       string               `json:"turnId,omitempty"`
	Subagent     *subagentAttribution `json:"subagent,omitempty"`
	bridgeFields string
	answerText   string
	answer       chan approvalReceipt
	deadline     time.Time
	approval     *toolApprovalObserver
}
type toolInput struct {
	Model, OverrideModel, SessionToken, Mode, Permission                    string
	User, Group, ImageGroupID                                               int64
	ImageAutomatic, ImageEdit                                               bool
	CacheVersion                                                            uint64
	ID, Chat, Project, Tool, Path, Text, Version, Old, Replacement, Command string
	Options                                                                 []string
	Offset, Limit                                                           int
	TurnID, Stage                                                           string
	Subagent                                                                *subagentAttribution
	approval                                                                *toolApprovalObserver
}

func (q toolInput) proposal(kind, command, directory string) *proposal {
	return &proposal{ID: q.ID, Chat: q.Chat, Project: q.Project, Kind: kind, Command: command, Directory: directory,
		TurnID: q.TurnID, Subagent: q.Subagent, approval: q.approval}
}

func (q toolInput) allowsSubagentTool() bool {
	if q.Permission != "ask" && q.Permission != "edits" && q.Permission != "auto" {
		return false
	}
	readOnly := q.Mode == "plan"
	switch q.Subagent.Role {
	case "explorer", "code-reviewer":
		readOnly = true
	case "fixer", "test-runner", "ui-designer":
	default:
		return false
	}
	switch q.Tool {
	case "list_files", "read_file", "project.instructions", "git_status", "git_diff":
		return true
	case "ask_user", "write_file", "edit_file", "make_directory", "run_command":
		return !readOnly
	default:
		return false
	}
}

type imageCredential struct {
	keyGrant
	GroupID     int64  `json:"groupId"`
	Model       string `json:"model"`
	Protocol    string `json:"protocol"`
	CanGenerate bool   `json:"canGenerate"`
	CanEdit     bool   `json:"canEdit"`
	EditModel   string `json:"editModel,omitempty"`
}

func (a *agent) resolveImageCredential(ctx context.Context, q toolInput) (imageCredential, error) {
	user, err := a.api.who(ctx, q.SessionToken)
	if err != nil || user.ID != a.owner || user.ID != q.User {
		return imageCredential{}, errors.New("登录已失效，请重新连接设备")
	}
	if q.ImageGroupID < 0 || q.ImageGroupID > 1<<53-1 || (q.ImageAutomatic && q.ImageGroupID != 0) ||
		!imageModelID.MatchString(q.Model) || (q.OverrideModel != "" && !imageModelID.MatchString(q.OverrideModel)) {
		return imageCredential{}, fmt.Errorf("生图分组或模型无效，%s", imageSelectionHelp)
	}
	account := modelAccount{user: user.ID, token: q.SessionToken}
	catalog, err := a.imageCatalog(ctx, account)
	if err != nil {
		return imageCredential{}, err
	}
	var group int64
	var model imageModel
	if q.ImageAutomatic && q.OverrideModel == "" {
		group, model, err = catalog.automatic(q.Group, q.ImageEdit)
	} else if q.ImageAutomatic {
		group, model, err = catalog.resolve(0, q.Group, q.OverrideModel, "")
	} else {
		group, model, err = catalog.resolve(q.ImageGroupID, q.Group, q.Model, q.OverrideModel)
	}
	if err != nil {
		return imageCredential{}, err
	}
	imageGroup := catalog.group(group)
	editModel := imageGroup.pairedEdit(model)
	key, err := a.api.imageKeyGrant(ctx, account, group, a.store, func() error {
		latest, err := a.imageCatalog(ctx, account)
		if err != nil {
			return err
		}
		current := latest.group(group)
		item, found := current.model(model.ID)
		if !found || current.Platform != imageGroup.Platform || item.Protocol != model.Protocol ||
			item.CanGenerate != model.CanGenerate || item.CanEdit != model.CanEdit || current.pairedEdit(item) != editModel {
			return fmt.Errorf("生图分组或模型已变更，%s", imageSelectionHelp)
		}
		return nil
	})
	if err != nil {
		return imageCredential{}, err
	}
	return imageCredential{keyGrant: key, GroupID: group, Model: model.ID, Protocol: model.Protocol,
		CanGenerate: model.CanGenerate, CanEdit: model.CanEdit, EditModel: editModel}, nil
}

func (a *agent) pendingCommands(chat string) []proposal {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	out := []proposal{}
	for _, v := range a.proposals {
		if v.Chat == chat {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func (a *agent) tool(ctx context.Context, q toolInput) (result any, problem error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if q.Subagent != nil && !q.allowsSubagentTool() {
		return nil, errors.New("tool is outside the subagent permission scope")
	}
	if q.Tool == "credentials.refresh" {
		u, err := a.api.who(ctx, q.SessionToken)
		if err != nil || u.ID != a.owner || u.ID != q.User {
			return nil, errors.New("登录已失效，请重新连接设备")
		}
		choices, err := a.api.models(ctx, q.SessionToken, false)
		if err != nil {
			return nil, err
		}
		for _, m := range choices {
			if m.Group == q.Group && m.ID == q.Model {
				return a.api.chatKey(ctx, q.SessionToken, u.ID, q.Group)
			}
		}
		return nil, errors.New("当前账号已无权使用会话模型，请重新选择")
	}
	if q.Tool == "credentials.invalidate" {
		a.api.invalidateChatKey(q.User, q.Group)
		return nil, nil
	}
	if q.Tool == "credentials.image.resolve" {
		return a.resolveImageCredential(ctx, q)
	}
	if q.Tool == "credentials.image.invalidate" {
		// The runtime holds this version from a resolved image credential.
		// It stays scoped to that group even if the catalog grant was revoked.
		if q.User <= 0 || q.User != a.owner || q.ImageGroupID <= 0 || q.ImageGroupID > 1<<53-1 || q.CacheVersion == 0 {
			return nil, errors.New("无效的生图凭据版本")
		}
		a.api.invalidateImageKey(q.User, q.ImageGroupID, q.CacheVersion)
		return nil, nil
	}
	if q.Tool == "ask_user" {
		if q.Chat == "" || strings.TrimSpace(q.Command) == "" || len(q.Command) > 4000 || len(q.Options) > 8 {
			return nil, errors.New("问题格式无效")
		}
		for _, option := range q.Options {
			if strings.TrimSpace(option) == "" || len(option) > 512 {
				return nil, errors.New("问题选项无效")
			}
		}
		options, _ := json.Marshal(q.Options)
		item := q.proposal("question", q.Command, "")
		item.Options = string(options)
		if err := a.awaitApproval(ctx, item); err != nil {
			return nil, err
		}
		return map[string]string{"answer": item.answerText}, nil
	}
	p, err := a.projects.project(q.Project)
	if err != nil {
		return nil, err
	}
	if q.Tool == "project.instructions" {
		r, err := projectRoot(p)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return projectRules(r, q.Path, true)
	}
	if q.Subagent != nil && (q.Tool == "git_status" || q.Tool == "git_diff") {
		op := strings.Replace(q.Tool, "_", ".", 1)
		return gitReviewRPC(ctx, p, rpc{Op: op, Path: q.Path, Stage: q.Stage}, a.projects.nestedManagedWorktrees(p.Path)...)
	}
	if q.Mode == "plan" && q.Tool != "read_file" && q.Tool != "list_files" {
		return nil, errors.New("规划模式只允许读取项目，请先批准执行计划")
	}
	if q.Tool == "mcp.invoke" || ((q.Tool == "write_file" || q.Tool == "edit_file" || q.Tool == "make_directory") && q.Permission == "ask") {
		command := q.Tool + " " + q.Path
		if q.Tool == "mcp.invoke" {
			if strings.TrimSpace(q.Command) == "" || len(q.Command) > 16384 {
				return nil, errors.New("MCP 工具摘要无效")
			}
			command = q.Command
		}
		if q.Permission != "auto" {
			if err := a.awaitApproval(ctx, q.proposal(q.Tool, command, p.Path)); err != nil {
				return nil, err
			}
		}
		if q.Tool == "mcp.invoke" {
			return map[string]bool{"allowed": true}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch q.Tool {
	case "list_files":
		return a.projects.files(p, "files.list", q.Path, "", "", "")
	case "read_file":
		v, err := a.projects.files(p, "files.read", q.Path, "", "", "")
		if err != nil {
			return nil, err
		}
		f := v.(fileText)
		lines := strings.Split(f.Text, "\n")
		start := min(max(q.Offset-1, 0), len(lines))
		count := q.Limit
		if count <= 0 || count > 1000 {
			count = 200
		}
		end := start
		bytes := 0
		for end < len(lines) && end < start+count {
			bytes += len(lines[end]) + 1
			if bytes > 110<<10 {
				break
			}
			end++
		}
		if end == start && start < len(lines) {
			return nil, errors.New("单行过长，请在编辑器中查看此文件")
		}
		return map[string]any{"text": strings.Join(lines[start:end], "\n"), "version": f.Version, "startLine": start + 1, "totalLines": len(lines)}, nil
	case "write_file":
		v, err := a.projects.files(p, "files.write", q.Path, q.Text, q.Version, "")
		if err != nil {
			return nil, err
		}
		return map[string]string{"version": v.(fileText).Version}, nil
	case "edit_file":
		v, err := a.projects.files(p, "files.read", q.Path, "", "", "")
		if err != nil {
			return nil, err
		}
		f := v.(fileText)
		if q.Old == "" || strings.Count(f.Text, q.Old) != 1 {
			return nil, errors.New("原文必须在文件中唯一匹配，请重新读取")
		}
		v, err = a.projects.files(p, "files.write", q.Path, strings.Replace(f.Text, q.Old, q.Replacement, 1), f.Version, "")
		if err != nil {
			return nil, err
		}
		return map[string]string{"version": v.(fileText).Version}, nil
	case "make_directory":
		return a.projects.files(p, "files.mkdir", q.Path, "", "", "")
	case "run_command":
		if strings.TrimSpace(q.Command) == "" || len(q.Command) > 16384 || strings.ContainsRune(q.Command, 0) {
			return nil, errors.New("命令无效")
		}
		if q.Permission != "auto" {
			item := q.proposal(q.Tool, q.Command, p.Path)
			if err := a.awaitApproval(ctx, item); err != nil {
				return nil, err
			}
			a.commandExecution(q.ID, "running")
			defer func() {
				state := "completed"
				if problem != nil {
					state = "failed"
				} else if output, ok := result.(map[string]any); ok && output["exitCode"] != 0 {
					state = "failed"
				}
				a.commandExecution(q.ID, state)
			}()
		}
		current, err := canonical(p.Path)
		if err != nil || pathKey(current) != pathKey(p.Path) {
			return nil, errors.New("项目目录已移动，请重新选择")
		}
		run, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		name, args := commandShell(q.Command)
		cmd := exec.CommandContext(run, name, args...)
		cmd.Dir = p.Path
		configureCommand(cmd)
		var output limitedOutput
		cmd.Stdout = &output
		cmd.Stderr = &output
		cmd.WaitDelay = 2 * time.Second
		err = cmd.Run()
		code := 0
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				return nil, err
			}
			code = exit.ExitCode()
		}
		if run.Err() != nil {
			return nil, run.Err()
		}
		return map[string]any{"output": output.String(), "exitCode": code}, nil
	}
	return nil, errors.New("未知项目工具")
}

type limitedOutput struct {
	mu        sync.Mutex
	data      []byte
	discarded bool
}

func (o *limitedOutput) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	limit := 128 << 10
	n := len(b)
	if n >= limit {
		o.data = append(o.data[:0], b[n-limit:]...)
		o.discarded = true
	} else {
		if len(o.data)+n > limit {
			o.data = o.data[len(o.data)+n-limit:]
			o.discarded = true
		}
		o.data = append(o.data, b...)
	}
	return n, nil
}
func (o *limitedOutput) String() string {
	s := strings.ToValidUTF8(string(o.data), "�")
	if o.discarded {
		return "…（已保留最后 128 KiB）\n" + s
	}
	return s
}
func commandShell(command string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "powershell.exe", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false); " + command}
	}
	return "/bin/sh", []string{"-c", command}
}
func pickDirectory(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `POSIX path of (choose folder with prompt "选择要授权给 iAgent 的项目目录")`)
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-Command", `[Console]::OutputEncoding=[Text.UTF8Encoding]::new($false); Add-Type -AssemblyName System.Windows.Forms; $d=New-Object Windows.Forms.FolderBrowserDialog; if($d.ShowDialog() -eq 'OK') { [Console]::Write($d.SelectedPath) } else { exit 1 }`)
	default:
		if _, err := exec.LookPath("zenity"); err == nil {
			cmd = exec.CommandContext(ctx, "zenity", "--file-selection", "--directory", "--title=iAgent 项目目录")
		} else {
			cmd = exec.CommandContext(ctx, "kdialog", "--getexistingdirectory")
		}
	}
	b, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("未选择目录。无桌面设备可使用 agent allow 授权已有目录")
	}
	return strings.TrimSpace(string(b)), nil
}
