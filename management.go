package main

import (
	"encoding/json"
	"errors"
	"strings"
)

// Management operations arrive on the same account-authorized channel as file operations.
func (p *peer) managementRPC(q rpc) (any, error) {
	if p.a.engine != "paseo" {
		return nil, errors.New("请先升级 iAgent 设备端")
	}
	if q.Op == "extensions.scan" || q.Op == "extensions.import" {
		return p.extensionImports(q)
	}
	args := map[string]any{"chat": q.Chat, "name": q.Name, "project": q.Project}
	if q.Project != "" {
		pr, err := p.a.projects.project(q.Project)
		if err != nil {
			return nil, err
		}
		args["workdir"] = pr.Path
	}
	switch q.Op {
	case "session.resetGrants":
		p.a.workMu.Lock()
		delete(p.a.sessionGrants, q.Chat)
		p.a.workMu.Unlock()
		return true, nil
	case "session.overview", "session.message", "session.locate", "session.queueState", "session.search", "session.fork", "session.queue", "session.steer", "sessions.list", "sessions.rename", "sessions.archive", "sessions.restore", "sessions.delete",
		"extensions.list", "extensions.get", "extensions.save", "extensions.toggle", "extensions.authorize", "extensions.callback", "extensions.delete", "extensions.test", "extensions.loaded", "extensions.reload":
	default:
		return nil, errors.New("未知的设备管理操作")
	}
	if q.Text != "" {
		if len(q.Text) > 2<<20 || !json.Valid([]byte(q.Text)) {
			return nil, errors.New("配置格式或长度无效")
		}
		if q.Op == "extensions.authorize" {
			var input struct {
				Redirect string `json:"redirect"`
			}
			if err := json.Unmarshal([]byte(q.Text), &input); err != nil {
				return nil, err
			}
			origin, ok := strings.CutSuffix(input.Redirect, "/coding-oauth.html")
			if !ok || !p.a.origins[origin] {
				return nil, errors.New("授权回调必须来自已绑定的工作台")
			}
		}
		args["entry"] = json.RawMessage(q.Text)
	}
	value, err := p.a.pi.call(p.ctx, q.Op, args)
	if err == nil && (q.Op == "session.queue" || q.Op == "session.steer") {
		p.a.broadcast(workEvent{Event: "session.queue", Chat: q.Chat})
	}
	if err == nil && q.Op == "sessions.delete" {
		p.a.workMu.Lock()
		delete(p.a.sessionGrants, q.Chat)
		p.a.workMu.Unlock()
	}
	if err == nil && (strings.HasPrefix(q.Op, "sessions.") || q.Op == "session.fork") && q.Op != "sessions.list" {
		p.a.stateChanged()
	}
	return value, err
}
