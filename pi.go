package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"sync"
	"time"
)

const piWriteTimeout = 8 * time.Second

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
}

type piWrite struct {
	ctx    context.Context
	line   []byte
	result chan error
}

func newPiBridge(in io.WriteCloser, abort func()) *piBridge {
	p := &piBridge{in: in, writes: make(chan piWrite), wait: make(map[string]chan piResult), done: make(chan struct{}), ready: make(chan struct{})}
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

func startPi(ctx context.Context, entry, dir, api string, changed func(), activity func(string, string), delta func(streamDelta), timing func(turnTiming), tool func(context.Context, toolInput) (any, error)) (*piBridge, error) {
	node := os.Getenv(installNodeEnvKey)
	if node == "" {
		node = "node"
	}
	cmd := exec.CommandContext(ctx, node, entry, dir, api)
	cmd.Stderr = os.Stderr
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
	go func() {
		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 8192), wireLimit)
		for scanner.Scan() {
			var r piResult
			if json.Unmarshal(scanner.Bytes(), &r) != nil {
				continue
			}
			switch r.Event {
			case "ready":
				close(p.ready)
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
		close(p.done)
		p.mu.Unlock()
	}()
	select {
	case <-p.ready:
		return p, nil
	case <-p.done:
		return nil, errors.New("iAgent 启动失败，请安装项目的 Node 依赖")
	case <-time.After(20 * time.Second):
		_ = in.Close()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			abort()
			<-p.done
		}
		return nil, errors.New("iAgent 启动超时")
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
