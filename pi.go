package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const piWriteTimeout = 8 * time.Second

var piReadyTimeout = 60 * time.Second

var errPiExited = errors.New("本机 iAgent 进程已退出")

type piResult struct {
	ID    string `json:"id"`
	Event string `json:"event"`
	Error string `json:"error"`
	Value any    `json:"value"`
}
type piBridge struct {
	in     io.WriteCloser
	writes chan piWrite
	mu     sync.Mutex
	wait   map[string]chan piResult
	done   chan struct{}
	ready  chan struct{}
	events chan EngineEvent
}

type piWrite struct {
	ctx    context.Context
	line   []byte
	result chan error
}

func newPiBridge(in io.WriteCloser, abort func()) *piBridge {
	p := &piBridge{in: in, writes: make(chan piWrite), wait: make(map[string]chan piResult), done: make(chan struct{}), ready: make(chan struct{}), events: make(chan EngineEvent, 32)}
	go p.writeStdin(abort)
	return p
}

func (p *piBridge) writeStdin(abort func()) {
	for {
		select {
		case <-p.done:
			return
		case request := <-p.writes:
			err := request.ctx.Err()
			if err == nil {
				// A partial JSON line cannot be retried. Terminate the process
				// if it stops reading, including on pipes without deadlines.
				timer := time.AfterFunc(piWriteTimeout, abort)
				_, err = p.in.Write(request.line)
				timer.Stop()
			}
			request.result <- err
		}
	}
}

func (p *piBridge) write(ctx context.Context, line []byte) error {
	ctx, cancel := context.WithTimeout(ctx, piWriteTimeout)
	defer cancel()
	request := piWrite{ctx: ctx, line: append(line, '\n'), result: make(chan error, 1)}
	select {
	case p.writes <- request:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return errPiExited
	}
	select {
	case err := <-request.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return errPiExited
	}
}

func computerBinaryPath(executable, entry string, developer bool) string {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return ""
	}
	name := filepath.Base((installRelease{}).computerExecutable())
	candidates := []string{filepath.Join(filepath.Dir(executable), name)}
	if developer {
		computer := filepath.Join(filepath.Dir(filepath.Dir(entry)), "computer")
		if info, err := os.Stat(filepath.Join(computer, "Cargo.toml")); err == nil && info.Mode().IsRegular() {
			candidates = append(candidates, filepath.Join(computer, "target", "release", name))
		}
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

func startPi(ctx context.Context, entry, dir, api, web, computer string, changed func(), activity func(string, string), delta func(streamDelta), timing func(turnTiming), tool func(context.Context, toolInput) (any, error)) (*piBridge, error) {
	node := os.Getenv(installNodeEnvKey)
	if node == "" {
		node = "node"
	}
	cmd := exec.CommandContext(ctx, node, entry, dir, api)
	cmd.Stderr = os.Stderr
	cmd.Env = append(cmd.Environ(), "IAGENT_WEB_ORIGIN="+web, "IAGENT_COMPUTER_BIN="+computer)
	if _, configured := os.LookupEnv("NODE_COMPILE_CACHE"); !configured {
		cmd.Env = append(cmd.Env, "NODE_COMPILE_CACHE="+filepath.Join(dir, "node-compile-cache"))
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	cmd.Cancel = in.Close
	cmd.WaitDelay = piWriteTimeout
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	abort := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = out.Close()
	})
	p := newPiBridge(in, abort)
	toolsCtx, stopTools := context.WithCancel(ctx)
	jobs := make(map[string]context.CancelFunc)
	startupPhase := "node.start"
	engine := filepath.Base(entry)
	fmt.Fprintf(os.Stderr, "iAgent runtime %s: %s\n", engine, startupPhase)
	go func() {
		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 8192), largeWireLimit)
		for scanner.Scan() {
			var r piResult
			if json.Unmarshal(scanner.Bytes(), &r) != nil {
				continue
			}
			switch r.Event {
			case "ready":
				fmt.Fprintf(os.Stderr, "iAgent runtime %s: ready after %s\n", engine, time.Since(started).Round(time.Millisecond))
				close(p.ready)
			case "startup":
				if phase, ok := r.Value.(string); ok && phase != "" {
					p.mu.Lock()
					previous := startupPhase
					startupPhase = phase
					p.mu.Unlock()
					if previous != phase {
						fmt.Fprintf(os.Stderr, "iAgent runtime %s: %s after %s\n", engine, phase, time.Since(started).Round(time.Millisecond))
					}
				}
			case "changed":
				changed()
			case "tool":
				var q struct{ Value toolInput }
				if json.Unmarshal(scanner.Bytes(), &q) != nil || len(q.Value.ID) != 36 {
					continue
				}
				job, stop := context.WithCancel(toolsCtx)
				p.mu.Lock()
				jobs[q.Value.ID] = stop
				p.mu.Unlock()
				if q.Value.Subagent != nil {
					id := q.Value.ID
					q.Value.approval = &toolApprovalObserver{changed: func(pending bool) {
						line, _ := json.Marshal(map[string]any{"op": "tool.approval", "id": id, "pending": pending})
						_ = p.write(toolsCtx, line)
					}}
				}
				go func(input toolInput) {
					defer stop()
					v, err := tool(job, input)
					reply := map[string]any{"op": "tool.result", "id": input.ID, "value": v}
					if err != nil {
						reply["error"] = err.Error()
					}
					line, e := json.Marshal(reply)
					p.mu.Lock()
					delete(jobs, input.ID)
					p.mu.Unlock()
					if e == nil {
						_ = p.write(toolsCtx, line)
					}
				}(q.Value)
			case "tool.cancel":
				p.mu.Lock()
				cancel := jobs[r.ID]
				p.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			case "session.activity":
				var event struct{ Value sessionActivity }
				if json.Unmarshal(scanner.Bytes(), &event) == nil {
					activity(event.Value.Chat, event.Value.Phase)
				}
			case "timing":
				var event struct{ Value turnTiming }
				if json.Unmarshal(scanner.Bytes(), &event) == nil {
					timing(event.Value)
				}
			case "delta":
				var event struct{ Value streamDelta }
				if json.Unmarshal(scanner.Bytes(), &event) == nil {
					delta(event.Value)
				}
			case "subagents.changed":
				var event struct {
					Value struct {
						Chat, Generation string
						Revision         uint64
					}
				}
				if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Value.Chat != "" && event.Value.Generation != "" {
					value := map[string]any{"chat": event.Value.Chat, "generation": event.Value.Generation, "revision": event.Value.Revision}
					select {
					case p.events <- EngineEvent{Name: r.Event, Capability: subagentsCapability, Value: value}:
					case <-toolsCtx.Done():
					}
				}
			default:
				p.mu.Lock()
				ch := p.wait[r.ID]
				delete(p.wait, r.ID)
				p.mu.Unlock()
				if ch != nil {
					ch <- r
				}
			}
		}
		stopTools()
		if scanner.Err() != nil {
			abort()
		}
		_ = cmd.Wait()
		p.mu.Lock()
		clear(p.wait)
		close(p.events)
		close(p.done)
		p.mu.Unlock()
	}()
	select {
	case <-p.ready:
		return p, nil
	case <-p.done:
		return nil, errors.New("iAgent 启动失败，请安装项目的 Node 依赖")
	case <-time.After(piReadyTimeout):
		p.mu.Lock()
		phase := startupPhase
		p.mu.Unlock()
		_ = in.Close()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			abort()
			<-p.done
		}
		return nil, fmt.Errorf("iAgent 启动超时（阶段：%s）", phase)
	}
}
func (p *piBridge) call(ctx context.Context, op string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := randomID(14)
	args = maps.Clone(args)
	if args == nil {
		args = map[string]any{}
	}
	args["id"] = id
	args["op"] = op
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	ch := make(chan piResult, 1)
	p.mu.Lock()
	p.wait[id] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.wait, id); p.mu.Unlock() }()
	if err := p.write(ctx, b); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		return r.Value, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, errPiExited
	}
}
