package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func projectForTest(t *testing.T) (*workspaces, project) {
	t.Helper()
	base := t.TempDir()
	data := filepath.Join(base, "private")
	w, err := newWorkspaces(t.Context(), data, filepath.Join(base, "projects"), func(workEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := w.selectPath(w.defaultPath, "demo", false)
	if err != nil {
		t.Fatal(err)
	}
	return w, pr
}

func TestWorkspaceWritesAndBoundary(t *testing.T) {
	w, pr := projectForTest(t)
	write := func(path, text, version string) (any, error) {
		return w.files(pr, "files.write", path, text, version, "")
	}
	v, err := write("hello.txt", "old", "new")
	if err != nil {
		t.Fatal(err)
	}
	version := v.(fileText).Version
	result, err := w.files(pr, "files.read", "hello.txt", "", version, "")
	if err != nil {
		t.Fatal(err)
	}
	unchanged := result.(map[string]any)
	if unchanged["unchanged"] != true || unchanged["version"] != version || len(unchanged) != 2 {
		t.Fatalf("unchanged file should only return its version: %#v", unchanged)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, text := range []string{"from-a", "from-b"} {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := write("hello.txt", text, version); results <- err }()
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("saved %d conflicting drafts", success)
	}
	result, err = w.files(pr, "files.read", "hello.txt", "", version, "")
	if err != nil {
		t.Fatal(err)
	}
	if file := result.(fileText); file.Version == version || (file.Text != "from-a" && file.Text != "from-b") {
		t.Fatalf("stale version should receive the new file: %#v", file)
	}
	outside := t.TempDir()
	if _, err = w.selectPath(outside, "", false); err == nil {
		t.Fatal("remote granted a new root without local approval")
	}
	if _, err = w.grant(w.private); err == nil {
		t.Fatal("Agent data selectable")
	}
	if _, err = w.grant(filepath.Dir(w.private)); err == nil {
		t.Fatal("parent of Agent data selectable")
	}
	for _, unsafe := range []string{"../outside", "/outside", ".git/config", "C:/windows"} {
		if _, err = write(unsafe, "bad", "new"); err == nil {
			t.Fatalf("accepted %q", unsafe)
		}
	}
	if err = os.Symlink(outside, filepath.Join(pr.Path, "outside")); err == nil {
		if _, err = write("outside/link.txt", "bad", "new"); err == nil {
			t.Fatal("followed external link")
		}
	}
	if _, err = write(".gitignore", "generated.txt\n", "new"); err != nil {
		t.Fatal(err)
	}
	if _, err = write("generated.txt", "", "new"); err != nil {
		t.Fatal(err)
	}
	items, err := w.files(pr, "files.list", ".", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items.([]fileItem) {
		if item.Name == "generated.txt" || item.Name == "outside" {
			t.Fatal("unexpected tree item", item.Name)
		}
	}
}

type workspaceWatchFixture struct {
	add, remove func(string) error
}

func (f workspaceWatchFixture) Add(path string) error    { return f.add(path) }
func (f workspaceWatchFixture) Remove(path string) error { return f.remove(path) }

func TestWorkspaceWatchOperationsDrainEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	events := make(chan fsnotify.Event)
	addStarted := make(chan struct{}, 1)
	continueAdd := make(chan struct{})
	added, removed := make(chan error, 1), make(chan error, 1)
	send := func(path string) error {
		select {
		case events <- fsnotify.Event{Name: filepath.Join(path, "changed.txt"), Op: fsnotify.Write}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A backend can block on the second event until the first is processed,
	// just as fsnotify does on Windows when its event channel fills.
	watcher := workspaceWatchFixture{
		add: func(path string) error {
			err := send(path)
			if err == nil {
				addStarted <- struct{}{}
				select {
				case <-continueAdd:
					err = send(path)
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			added <- err
			return err
		},
		remove: func(path string) error {
			err := send(path)
			if err == nil {
				err = send(path)
			}
			removed <- err
			return err
		},
	}
	base := t.TempDir()
	dir, private := filepath.Join(base, "project"), filepath.Join(base, "private")
	for _, path := range []string{dir, private} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	w := &workspaces{dir: private, private: private, watched: make(map[string]map[string]bool), watcher: watcher, emit: func(workEvent) {}}
	pr, err := w.grant(dir)
	if err != nil {
		t.Fatal(err)
	}
	watchDone := make(chan struct{})
	go func() {
		w.watch(events, nil)
		close(watchDone)
	}()
	var operations sync.WaitGroup
	defer func() {
		cancel()
		operations.Wait()
		close(events)
		<-watchDone
	}()
	listed := make(chan error, 1)
	operations.Go(func() {
		_, err := w.files(pr, "files.list", ".", "", "", "")
		listed <- err
	})
	select {
	case <-addStarted:
	case <-ctx.Done():
		t.Fatal("listDir did not start adding its watch")
	}
	revoked := make(chan error, 1)
	operations.Go(func() { revoked <- w.revoke(pr.ID) })
	close(continueAdd)
	for _, step := range []struct {
		name string
		done <-chan error
	}{{"watch Add", added}, {"listDir", listed}, {"watch Remove", removed}, {"revoke", revoked}} {
		select {
		case err := <-step.done:
			if err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s blocked while filesystem events were queued", step.name)
		}
	}
	if _, err := w.files(pr, "files.list", ".", "", "", ""); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	watchCount := len(w.watched)
	w.mu.Unlock()
	if watchCount != 0 || len(added) != 0 {
		t.Fatal("a directory listing reinstalled the revoked project watch")
	}
}

func TestTerminalReconnectAndCommandApproval(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), owner: 71, projects: w, peers: map[string]*peer{}, proposals: map[string]*proposal{}, terminals: map[string]*workTerminal{}}
	const route = "relay"
	p := &peer{a: a, ctx: t.Context(), user: a.owner, validated: time.Now(), active: route}
	unverified := &peer{a: a, ctx: t.Context(), active: route}
	const id = "60000000-0000-4000-8000-000000000001"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out := make(chan any, 1)
	fail := make(chan error, 1)
	go func() {
		result, err := a.tool(ctx, toolInput{ID: id, Chat: "chat", Project: pr.ID, Tool: "run_command", Command: "echo APPROVED-COMMAND"})
		out <- result
		fail <- err
	}()
	for len(a.pendingCommands("chat")) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case <-out:
		t.Fatal("command ran without approval")
	default:
	}
	decision := rpc{Op: "command.decide", Chat: "chat", Decision: id, Allow: true}
	if _, err := unverified.call(decision, route); err == nil {
		t.Fatal("unauthenticated browser approved the command")
	}
	decision.Chat = "other"
	if _, err := p.call(decision, route); err == nil {
		t.Fatal("wrong chat approved command")
	}
	decision.Chat = "chat"
	if _, err := p.call(decision, route); err != nil {
		t.Fatal(err)
	}
	result := <-out
	if err := <-fail; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.(map[string]any)["output"].(string), "APPROVED-COMMAND") {
		t.Fatal(result)
	}
	decision.Allow = false
	prior, err := p.call(decision, route)
	receipt, ok := prior.(approvalReceipt)
	if err != nil || !ok || receipt.Status != "allowed" || receipt.Execution != "completed" {
		t.Fatalf("repeat verdict did not return the command's actual outcome: %#v %v", prior, err)
	}
	args := rpc{Op: "terminal.open", Terminal: id, Project: pr.ID, Cols: 80, Rows: 24}
	if _, err := unverified.call(args, route); err == nil {
		t.Fatal("unauthenticated browser opened a terminal")
	}
	if _, err := p.call(args, route); err != nil {
		t.Fatal(err)
	}
	defer func() { args.Op = "terminal.close"; _, _ = p.call(args, route) }()
	args.Op = "terminal.input"
	args.Turn = id
	args.Text = "echo TERMINAL-RESULT\r"
	if _, err := p.call(args, route); err != nil {
		t.Fatal(err)
	}
	again := &peer{a: a, ctx: t.Context(), user: a.owner, validated: time.Now(), active: route}
	args.Op = "terminal.attach"
	if _, err := again.call(args, route); err != nil {
		t.Fatal(err)
	}
	args.Op = "terminal.read"
	for {
		data, err := again.call(args, route)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(data.(map[string]any)["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), "TERMINAL-RESULT") >= 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("terminal timed out: %v", ctx.Err())
		case <-time.After(30 * time.Millisecond):
		}
	}
}
