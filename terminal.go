package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	terminalBuffer       = 256 << 10
	terminalProjectLimit = 4
	terminalLimit        = 24
	terminalGracePeriod  = 10 * time.Minute
	terminalInputTimeout = 2 * time.Second
)

var (
	errTerminalExited       = errors.New("终端已退出")
	errTerminalMissing      = errors.New("原终端已结束，可以新建终端")
	errTerminalProjectLimit = errors.New("当前项目终端过多，请关闭已有终端")
	errTerminalDeviceLimit  = errors.New("设备终端过多，请关闭已有终端")
)

type terminalDevice interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	SetWriteDeadline(time.Time) error
}

type terminalInput struct {
	id  string
	err error
}

type workTerminal struct {
	id, project, projectName, scriptName, projectPath string
	pty                                               terminalDevice
	cancel                                            context.CancelFunc
	done                                              chan struct{}

	mu     sync.Mutex
	buffer []byte
	start  int64
	code   int
	closed time.Time

	resizeMu sync.Mutex
	closing  bool
	inputMu  sync.Mutex
	inputs   []terminalInput

	// Ownership, retirement and the timer are guarded by agent.workMu.
	peers    map[*peer]struct{}
	retiring bool
	expiry   *time.Timer
}

func (t *workTerminal) stopExpiryLocked() {
	if t.expiry != nil {
		t.expiry.Stop()
		t.expiry = nil
	}
}

func (a *agent) forgetTerminalLocked(t *workTerminal) {
	if a.terminals[t.id] == t {
		delete(a.terminals, t.id)
	}
	t.retireLocked()
}

func (t *workTerminal) retireLocked() {
	t.retiring = true
	t.stopExpiryLocked()
	clear(t.peers)
}

func (a *agent) revokeProject(id string) error {
	a.workMu.Lock()
	if err := a.projects.revoke(id); err != nil {
		a.workMu.Unlock()
		return err
	}
	removed := a.retireTerminalsLocked(id)
	a.workMu.Unlock()
	a.reapTerminals(removed)
	return nil
}

func (a *agent) closeTerminals() {
	a.workMu.Lock()
	removed := a.retireTerminalsLocked("")
	a.workMu.Unlock()
	a.reapTerminals(removed)
}

func (a *agent) pauseProjectTerminals(id string) func() {
	a.workMu.Lock()
	if a.terminalPaused == nil {
		a.terminalPaused = make(map[string]bool)
	}
	a.terminalPaused[id] = true
	retired := a.retireTerminalsLocked(id)
	a.workMu.Unlock()
	a.reapTerminals(retired)
	return func() {
		a.workMu.Lock()
		delete(a.terminalPaused, id)
		a.workMu.Unlock()
	}
}

func (a *agent) retireTerminalsLocked(project string) []*workTerminal {
	var retired []*workTerminal
	for _, t := range a.terminals {
		if project == "" || t.project == project {
			t.retireLocked()
			retired = append(retired, t)
		}
	}
	return retired
}

func (a *agent) reapTerminals(retired []*workTerminal) {
	for _, t := range retired {
		t.stop()
	}
	for _, t := range retired {
		<-t.done
	}
	a.workMu.Lock()
	defer a.workMu.Unlock()
	for _, t := range retired {
		a.forgetTerminalLocked(t)
	}
}

func (a *agent) scheduleTerminalExpiryLocked(t *workTerminal) {
	if t.expiry != nil || t.retiring {
		return
	}
	grace := a.terminalGrace
	if grace <= 0 {
		grace = terminalGracePeriod
	}
	var timer *time.Timer
	timer = time.AfterFunc(grace, func() {
		a.workMu.Lock()
		if t.expiry != timer {
			a.workMu.Unlock()
			return
		}
		t.retireLocked()
		a.workMu.Unlock()
		a.reapTerminals([]*workTerminal{t})
	})
	t.expiry = timer
}

func (p *peer) detachTerminals() {
	a := p.a
	a.workMu.Lock()
	defer a.workMu.Unlock()
	for _, t := range a.terminals {
		if _, attached := t.peers[p]; attached {
			delete(t.peers, p)
			if len(t.peers) == 0 {
				a.scheduleTerminalExpiryLocked(t)
			}
		}
	}
}

func (t *workTerminal) output(offset int64) any {
	t.mu.Lock()
	defer t.mu.Unlock()
	if offset < t.start || offset > t.start+int64(len(t.buffer)) {
		offset = t.start
	}
	end := t.start + int64(len(t.buffer))
	return map[string]any{"from": offset, "next": end, "data": base64.StdEncoding.EncodeToString(t.buffer[offset-t.start:]), "exited": !t.closed.IsZero(), "code": t.code}
}

func (t *workTerminal) closedAt() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *workTerminal) append(b []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buffer = append(t.buffer, b...)
	if n := len(t.buffer) - terminalBuffer; n > 0 {
		t.start += int64(n)
		t.buffer = t.buffer[n:]
	}
}

func (t *workTerminal) markClosing() {
	t.resizeMu.Lock()
	t.closing = true
	t.resizeMu.Unlock()
}

func (t *workTerminal) stop() {
	t.markClosing()
	t.cancel()
}

func (a *agent) notifyTerminalLocked(t *workTerminal) {
	e := workEvent{Event: "terminal", Project: t.project, Terminal: t.id}
	for p := range t.peers {
		p.queueWorkEvent(e)
	}
}

func (a *agent) runTerminal(t *workTerminal, wait func() int) {
	defer close(t.done)
	changed := make(chan struct{}, 1)
	stopNotifications := make(chan struct{})
	notificationsDone := make(chan struct{})
	go func() {
		defer close(notificationsDone)
		for {
			select {
			case <-stopNotifications:
				return
			case <-changed:
				timer := time.NewTimer(5 * time.Millisecond)
				select {
				case <-stopNotifications:
					timer.Stop()
					return
				case <-timer.C:
					a.workMu.Lock()
					a.notifyTerminalLocked(t)
					a.workMu.Unlock()
				}
			}
		}
	}()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		b := make([]byte, 8192)
		for {
			n, err := t.pty.Read(b)
			if n > 0 {
				t.append(b[:n])
				select {
				case changed <- struct{}{}:
				default:
				}
			}
			if err != nil {
				return
			}
		}
	}()
	code := wait()
	t.markClosing()
	// A descendant can keep the output open after the shell has exited.
	timer := time.NewTimer(150 * time.Millisecond)
	select {
	case <-drained:
	case <-timer.C:
	}
	timer.Stop()
	_ = t.pty.Close()
	<-drained
	close(stopNotifications)
	<-notificationsDone
	t.mu.Lock()
	t.closed, t.code = time.Now(), code
	t.mu.Unlock()
	t.cancel()
	a.workMu.Lock()
	a.scheduleTerminalExpiryLocked(t)
	a.notifyTerminalLocked(t)
	a.workMu.Unlock()
}
func isNonInteractiveShell(path string) bool {
	base := strings.TrimSpace(filepath.Base(strings.TrimSpace(path)))
	switch base {
	case "", ".", "sh", "dash", "ash", "nologin", "false", "true":
		return true
	default:
		return false
	}
}

func canExecuteFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func resolveTerminalShell(goos, envShell string, canExec func(string) bool, lookPath func(string) (string, error)) string {
	envShell = strings.TrimSpace(envShell)
	if !isNonInteractiveShell(envShell) && canExec(envShell) {
		return envShell
	}
	candidates := []string{"bash", "/bin/bash", "/usr/bin/bash", "zsh", "/bin/zsh", "/usr/bin/zsh", "/usr/local/bin/bash", "/usr/local/bin/zsh"}
	if goos == "darwin" {
		candidates = []string{"/bin/zsh", "/opt/homebrew/bin/zsh", "/usr/local/bin/zsh", "/bin/bash", "zsh", "bash"}
	}
	for _, candidate := range candidates {
		if filepath.IsAbs(candidate) {
			if canExec(candidate) {
				return candidate
			}
			continue
		}
		if found, err := lookPath(candidate); err == nil && canExec(found) {
			return found
		}
	}
	if envShell != "" && !strings.EqualFold(filepath.Base(envShell), "nologin") && !strings.EqualFold(filepath.Base(envShell), "false") && canExec(envShell) {
		return envShell
	}
	return "/bin/sh"
}

func mergeTerminalEnv(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		if k, _, ok := strings.Cut(entry, "="); ok {
			keys[k] = struct{}{}
		}
	}
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		if k, _, ok := strings.Cut(entry, "="); ok {
			if _, replaced := keys[k]; replaced {
				continue
			}
		}
		env = append(env, entry)
	}
	return append(env, overrides...)
}

func (a *agent) terminalEvictionLocked(project string) (*workTerminal, error) {
	local := 0
	for _, t := range a.terminals {
		if t.project == project {
			local++
		}
	}
	localFull := local >= terminalProjectLimit
	if !localFull && len(a.terminals) < terminalLimit {
		return nil, nil
	}
	var oldest *workTerminal
	var oldestTime time.Time
	for _, t := range a.terminals {
		if t.retiring || (localFull && t.project != project) {
			continue
		}
		if closed := t.closedAt(); !closed.IsZero() && (oldest == nil || closed.Before(oldestTime)) {
			oldest, oldestTime = t, closed
		}
	}
	if oldest != nil {
		return oldest, nil
	}
	if localFull {
		return nil, errTerminalProjectLimit
	}
	return nil, errTerminalDeviceLimit
}

func terminalSize(q rpc) (cols, rows int) {
	return max(20, min(q.Cols, 500)), max(5, min(q.Rows, 200))
}

func (a *agent) openTerminalLocked(q rpc, pr project) (*workTerminal, error) {
	dir, err := canonical(pr.Path)
	if err != nil || pathKey(dir) != pathKey(pr.Path) {
		return nil, errors.New("项目目录已移动")
	}
	evicted, err := a.terminalEvictionLocked(pr.ID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(a.ctx)
	cols, rows := terminalSize(q)
	command, err := terminalCommand(pr, q)
	if err != nil {
		cancel()
		return nil, err
	}
	pt, wait, err := startTerminalPTY(ctx, dir, cols, rows, command)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("无法打开终端: %w", err)
	}
	if evicted != nil {
		a.forgetTerminalLocked(evicted)
	}
	t := &workTerminal{id: q.Terminal, project: pr.ID, projectName: pr.Name, scriptName: q.ScriptName, projectPath: dir,
		pty: pt, cancel: cancel, done: make(chan struct{}), peers: make(map[*peer]struct{})}
	if a.terminals == nil {
		a.terminals = make(map[string]*workTerminal)
	}
	a.terminals[t.id] = t
	go a.runTerminal(t, wait)
	return t, nil
}

func (p *peer) attachTerminal(q rpc, pr project) (*workTerminal, error) {
	a := p.a
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if err := a.ctx.Err(); err != nil {
		return nil, err
	}
	if a.terminalPaused[pr.ID] {
		return nil, errors.New("工作树正在移除，请稍后重试")
	}
	// Desktop authorizes the supplied project and root on each bridge request.
	if p.descriptor.DeviceKind != desktopKind {
		current, err := a.projects.project(pr.ID)
		if err != nil {
			return nil, err
		}
		pr = current
	}
	t := a.terminals[q.Terminal]
	if t != nil {
		if err := p.checkTerminalProject(t, pr); err != nil {
			return nil, err
		}
		if t.retiring {
			return nil, errors.New("终端正在回收，请重新连接或新建终端")
		}
	}
	if t == nil {
		if q.Op == "terminal.attach" {
			return nil, errTerminalMissing
		}
		opened, err := a.openTerminalLocked(q, pr)
		if err != nil {
			return nil, err
		}
		t = opened
	}
	if t.peers == nil {
		t.peers = make(map[*peer]struct{})
	}
	t.peers[p] = struct{}{}
	if t.closedAt().IsZero() {
		t.stopExpiryLocked()
	}
	return t, nil
}

func (t *workTerminal) resize(cols, rows int) error {
	t.resizeMu.Lock()
	defer t.resizeMu.Unlock()
	if t.closing {
		return errTerminalExited
	}
	if err := t.pty.Resize(cols, rows); err != nil {
		return fmt.Errorf("无法调整终端大小: %w", err)
	}
	return nil
}

func (t *workTerminal) isClosing() bool {
	t.resizeMu.Lock()
	defer t.resizeMu.Unlock()
	return t.closing
}

func (t *workTerminal) input(turn, text string) error {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	for _, input := range t.inputs {
		if input.id == turn {
			return input.err
		}
	}
	if t.isClosing() {
		return errTerminalExited
	}
	if err := t.pty.SetWriteDeadline(time.Now().Add(terminalInputTimeout)); err != nil {
		if t.isClosing() {
			return errTerminalExited
		}
		return fmt.Errorf("无法发送终端输入: %w", err)
	}
	n, err := t.pty.Write([]byte(text))
	if n != len(text) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		switch {
		case n > 0 && n < len(text):
			err = fmt.Errorf("终端输入只发送了一部分: %w", err)
		case t.isClosing():
			err = errTerminalExited
		default:
			err = fmt.Errorf("无法发送终端输入: %w", err)
		}
	}
	// A retry can repeat a write that sent nothing. Once bytes reached the
	// shell, return the original result so a retry cannot send them twice.
	if n > 0 || err == nil {
		t.inputs = append(t.inputs, terminalInput{id: turn, err: err})
		if len(t.inputs) > 256 {
			t.inputs[0] = terminalInput{}
			t.inputs = t.inputs[1:]
		}
	}
	return err
}

func terminalCommand(pr project, q rpc) (string, error) {
	if len(q.Command) > 32<<10 || strings.ContainsRune(q.Command, 0) || len(q.ScriptName) > 256 ||
		(q.Command != "" && strings.TrimSpace(q.Command) == "") {
		return "", errors.New("终端命令无效")
	}
	if q.Command != "" || q.ScriptName == "" {
		return q.Command, nil
	}
	list, err := projectScriptsRPC(pr)
	if err != nil {
		return "", err
	}
	var match string
	for _, script := range list.Scripts {
		if script.ID == q.ScriptName {
			return script.Command, nil
		}
		if script.Name == q.ScriptName {
			if match != "" {
				return "", errors.New("项目脚本名称不唯一，请使用脚本标识")
			}
			match = script.Command
		}
	}
	if match == "" {
		return "", errors.New("找不到项目脚本")
	}
	return match, nil
}

type terminalSummary struct {
	ID            string `json:"id"`
	Project       string `json:"project"`
	ProjectName   string `json:"projectName"`
	ScriptName    string `json:"scriptName,omitempty"`
	Running       bool   `json:"running"`
	Exited        bool   `json:"exited"`
	Code          int    `json:"code"`
	AttachedPeers int    `json:"attachedPeers"`
}

func (a *agent) listTerminals() []terminalSummary {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	list := make([]terminalSummary, 0, len(a.terminals))
	for _, terminal := range a.terminals {
		terminal.mu.Lock()
		exited, code := !terminal.closed.IsZero(), terminal.code
		terminal.mu.Unlock()
		list = append(list, terminalSummary{
			ID: terminal.id, Project: terminal.project, ProjectName: terminal.projectName, ScriptName: terminal.scriptName,
			Running: !exited, Exited: exited, Code: code, AttachedPeers: len(terminal.peers),
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

func (p *peer) closeTerminal(q rpc) error {
	return p.closeTerminalByID(q.Terminal, project{ID: q.Project})
}

func (p *peer) checkTerminalProject(terminal *workTerminal, pr project) error {
	if terminal.project != pr.ID {
		return errors.New("终端属于另一个项目")
	}
	if p.descriptor.DeviceKind == desktopKind && pr.Path != "" && pathKey(terminal.projectPath) != pathKey(pr.Path) {
		return newBridgeError("FORBIDDEN", "The terminal belongs to another workspace root")
	}
	return nil
}

func (p *peer) closeTerminalByID(id string, pr project) error {
	if len(id) != 36 {
		return errors.New("终端标识无效")
	}
	a := p.a
	a.workMu.Lock()
	terminal := a.terminals[id]
	if terminal == nil {
		a.workMu.Unlock()
		return nil // A retry after a successful close is harmless.
	}
	if pr.ID != "" {
		if err := p.checkTerminalProject(terminal, pr); err != nil {
			a.workMu.Unlock()
			return err
		}
	}
	terminal.retireLocked()
	a.workMu.Unlock()
	a.reapTerminals([]*workTerminal{terminal})
	return nil
}

func (p *peer) terminalRPC(q rpc, pr project) (any, error) {
	if len(q.Terminal) != 36 {
		return nil, errors.New("终端标识无效")
	}
	if q.Op == "terminal.open" || q.Op == "terminal.attach" {
		t, err := p.attachTerminal(q, pr)
		if err != nil {
			return nil, err
		}
		return t.output(q.Offset), nil
	}
	a := p.a
	a.workMu.Lock()
	t := a.terminals[q.Terminal]
	attached := false
	if t != nil {
		_, attached = t.peers[p]
	}
	a.workMu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if !attached {
		if q.Op == "terminal.close" {
			return nil, p.closeTerminalByID(q.Terminal, pr)
		}
		return nil, errors.New("请先连接终端")
	}
	if err := p.checkTerminalProject(t, pr); err != nil {
		return nil, err
	}
	switch q.Op {
	case "terminal.read":
		return t.output(q.Offset), nil
	case "terminal.close":
		t.stop()
		select {
		case <-t.done:
			return nil, nil
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		}
	case "terminal.resize":
		return nil, t.resize(terminalSize(q))
	case "terminal.input":
		if len(q.Turn) != 36 || len(q.Text) > 32<<10 || strings.ContainsRune(q.Text, 0) {
			return nil, errors.New("终端输入无效")
		}
		return nil, t.input(q.Turn, q.Text)
	}
	return nil, errors.New("未知终端操作")
}
