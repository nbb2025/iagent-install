package main

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func terminalForTest(t *testing.T, pr project) (*workTerminal, context.Context, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	terminal := &workTerminal{id: randomID(27), project: pr.ID, cancel: cancel, done: make(chan struct{})}
	go func() {
		<-ctx.Done()
		close(terminal.done)
	}()
	t.Cleanup(func() {
		terminal.stop()
		<-terminal.done
	})
	return terminal, ctx, terminal.done
}

func terminalTestPeer(t *testing.T, a *agent) *peer {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	p := &peer{a: a, port: standalonePeerPort(), ctx: ctx, cancel: cancel, id: randomID(16), active: "relay", user: 1, validated: time.Now(), events: make(chan workEvent, 64)}
	a.mu.Lock()
	if a.peers == nil {
		a.peers = make(map[string]*peer)
	}
	a.peers[p.id] = p
	a.mu.Unlock()
	t.Cleanup(p.close)
	return p
}

func terminalTestCall(p *peer, pr project, q rpc) (any, error) {
	q.Project = pr.ID
	return p.call(q, "relay")
}

func waitTerminalText(t *testing.T, p *peer, pr project, id, want string) {
	t.Helper()
	var output strings.Builder
	var offset int64
	waitDevice(t, func() bool {
		v := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: id, Offset: offset})
		data, err := base64.StdEncoding.DecodeString(v["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(data)
		offset = v["next"].(int64)
		return strings.Contains(output.String(), want)
	})
}

func TestDetachedTerminalExpiresAfterLastPeer(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	terminal, stopped, closed := terminalForTest(t, pr)
	background, _, _ := terminalForTest(t, pr)
	a := p.a
	a.terminals = map[string]*workTerminal{terminal.id: terminal, background.id: background}
	a.terminalGrace = time.Minute
	t.Cleanup(a.closeTerminals)
	attach := rpc{Op: "terminal.attach", Terminal: terminal.id}
	first, second := terminalTestPeer(t, a), terminalTestPeer(t, a)
	workspaceCall[map[string]any](t, first, pr, attach)
	workspaceCall[map[string]any](t, first, pr, rpc{Op: "terminal.attach", Terminal: background.id})
	workspaceCall[map[string]any](t, second, pr, attach)
	first.close()
	a.workMu.Lock()
	remaining, expiry := len(terminal.peers), terminal.expiry
	backgroundExpiry := background.expiry
	a.workMu.Unlock()
	if remaining != 1 || expiry != nil {
		t.Fatal("detach scheduled a reap while another peer was attached")
	}
	if backgroundExpiry == nil {
		t.Fatal("disconnect did not schedule a reap for the background tab")
	}
	second.close()
	a.workMu.Lock()
	expiry = terminal.expiry
	a.workMu.Unlock()
	if expiry == nil {
		t.Fatal("last detach did not schedule a reap")
	}
	reconnected := terminalTestPeer(t, a)
	workspaceCall[map[string]any](t, reconnected, pr, attach)
	workspaceCall[map[string]any](t, reconnected, pr, rpc{Op: "terminal.attach", Terminal: background.id})
	const grace = 40 * time.Millisecond
	a.workMu.Lock()
	expiry = terminal.expiry
	backgroundExpiry = background.expiry
	a.terminalGrace = grace
	a.workMu.Unlock()
	if expiry != nil || backgroundExpiry != nil {
		t.Fatal("reattach did not cancel the pending reap")
	}
	start := time.Now()
	reconnected.close()
	select {
	case <-closed:
		if time.Since(start) < grace {
			t.Fatal("orphaned terminal was reaped before its grace period")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("detached terminal outlived its grace period")
	}
	waitDevice(t, func() bool {
		a.workMu.Lock()
		defer a.workMu.Unlock()
		return len(a.terminals) == 0
	})
	if stopped.Err() == nil {
		t.Fatal("expired terminal retained its shell")
	}
}

type terminalWriteFixture struct {
	terminalDevice
	write func([]byte) (int, error)
}

func (pt terminalWriteFixture) SetWriteDeadline(time.Time) error { return nil }
func (pt terminalWriteFixture) Write(data []byte) (int, error)   { return pt.write(data) }

func TestTerminalInputRetriesAndValidation(t *testing.T) {
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	other, err := w.selectPath(w.defaultPath, "other", false)
	if err != nil {
		t.Fatal(err)
	}
	term, _, _ := terminalForTest(t, pr)
	p.a.terminals = map[string]*workTerminal{term.id: term}
	t.Cleanup(p.a.closeTerminals)
	var retries, partial, duplicates atomic.Int32
	failure := errors.New("write interrupted")
	term.pty = terminalWriteFixture{write: func(data []byte) (int, error) {
		switch string(data) {
		case "retry":
			if retries.Add(1) == 1 {
				return 0, failure
			}
		case "partial":
			partial.Add(1)
			return 2, failure
		case "duplicate":
			duplicates.Add(1)
		}
		return len(data), nil
	}}
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.open", Terminal: "bad"}, "终端标识无效")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.attach", Terminal: randomID(27)}, "原终端已结束")
	rejectWorkspaceCall(t, p, other, rpc{Op: "terminal.open", Terminal: term.id}, "终端属于另一个项目")
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.attach", Terminal: term.id})
	rejectWorkspaceCall(t, p, other, rpc{Op: "terminal.read", Terminal: term.id}, "终端属于另一个项目")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.input", Terminal: term.id, Turn: "bad", Text: "test"}, "终端输入无效")
	for _, text := range []string{"a\x00b", strings.Repeat("a", (32<<10)+1)} {
		rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.input", Terminal: term.id, Turn: randomID(27), Text: text}, "终端输入无效")
	}
	q := rpc{Op: "terminal.input", Terminal: term.id, Turn: randomID(27), Text: "retry"}
	rejectWorkspaceCall(t, p, pr, q, "无法发送终端输入")
	if _, err := terminalTestCall(p, pr, q); err != nil || retries.Load() != 2 {
		t.Fatalf("zero-byte failure suppressed a retry: attempts=%d err=%v", retries.Load(), err)
	}
	q.Turn, q.Text = randomID(27), "partial"
	for range 2 {
		rejectWorkspaceCall(t, p, pr, q, "终端输入只发送了一部分")
	}
	if partial.Load() != 1 {
		t.Fatal("retry duplicated input that was partially delivered")
	}
	q.Turn, q.Text = randomID(27), "duplicate"
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			<-start
			if _, err := terminalTestCall(p, pr, q); err != nil {
				t.Errorf("retry failed: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if duplicates.Load() != 1 {
		t.Fatalf("concurrent retries wrote the same input %d times", duplicates.Load())
	}
}

func TestTerminalOpenFailureLeavesNoSlot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("failed POSIX shell startup fixture")
	}
	shell := filepath.Join(t.TempDir(), "test-shell")
	if err := os.WriteFile(shell, []byte("#!/no-such-agent-test-interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.open", Terminal: randomID(27)}, "无法启动终端 Shell")
	if len(p.a.terminals) != 0 {
		t.Fatal("failed shell startup retained a terminal slot")
	}
}

func TestProjectTerminalPauseRejectsOpensUntilRemovalFinishes(t *testing.T) {
	w, pr := projectForTest(t)
	other, err := w.selectPath(w.defaultPath, "unrelated", false)
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	first, _, _ := terminalForTest(t, pr)
	second, _, _ := terminalForTest(t, other)
	a.terminals = map[string]*workTerminal{first.id: first, second.id: second}
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.attach", Terminal: first.id})
	workspaceCall[map[string]any](t, p, other, rpc{Op: "terminal.attach", Terminal: second.id})
	resume := a.pauseProjectTerminals(pr.ID)
	select {
	case <-first.done:
	default:
		t.Fatal("pause did not wait for the old PTY to close")
	}
	q := rpc{Op: "terminal.open", Terminal: randomID(27)}
	rejectWorkspaceCall(t, p, pr, q, "工作树正在移除")
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.attach", Terminal: first.id}, "工作树正在移除")
	if v := workspaceCall[map[string]any](t, p, other, rpc{Op: "terminal.read", Terminal: second.id}); v["exited"] != false {
		t.Fatal("pausing a project affected an unrelated terminal")
	}
	resume()
	workspaceCall[map[string]any](t, p, pr, q)
}

func TestMultiTabTerminalsInSameProject(t *testing.T) {
	w, pr := projectForTest(t)
	const grace = 60 * time.Millisecond
	a := &agent{ctx: t.Context(), projects: w, terminalGrace: grace}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	observer := terminalTestPeer(t, a)
	first, second := randomID(27), randomID(27)
	for _, id := range []string{first, second} {
		workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
	}
	for range 5 {
		for _, id := range []string{first, second} {
			workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.attach", Terminal: id})
		}
	}
	time.Sleep(2 * grace)
	a.workMu.Lock()
	for _, id := range []string{first, second} {
		term := a.terminals[id]
		if term == nil || len(term.peers) != 1 || term.expiry != nil {
			a.workMu.Unlock()
			t.Fatalf("tab %s lost its live attachment after switching tabs", id)
		}
	}
	a.terminalGrace = time.Minute
	a.workMu.Unlock()

	// Input, resize and output notifications still work for the background tab.
	command := "printf '%s%s\\n' 'background-' 'terminal-ok'\r"
	if runtime.GOOS == "windows" {
		command = "[Console]::WriteLine('background-' + 'terminal-ok')\r"
	}
	for _, q := range []rpc{
		{Op: "terminal.resize", Terminal: first, Cols: 95, Rows: 36},
		{Op: "terminal.input", Terminal: first, Turn: randomID(27), Text: command},
	} {
		if _, err := terminalTestCall(p, pr, q); err != nil {
			t.Fatal(q.Op, err)
		}
	}
	waitTerminalText(t, p, pr, first, "background-terminal-ok")
	waitDevice(t, func() bool {
		for {
			select {
			case event := <-p.events:
				if event.Event == "terminal" && event.Terminal == first && event.Project == pr.ID {
					return true
				}
			default:
				return false
			}
		}
	})
	select {
	case event := <-observer.events:
		t.Fatalf("unattached peer saw a terminal notification: %+v", event)
	default:
	}
	rejectWorkspaceCall(t, observer, pr, rpc{Op: "terminal.read", Terminal: first}, "请先连接终端")
	if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.close", Terminal: first}); err != nil {
		t.Fatal(err)
	}
	if v := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: first}); v["exited"] != true {
		t.Fatalf("explicit close lost the final read: %+v", v)
	}
	if v := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: second}); v["exited"] != false {
		t.Fatalf("explicit close stopped the other tab: %+v", v)
	}
}

func TestTerminalProjectQuotaWithConcurrentOpens(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	peers := []*peer{terminalTestPeer(t, a), terminalTestPeer(t, a)}
	type result struct {
		peer *peer
		id   string
		err  error
	}
	const attempts = terminalProjectLimit + 4
	start := make(chan struct{})
	results := make(chan result, attempts)
	for i := range attempts {
		go func() {
			p, id := peers[i%len(peers)], randomID(27)
			<-start
			_, err := terminalTestCall(p, pr, rpc{Op: "terminal.open", Terminal: id})
			results <- result{p, id, err}
		}()
	}
	close(start)
	var opened []result
	for range attempts {
		r := <-results
		if r.err == nil {
			opened = append(opened, r)
		} else if !strings.Contains(r.err.Error(), "当前项目终端过多") {
			t.Errorf("unexpected open error: %v", r.err)
		}
	}
	if len(opened) != terminalProjectLimit {
		t.Fatalf("opened %d terminals, want %d", len(opened), terminalProjectLimit)
	}
	old := opened[0]
	workspaceCall[map[string]any](t, peers[1], pr, rpc{Op: "terminal.attach", Terminal: old.id})
	if _, err := terminalTestCall(old.peer, pr, rpc{Op: "terminal.close", Terminal: old.id}); err != nil {
		t.Fatal(err)
	}
	replacement := randomID(27)
	workspaceCall[map[string]any](t, peers[1], pr, rpc{Op: "terminal.open", Terminal: replacement})
	rejectWorkspaceCall(t, old.peer, pr, rpc{Op: "terminal.attach", Terminal: old.id}, "原终端已结束")
	for _, remaining := range opened[1:] {
		if v := workspaceCall[map[string]any](t, remaining.peer, pr, rpc{Op: "terminal.read", Terminal: remaining.id}); v["exited"] != false {
			t.Fatalf("quota reclamation stopped an active terminal: %v", v)
		}
	}
}

func TestConcurrentTerminalResizeInputAndClose(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	first, second := randomID(27), randomID(27)
	for _, id := range []string{first, second} {
		workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
	}
	other := terminalTestPeer(t, a)
	workspaceCall[map[string]any](t, other, pr, rpc{Op: "terminal.attach", Terminal: first})
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			<-start
			for j := range 12 {
				q := rpc{Op: "terminal.resize", Terminal: first, Cols: 70 + j, Rows: 24 + i}
				if i%2 == 0 {
					q = rpc{Op: "terminal.input", Terminal: first, Turn: randomID(27), Text: " "}
				}
				if _, err := terminalTestCall(p, pr, q); err != nil && !errors.Is(err, errTerminalExited) {
					t.Errorf("%s during close: %v", q.Op, err)
					return
				}
				if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.attach", Terminal: second}); err != nil {
					t.Errorf("attach the other tab during close: %v", err)
					return
				}
			}
		})
	}
	for _, p := range []*peer{p, other} {
		wg.Go(func() {
			<-start
			if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.close", Terminal: first}); err != nil {
				t.Errorf("concurrent terminal.close: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	for _, p := range []*peer{p, other} {
		if v := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: first}); v["exited"] != true {
			t.Fatalf("closed PTY is still running: %+v", v)
		}
	}
	if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.resize", Terminal: second, Cols: 100, Rows: 30}); err != nil {
		t.Fatalf("closing the first PTY affected the second: %v", err)
	}
}

func TestTerminalCloseInterruptsBlockedInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("raw PTY input fixture uses stty")
	}
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	id := randomID(27)
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
	setup := rpc{Op: "terminal.input", Terminal: id, Turn: randomID(27), Text: "stty raw -echo; printf '%s%s\\n' 'raw-' 'ready'; exec sleep 20\r"}
	if _, err := terminalTestCall(p, pr, setup); err != nil {
		t.Fatal(err)
	}
	waitTerminalText(t, p, pr, id, "raw-ready")
	writing := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		close(writing)
		for range 8 {
			q := rpc{Op: "terminal.input", Terminal: id, Turn: randomID(27), Text: strings.Repeat("x", 32<<10)}
			if _, err := terminalTestCall(p, pr, q); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	<-writing
	select {
	case err := <-written:
		t.Fatalf("input did not block on a shell that is not reading: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	closed := make(chan error, 1)
	go func() {
		_, err := terminalTestCall(p, pr, rpc{Op: "terminal.close", Terminal: id})
		closed <- err
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(terminalInputTimeout):
		t.Fatal("terminal.close blocked behind terminal.input")
	}
	select {
	case err := <-written:
		if err == nil {
			t.Fatal("blocked input succeeded after the PTY closed")
		}
	case <-time.After(terminalInputTimeout):
		t.Fatal("closing the PTY did not unblock input")
	}
}

func TestTerminalRetainsFinalOutputAndExitCode(t *testing.T) {
	t.Setenv("ZDOTDIR", t.TempDir())
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	id := randomID(27)
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
	command := "printf '%s%s\\n' 'final-' 'output'; exit 7\r"
	if runtime.GOOS == "windows" {
		command = "[Console]::WriteLine('final-' + 'output'); exit 7\r"
	}
	if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.input", Terminal: id, Turn: randomID(27), Text: command}); err != nil {
		t.Fatal(err)
	}
	a.workMu.Lock()
	term := a.terminals[id]
	a.workMu.Unlock()
	select {
	case <-term.done:
	case <-time.After(6 * time.Second):
		t.Fatal("shell exit did not release its PTY")
	}
	reconnected := terminalTestPeer(t, a)
	response := workspaceCall[map[string]any](t, reconnected, pr, rpc{Op: "terminal.attach", Terminal: id})
	output, err := base64.StdEncoding.DecodeString(response["data"].(string))
	if err != nil || !strings.Contains(string(output), "final-output") || response["exited"] != true || response["code"] != 7 {
		t.Fatalf("missing final output or exit status: exit=%v code=%v output=%q err=%v", response["exited"], response["code"], output, err)
	}
	rejectWorkspaceCall(t, reconnected, pr, rpc{Op: "terminal.resize", Terminal: id}, "终端已退出")
	a.workMu.Lock()
	expiryScheduled := term.expiry != nil
	a.workMu.Unlock()
	if !expiryScheduled {
		t.Fatal("reattaching an exited terminal cancelled its cleanup")
	}
}

func TestResolveTerminalShellPrefersInteractiveShells(t *testing.T) {
	execSet := func(allowed ...string) func(string) bool {
		m := make(map[string]bool, len(allowed))
		for _, item := range allowed {
			m[item] = true
		}
		return func(path string) bool { return m[path] }
	}
	noLook := func(string) (string, error) { return "", context.Canceled }

	if got := resolveTerminalShell("linux", "", execSet("/bin/bash", "/bin/sh"), noLook); got != "/bin/bash" {
		t.Fatalf("linux empty SHELL = %q, want /bin/bash", got)
	}
	if got := resolveTerminalShell("linux", "/bin/sh", execSet("/usr/bin/bash", "/bin/sh"), noLook); got != "/usr/bin/bash" {
		t.Fatalf("linux /bin/sh SHELL = %q, want /usr/bin/bash", got)
	}
	if got := resolveTerminalShell("linux", "/usr/sbin/nologin", execSet("/usr/bin/zsh", "/bin/sh"), noLook); got != "/usr/bin/zsh" {
		t.Fatalf("linux nologin SHELL = %q, want /usr/bin/zsh", got)
	}
	if got := resolveTerminalShell("darwin", "", execSet("/bin/zsh", "/bin/bash", "/bin/sh"), noLook); got != "/bin/zsh" {
		t.Fatalf("darwin empty SHELL = %q, want /bin/zsh", got)
	}
	if got := resolveTerminalShell("linux", "/usr/bin/fish", execSet("/usr/bin/fish", "/bin/bash"), noLook); got != "/usr/bin/fish" {
		t.Fatalf("explicit interactive SHELL = %q, want /usr/bin/fish", got)
	}
	env := mergeTerminalEnv([]string{"PATH=/usr/bin", "SHELL=/bin/sh", "TERM=vt100"}, "TERM=xterm-256color", "SHELL=/bin/bash")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "SHELL=/bin/sh") || !strings.Contains(joined, "SHELL=/bin/bash") || !strings.Contains(joined, "TERM=xterm-256color") {
		t.Fatalf("unexpected merged env: %v", env)
	}
}

func TestTerminalSupportsArrowKeyHistoryWithoutEnvShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell selection test")
	}
	t.Setenv("SHELL", "")
	t.Setenv("ZDOTDIR", t.TempDir())
	w, pr := projectForTest(t)
	p := workspacePeer(t, w)
	id := randomID(27)
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Cols: 80, Rows: 24})
	t.Cleanup(func() {
		_, _ = p.terminalRPC(rpc{Op: "terminal.close", Terminal: id}, pr)
	})
	send := func(text string) {
		if _, err := p.call(rpc{Project: pr.ID, Op: "terminal.input", Terminal: id, Turn: randomID(27), Text: text}, p.active); err != nil {
			t.Fatalf("terminal.input: %v", err)
		}
	}
	// The PTY echoes typed input, so wait for output only the command can emit.
	send("printf '%s%s\\n' 'ARROW_' 'HISTORY_OK'\r")
	var out strings.Builder
	var next int64
	deadline := time.Now().Add(4 * time.Second)
	recalled := false
	for time.Now().Before(deadline) {
		resp := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: id, Offset: next})
		if b64, _ := resp["data"].(string); b64 != "" {
			raw, _ := base64.StdEncoding.DecodeString(b64)
			out.Write(raw)
		}
		if v, ok := resp["next"].(int64); ok {
			next = v
		}
		if !recalled && strings.Contains(out.String(), "ARROW_HISTORY_OK") {
			recalled = true
			out.Reset()
			send("\x1b[A\r")
		} else if recalled && strings.Contains(out.String(), "ARROW_HISTORY_OK") {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("interactive arrow history recall failed; captured=%q", out.String())
}

func TestTerminalScriptStartsInProjectAndCanBeReleasedByID(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p, observer := terminalTestPeer(t, a), terminalTestPeer(t, a)
	t.Setenv("IAGENT_TEST_SCRIPT_ENV", "terminal fixture")
	if err := os.WriteFile(filepath.Join(pr.Path, "fixture.txt"), []byte("project-file"), 0600); err != nil {
		t.Fatal(err)
	}
	command := "printf '%s:' \"$IAGENT_TEST_SCRIPT_ENV\"; cat fixture.txt; exit 7"
	wait := "printf 'waiting-for-interrupt\\n'; sleep 20"
	if runtime.GOOS == "windows" {
		command = `[Console]::Write($env:IAGENT_TEST_SCRIPT_ENV + ':' + (Get-Content -Raw fixture.txt)); exit 7`
		wait = `[Console]::WriteLine('waiting-for-interrupt'); Start-Sleep -Seconds 20`
	}
	id, live := randomID(27), randomID(27)
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, Command: command, ScriptName: "verify"})
	waitTerminalText(t, p, pr, id, "terminal fixture:project-file")
	waitDevice(t, func() bool {
		return workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: id})["exited"] == true
	})
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: live, Command: wait})
	waitTerminalText(t, p, pr, live, "waiting-for-interrupt")
	p.detachTerminals()
	value, err := observer.call(rpc{Op: "terminal.list"}, "relay")
	if err != nil {
		t.Fatal(err)
	}
	list := value.([]terminalSummary)
	if len(list) != 2 {
		t.Fatalf("list = %+v", list)
	}
	for _, term := range list {
		if term.Project != pr.ID || term.ProjectName != pr.Name || term.AttachedPeers != 0 {
			t.Fatalf("unexpected terminal summary %+v", term)
		}
		if (term.ID == id && (!term.Exited || term.Running || term.Code != 7 || term.ScriptName != "verify")) ||
			(term.ID == live && (!term.Running || term.Exited)) {
			t.Fatalf("wrong terminal state %+v", term)
		}
	}
	for _, id := range []string{id, live} {
		for range 2 {
			if _, err := observer.call(rpc{Op: "terminal.close", Terminal: id}, "relay"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if value, err = observer.call(rpc{Op: "terminal.list"}, "relay"); err != nil || len(value.([]terminalSummary)) != 0 {
		t.Fatalf("list after force close = %+v, %v", value, err)
	}
	rejectWorkspaceCall(t, p, pr, rpc{Op: "terminal.attach", Terminal: live}, errTerminalMissing.Error())
}

func TestProjectScriptTerminalCtrlC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix PTY signal exit codes")
	}
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	t.Cleanup(a.closeTerminals)
	p := terminalTestPeer(t, a)
	id := randomID(27)
	if err := os.WriteFile(filepath.Join(pr.Path, "Makefile"), []byte("interrupt:\n\t@printf 'signal-ready\\n'; sleep 25\n"), 0600); err != nil {
		t.Fatal(err)
	}
	workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.open", Terminal: id, ScriptName: "interrupt"})
	waitTerminalText(t, p, pr, id, "signal-ready")
	if _, err := terminalTestCall(p, pr, rpc{Op: "terminal.input", Terminal: id, Turn: randomID(27), Text: "\x03"}); err != nil {
		t.Fatal(err)
	}
	waitDevice(t, func() bool {
		result := workspaceCall[map[string]any](t, p, pr, rpc{Op: "terminal.read", Terminal: id})
		return result["exited"] == true && result["code"].(int) != 0
	})
}
