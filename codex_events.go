//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"
)

type codexQuestion struct {
	ID       string          `json:"id"`
	Header   string          `json:"header"`
	Question string          `json:"question"`
	IsOther  bool            `json:"isOther"`
	IsSecret bool            `json:"isSecret"`
	Options  json.RawMessage `json:"options"`
}

type codexApproval struct {
	requestID    json.RawMessage
	replayed     []json.RawMessage
	chat, turn   string
	item, id     string
	kind, method string
	command, cwd string
	reason       string
	questions    []codexQuestion
	choices      []string
	when         int64
	actionable   bool
	sent         string
}

func (a *codexApproval) capability() string {
	switch a.kind {
	case "question":
		return "approval.ask"
	case "humanCommand":
		return "approval.human-command"
	default:
		return "approval.tool"
	}
}

func (a *codexApproval) pending() sessionAttention {
	kind := "approval"
	if a.kind == "question" {
		kind = "question"
	}
	return sessionAttention{ID: a.id, Kind: kind, TurnID: a.turn, CreatedAt: a.when, Actionable: a.actionable && a.sent == ""}
}

func (a *codexApproval) proposal(project string) proposal {
	p := proposal{ID: a.id, Chat: a.chat, Project: project, Command: a.command, Directory: a.cwd, Kind: a.kind}
	attrs := map[string]any{"id": p.ID, "chat": p.Chat, "project": p.Project, "command": p.Command, "directory": p.Directory,
		"kind": p.Kind, "turnId": a.turn, "itemId": a.item, "createdAt": a.when, "actionable": a.actionable && a.sent == ""}
	if a.reason != "" {
		attrs["reason"] = a.reason
	}
	if a.kind == "question" {
		attrs["questions"] = a.questions
	}
	if len(a.choices) > 0 {
		attrs["availableDecisions"] = a.choices
	}
	p.bridgeFields = string(codexJSON(attrs))
	return p
}

func sortedCodexApprovals(s *codexThreadState) []*codexApproval {
	out := make([]*codexApproval, 0, len(s.approvals))
	for _, p := range s.approvals {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *codexApproval) int {
		if a.when < b.when {
			return -1
		}
		if a.when > b.when {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	return out
}

func (b *codexBackend) approvalsLocked(s *codexThreadState) []proposal {
	approvals := make([]proposal, 0, len(s.approvals))
	for _, a := range sortedCodexApprovals(s) {
		approvals = append(approvals, a.proposal(b.workspace.project.ID))
	}
	return approvals
}

func codexActivity(chat string, s *codexThreadState) sessionActivity {
	pending := make([]sessionAttention, 0, len(s.approvals))
	activity := sessionActivity{Chat: chat, Phase: s.phase, Attention: &pending}
	for _, a := range sortedCodexApprovals(s) {
		value := a.pending()
		pending = append(pending, value)
		activity.addPending(value.Kind)
	}
	return activity
}

func (b *codexBackend) activity() sessionActivitySnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	snapshot := sessionActivitySnapshot{Revision: b.revision, Items: make([]sessionActivity, 0)}
	for chat, s := range b.threads {
		if s.phase != "idle" || len(s.approvals) > 0 {
			snapshot.Items = append(snapshot.Items, codexActivity(chat, s))
		}
	}
	slices.SortFunc(snapshot.Items, func(a, c sessionActivity) int { return strings.Compare(a.Chat, c.Chat) })
	return snapshot
}

func (b *codexBackend) publishThread(chat string, activity, reset bool) {
	b.historyReads.invalidate(chat)
	name := "history.changed"
	if reset {
		name = "history.reset"
	}
	b.emit(EngineEvent{Name: name, Capability: "history.v2", Value: map[string]any{"chat": chat}})
	if activity {
		b.mu.Lock()
		b.revision++
		rev, item := b.revision, codexActivity(chat, b.thread(chat))
		b.mu.Unlock()
		b.emit(EngineEvent{Name: "session.activity", Capability: "attention.v1",
			Value: map[string]any{"chat": chat, "activity": item, "revision": rev}})
	}
}

func (b *codexBackend) runEvents() {
	defer close(b.done)
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.supervisor.ready:
			for _, event := range b.supervisor.takeEvents() {
				ctx, cancel := context.WithTimeout(b.ctx, codexRequestTimeout)
				unlock, err := b.supervisor.mutation(ctx)
				if err == nil {
					b.nativeEvent(ctx, event)
					unlock()
				}
				cancel()
			}
		case <-timer.C:
			ctx, cancel := context.WithTimeout(b.ctx, codexRequestTimeout)
			b.checkWriters(ctx)
			cancel()
		}
	}
}

func (b *codexBackend) resetNativeState() {
	b.mu.Lock()
	chats := make([]string, 0, len(b.threads))
	for chat, thread := range b.threads {
		thread.writer, thread.local, thread.active, thread.phase = nil, 0, "", "idle"
		clear(thread.approvals)
		thread.history.invalidate()
		chats = append(chats, chat)
	}
	b.mu.Unlock()
	for _, action := range b.ledger.pending(func(a codexAction) bool {
		return a.Status == codexAccepted || a.Status == codexDispatching
	}) {
		b.persist(action, codexUnknown, "")
	}
	for _, chat := range chats {
		b.publishThread(chat, true, true)
	}
	b.emit(EngineEvent{Name: "state.changed"})
}

func (b *codexBackend) checkWriters(ctx context.Context) {
	unlock, err := b.supervisor.mutation(ctx)
	if err != nil {
		return
	}
	defer unlock()
	child, err := b.supervisor.child()
	if err != nil {
		return
	}
	b.mu.Lock()
	release := make([]string, 0)
	for chat, s := range b.threads {
		if s.writer == child.rpc && len(s.approvals) == 0 && s.active == "" {
			release = append(release, chat)
		}
	}
	b.mu.Unlock()
	for _, chat := range release {
		b.releaseIdle(ctx, child.rpc, chat)
	}
}

func (b *codexBackend) nativeEvent(ctx context.Context, event codexNativeEvent) {
	f := event.frame
	switch f.Method {
	case "$disconnected", "$gap":
		b.resetNativeState()
		if f.Method == "$gap" {
			if current, err := b.supervisor.child(); err == nil && current.generation == event.generation {
				current.rpc.close()
			}
		}
		return
	case "$connected":
		b.emit(EngineEvent{Name: "state.changed"})
		return
	case "thread/started":
		if event.rpc == nil {
			return // The workbench connection receives this device-wide event.
		}
		var params struct{ Thread codexThread }
		if json.Unmarshal(f.Params, &params) == nil && codexID(params.Thread.ID) {
			if _, err := b.workspace.resolve(params.Thread.Cwd); err == nil {
				b.mu.Lock()
				b.thread(params.Thread.ID)
				b.mu.Unlock()
				b.emit(EngineEvent{Name: "state.changed"})
			}
		}
		return
	case "thread/status/changed", "thread/queue/changed", "thread/name/updated", "thread/archived", "thread/deleted", "thread/reverted",
		"turn/started", "turn/completed", "item/started", "item/completed", "item/agentMessage/delta", "serverRequest/resolved",
		"item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/tool/requestUserInput":
	default:
		if len(f.ID) > 0 && event.rpc != nil {
			b.rejectNativeRequest(ctx, event.rpc, f)
		}
		return
	}
	child, err := b.supervisor.child()
	if err != nil || child.generation != event.generation {
		return
	}
	var p struct {
		ThreadID, TurnID, ItemID, Delta string
		RequestID                       json.RawMessage
		Status                          struct{ Type string }
		Turn                            codexTurn
		Item                            codexItem
	}
	if json.Unmarshal(f.Params, &p) != nil || !codexID(p.ThreadID) {
		return
	}
	chat := p.ThreadID
	// Validate the current native CWD before making any thread event observable.
	// A local Codex client can move a thread without granting another root to iAgent.
	b.mu.Lock()
	known := b.threads[chat] != nil
	b.mu.Unlock()
	if !known || f.Method == "turn/started" || len(f.ID) > 0 {
		if _, err := b.readThread(ctx, child.rpc, chat); err != nil {
			if len(f.ID) > 0 && event.rpc != nil {
				b.rejectNativeRequest(ctx, event.rpc, f)
			}
			return
		}
	}

	switch f.Method {
	case "thread/status/changed":
		if event.rpc != nil {
			b.mu.Lock()
			state := b.thread(chat)
			localSettled := state.writer == nil && state.active != "" && p.Status.Type == "idle"
			if localSettled {
				state.active, state.phase = "", "idle"
			}
			b.mu.Unlock()
			b.publishThread(chat, localSettled, false)
		}
	case "thread/queue/changed":
		if event.rpc != nil {
			b.publishThread(chat, false, false)
		}
	case "thread/name/updated", "thread/archived", "thread/deleted", "thread/reverted":
		if event.rpc != nil {
			b.mu.Lock()
			b.thread(chat).history.invalidate()
			b.mu.Unlock()
			b.publishThread(chat, true, true)
			b.emit(EngineEvent{Name: "state.changed"})
		}
	case "serverRequest/resolved":
		b.resolveApproval(ctx, child.rpc, chat, p.RequestID)
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/tool/requestUserInput":
		b.recordApproval(ctx, event, chat)
	case "turn/started":
		if !codexID(p.Turn.ID) {
			return
		}
		b.mu.Lock()
		state := b.thread(chat)
		if !codexAcceptStream(state, event, true) || state.active == p.Turn.ID {
			b.mu.Unlock()
			return
		}
		state.active, state.phase = p.Turn.ID, "running"
		b.mu.Unlock()
		b.publishThread(chat, true, false)
		b.emit(EngineEvent{Name: "state.changed"})
	case "turn/completed":
		b.completeTurn(ctx, child.rpc, event, chat, p.Turn)
	case "item/started", "item/completed", "item/agentMessage/delta":
		b.mu.Lock()
		state := b.thread(chat)
		if !codexAcceptStream(state, event, false) {
			b.mu.Unlock()
			return
		}
		ok := false
		if f.Method == "item/agentMessage/delta" {
			ok = state.history.delta(p.TurnID, p.ItemID, p.Delta)
		} else {
			ok = state.history.record(p.TurnID, p.Item, f.Method == "item/completed")
		}
		b.mu.Unlock()
		b.publishThread(chat, false, !ok)
	}
}

func codexAcceptStream(state *codexThreadState, event codexNativeEvent, start bool) bool {
	if state.writer != nil {
		return state.writer == event.rpc
	}
	if event.local == 0 {
		return event.rpc != nil && state.local == 0
	}
	if start && state.active == "" {
		state.local = event.local
	}
	return state.local == event.local
}

func (b *codexBackend) completeTurn(ctx context.Context, c *codexRPC, e codexNativeEvent, chat string, turn codexTurn) {
	if !codexID(turn.ID) {
		return
	}
	b.mu.Lock()
	s := b.thread(chat)
	if !codexAcceptStream(s, e, false) || (s.active != "" && s.active != turn.ID) {
		b.mu.Unlock()
		return
	}
	s.active, s.phase = "", "idle"
	if turn.Status == "failed" {
		s.phase = "failed"
	}
	for _, item := range turn.Items {
		s.history.record(turn.ID, item, true)
	}
	b.mu.Unlock()

	for _, a := range b.ledger.pending(func(a codexAction) bool { return a.Chat == chat }) {
		if a.Op == "chat.stop" && a.TurnID == turn.ID && (a.Status == codexAccepted || a.Status == codexUnknown) {
			b.persist(a, codexResolved, turn.ID)
		} else if codexInputOperation(a.Op) && (a.Status == codexUnknown || a.Status == codexAccepted) {
			b.reconcile(ctx, c, a)
		}
	}
	for _, a := range b.ledger.mediaForTurn(chat, turn.ID) {
		b.media.settle(a.OperationID, a.Media, true)
	}
	b.publishThread(chat, true, false)
	b.emit(EngineEvent{Name: "state.changed"})
	switch turn.Status {
	case "failed":
		b.push.publish("turn_failed", chat, turn.ID, "")
	case "completed":
		b.push.publish("turn_completed", chat, turn.ID, "")
	}
	b.releaseIdle(ctx, c, chat)
}

func (b *codexBackend) recordApproval(ctx context.Context, e codexNativeEvent, chat string) {
	f := e.frame
	if len(f.ID) == 0 || string(f.ID) == "null" {
		return
	}
	var p struct {
		TurnID, ItemID, Command, Cwd, Kind, Reason, GrantRoot, ApprovalID string
		StartedAtMs                                                       int64
		Questions                                                         []codexQuestion
		AvailableDecisions                                                []json.RawMessage
		NetworkApprovalContext, AdditionalPermissions                     json.RawMessage
	}
	if json.Unmarshal(f.Params, &p) != nil || !codexID(p.TurnID) {
		if e.rpc != nil {
			b.rejectNativeRequest(ctx, e.rpc, f)
		}
		return
	}
	id := "codex-" + digest([]byte(chat + "\x00" + p.TurnID + "\x00" + string(f.ID)))[:32]
	a := &codexApproval{requestID: f.ID, chat: chat, turn: p.TurnID, item: p.ItemID, id: id, method: f.Method,
		kind: "approval", command: p.Command, cwd: p.Cwd, reason: p.Reason, questions: p.Questions, when: p.StartedAtMs}
	if a.when == 0 {
		a.when = time.Now().UnixMilli()
	}
	switch f.Method {
	case "item/commandExecution/requestApproval":
		if p.Kind == "humanCommand" {
			a.kind = "humanCommand"
		}
	case "item/fileChange/requestApproval":
		a.kind = "fileChange"
		a.command = firstNonEmpty(p.Reason, "Approve file changes")
	case "item/tool/requestUserInput":
		a.kind = "question"
		if len(a.questions) > 0 {
			a.command = a.questions[0].Question
		}
	}
	for _, raw := range p.AvailableDecisions {
		var choice string
		if json.Unmarshal(raw, &choice) == nil && (choice == "accept" || choice == "decline" || choice == "cancel") {
			a.choices = append(a.choices, choice)
		}
	}
	outside := false
	if p.Cwd != "" {
		_, err := b.workspace.resolve(p.Cwd)
		outside = err != nil
	}
	expanded := p.GrantRoot != "" || codexNonEmpty(p.NetworkApprovalContext) || codexNonEmpty(p.AdditionalPermissions)
	b.mu.Lock()
	state := b.thread(chat)
	owned := e.rpc != nil && state.writer == e.rpc
	a.actionable = owned && !outside && !expanded
	prior := state.approvals[id]
	if prior != nil {
		if prior.actionable || !a.actionable {
			if !prior.matchesRequest(f.ID) {
				prior.replayed = append(prior.replayed, f.ID)
			}
			b.mu.Unlock()
			return
		}
		a.replayed = append(prior.replayed, prior.requestID)
	}
	state.approvals[id] = a
	b.mu.Unlock()
	if owned && !a.actionable {
		b.rejectNativeRequest(ctx, e.rpc, f)
	}
	b.publishThread(chat, true, false)
	kind := "approval_required"
	if a.kind == "question" {
		kind = "ask_user"
	}
	if prior == nil && (a.actionable || e.local != 0) {
		b.push.publish(kind, chat, a.turn, a.id)
	}
}

func codexNonEmpty(raw json.RawMessage) bool {
	value := string(bytes.TrimSpace(raw))
	return value != "" && value != "null" && value != "{}"
}

func (b *codexBackend) rejectNativeRequest(ctx context.Context, c *codexRPC, f codexFrame) {
	var result any
	switch f.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		result = map[string]string{"decision": "decline"}
	case "item/tool/requestUserInput":
		result = map[string]any{"answers": map[string]any{}}
	case "item/permissions/requestApproval":
		result = map[string]any{"permissions": map[string]any{}, "scope": "turn"}
	case "mcpServer/elicitation/request":
		result = map[string]string{"action": "decline"}
	default:
		_ = c.write(ctx, codexFrame{ID: f.ID, Error: &codexNativeError{Code: -32601, Message: "Unsupported iAgent server request"}})
		return
	}
	_ = c.write(ctx, codexFrame{ID: f.ID, Result: codexJSON(result)})
}

func (a *codexApproval) matchesRequest(id json.RawMessage) bool {
	return bytes.Equal(a.requestID, id) || slices.ContainsFunc(a.replayed, func(request json.RawMessage) bool {
		return bytes.Equal(request, id)
	})
}

func (b *codexBackend) resolveApproval(ctx context.Context, c *codexRPC, chat string, nativeID json.RawMessage) {
	var resolved *codexApproval
	b.mu.Lock()
	for id, p := range b.thread(chat).approvals {
		if p.matchesRequest(nativeID) {
			delete(b.thread(chat).approvals, id)
			resolved = p
			break
		}
	}
	b.mu.Unlock()
	if resolved == nil {
		return
	}
	if resolved.sent != "" {
		b.persist(b.ledger.get(resolved.sent), codexResolved, resolved.turn)
	}
	b.publishThread(chat, true, false)
	b.releaseIdle(ctx, c, chat)
}

func codexQuestionAnswer(a *codexApproval, q rpc) (any, error) {
	type answer struct {
		Answers []string `json:"answers"`
	}
	answers := make(map[string]answer, len(a.questions))
	if q.Action != "" && q.Action != "accept" && q.Action != "decline" && q.Action != "cancel" {
		return nil, codexProblem("INVALID_ARGUMENT", "Invalid Codex question action")
	}
	if q.Action == "decline" || q.Action == "cancel" {
		return map[string]any{"answers": answers}, nil
	}
	if q.AnswersByID != nil && q.Answers != nil {
		return nil, codexProblem("INVALID_ARGUMENT", "Provide named or positional answers")
	}
	if len(q.Answers) > len(a.questions) {
		return nil, codexProblem("INVALID_ARGUMENT", "Too many Codex question answers")
	}
	for index, question := range a.questions {
		values, has := q.AnswersByID[question.ID]
		if q.AnswersByID == nil && index < len(q.Answers) {
			values, has = q.Answers[index], true
		}
		if !has && len(a.questions) == 1 && q.AnswersByID == nil && q.Answers == nil && q.Text != "" {
			values, has = []string{q.Text}, true
		}
		if has {
			answers[question.ID] = answer{Answers: append([]string{}, values...)}
		}
	}
	if len(q.AnswersByID) > 0 && len(answers) != len(q.AnswersByID) {
		return nil, codexProblem("INVALID_ARGUMENT", "An answer refers to an unknown Codex question")
	}
	return map[string]any{"answers": answers}, nil
}

func (b *codexBackend) answerApproval(ctx context.Context, c *codexRPC, p EnginePeer, q rpc, action codexAction) (codexAction, error) {
	if !codexID(q.Decision) {
		return b.failAction(action, codexProblem("INVALID_ARGUMENT", "Invalid approval ID"))
	}
	b.mu.Lock()
	state := b.thread(q.Chat)
	approval := state.approvals[q.Decision]
	writer := state.writer
	b.mu.Unlock()
	if approval == nil || approval.turn != q.ExpectedTurnID {
		return b.failAction(action, codexProblem("STALE", "The Codex approval or expected turn changed"))
	}
	if err := b.require(p, approval.capability()); err != nil {
		return b.failAction(action, err)
	}
	if writer != c || !approval.actionable {
		return b.failAction(action, codexProblem("FORBIDDEN", "This approval cannot extend the device's permission ceiling"))
	}
	if approval.sent != "" {
		return b.failAction(action, codexProblem("CONFLICT", "Codex is processing an answer to this request"))
	}
	var result any
	if approval.kind == "question" {
		var err error
		result, err = codexQuestionAnswer(approval, q)
		if err != nil {
			return b.failAction(action, err)
		}
	} else {
		if q.Op == "ask_user" {
			return b.failAction(action, codexProblem("INVALID_ARGUMENT", "This Codex request is a tool approval"))
		}
		decision := q.Action
		if decision == "" {
			if _, provided := q.params["allow"]; provided || q.params == nil {
				decision = "decline"
				if q.Allow {
					decision = "accept"
				}
			}
		}
		if decision != "accept" && decision != "decline" && decision != "cancel" {
			return b.failAction(action, codexProblem("INVALID_ARGUMENT", "Codex accepts accept, decline, or cancel"))
		}
		if decision == "accept" && len(approval.choices) > 0 && !slices.Contains(approval.choices, decision) {
			return b.failAction(action, codexProblem("FORBIDDEN", "Codex did not offer approval under the current permissions"))
		}
		result = map[string]string{"decision": decision}
	}
	if err := b.markDispatch(action.OperationID); err != nil {
		return codexAction{}, err
	}
	b.mu.Lock()
	approval.sent = action.OperationID
	b.mu.Unlock()
	if err := c.write(ctx, codexFrame{ID: approval.requestID, Result: codexJSON(result)}); err != nil {
		b.publishThread(q.Chat, true, false)
		return b.unknownAction(action)
	}
	b.publishThread(q.Chat, true, false)
	if err := ctx.Err(); err != nil {
		log.Print("Codex approval response is awaiting native confirmation")
	}
	return b.setAction(action.OperationID, codexAccepted, "", "", "", nil)
}
