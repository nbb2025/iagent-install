package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestPi(t *testing.T, script string, changed func()) *piBridge {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node.js")
	}
	dir := t.TempDir()
	entry := filepath.Join(dir, "daemon.mjs")
	code := `
import { existsSync } from 'node:fs';
import { join } from 'node:path';
const stopFile = join(process.argv[2], 'stop');
setInterval(() => { if (existsSync(stopFile)) process.exit(0); }, 10);
function send(value) { process.stdout.write(JSON.stringify(value) + '\n'); }
send({ event: 'ready' });
` + script
	if err := os.WriteFile(entry, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	if changed == nil {
		changed = func() {}
	}
	p, err := startPi(t.Context(), entry, dir, "", "", "", changed, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0600); err != nil {
			t.Error(err)
		}
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Error("fake daemon was not reaped")
		}
	})
	return p
}

func awaitPiTest[T any](t *testing.T, ctx context.Context, result <-chan T, operation string) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-ctx.Done():
		t.Fatalf("%s did not finish: %v", operation, ctx.Err())
		var zero T
		return zero
	}
}

func TestPiStartupTimeoutReportsLastPhase(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js")
	}
	t.Setenv(installNodeEnvKey, node)
	timeout := piReadyTimeout
	piReadyTimeout = 2 * time.Second
	t.Cleanup(func() { piReadyTimeout = timeout })

	dir := t.TempDir()
	entry := filepath.Join(dir, "daemon.mjs")
	if err := os.WriteFile(entry, []byte(`
for (const phase of ['imports', 'daemon.start']) {
  console.log(JSON.stringify({event: 'startup', value: phase}));
}
process.stdin.resume();
`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = startPi(t.Context(), entry, dir, "", "", "", nil, nil, nil, nil, nil)
	if err == nil || err.Error() != "iAgent 启动超时（阶段：daemon.start）" {
		t.Fatalf("startup error = %v, want timeout at daemon.start", err)
	}
}

func TestPiBridgeCancelsBlockedWriteWithoutStarvingReplies(t *testing.T) {
	changed := make(chan struct{}, 2)
	p := startTestPi(t, `
import { createInterface } from 'node:readline';
const input = createInterface({ input: process.stdin });
input.once('line', line => {
  const request = JSON.parse(line);
  input.close();
  process.stdin.once('data', () => {
    process.stdin.pause();
    send({ id: request.id, value: 'dispatched' });
    send({ event: 'changed' });
  });
  process.stdin.resume();
  send({ event: 'changed' });
});
`, func() { changed <- struct{}{} })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type callResult struct {
		value any
		err   error
	}
	probe := make(chan callResult, 1)
	go func() {
		value, err := p.call(ctx, "probe", nil)
		probe <- callResult{value, err}
	}()
	awaitPiTest(t, ctx, changed, "probe receipt")
	blockedCtx, cancelBlocked := context.WithCancel(ctx)
	defer cancelBlocked()
	blocked := make(chan error, 1)
	go func() {
		_, err := p.call(blockedCtx, "blocked", map[string]any{"text": strings.Repeat("x", 2<<20)})
		blocked <- err
	}()
	awaitPiTest(t, ctx, changed, "daemon pausing stdin")
	if result := awaitPiTest(t, ctx, probe, "probe reply"); result.err != nil || result.value != "dispatched" {
		t.Fatalf("probe reply during a blocked write: %+v", result)
	}
	cancelBlocked()
	if err := awaitPiTest(t, ctx, blocked, "blocked call cancellation"); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked call: %v", err)
	}
	p.mu.Lock()
	pending := len(p.wait)
	p.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d RPCs remained pending", pending)
	}
}

func TestPiBridgeReapsDaemonOnOversizedOutput(t *testing.T) {
	started := make(chan struct{}, 1)
	p := startTestPi(t, `
import { createInterface } from 'node:readline';
createInterface({ input: process.stdin }).on('line', line => {
  if (JSON.parse(line).op === 'oversize') {
    process.stdout.write(Buffer.alloc((32 << 20) + 1, 'x'));
  } else {
    send({ event: 'changed' });
  }
});
`, func() { started <- struct{}{} })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	call := func(op string) {
		_, err := p.call(ctx, op, nil)
		results <- err
	}
	go call("wait")
	awaitPiTest(t, ctx, started, "pending RPC receipt")
	go call("oversize")
	awaitPiTest(t, ctx, p.done, "process exit after oversized stdout")
	for range 2 {
		if err := awaitPiTest(t, ctx, results, "pending RPC failure"); !errors.Is(err, errPiExited) {
			t.Fatalf("pending RPC result: %v", err)
		}
	}
	p.mu.Lock()
	pending := len(p.wait)
	p.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d RPCs remained pending after process exit", pending)
	}
}
