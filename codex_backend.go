//go:build !pi_desktop_bridge

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var codexCapabilities = []string{
	"sessions.list", "sessions.fork", "history.v2", "turn.send", "turn.queue", "turn.steer", "turn.stop",
	"approval.tool", "approval.ask", "approval.human-command", "workspace.roots", "files.read", "git.review",
	"media.upload", "actions.v1", "attention.v1", "push.v1",
}

func codexProblem(code, message string) *engineProblem {
	return &engineProblem{Code: code, Message: message}
}

func codexID(value string) bool {
	return bridgeIdentifier(value) && !strings.ContainsAny(value, "\t ")
}

func codexNativeProblem(err error) error {
	var native *codexNativeError
	if !errors.As(err, &native) {
		return err
	}
	msg := strings.ToLower(native.Message)
	switch {
	case native.Code == -32600 && strings.Contains(msg, "already has an active writer"):
		return &engineProblem{Code: "CONFLICT", Message: "Another Codex client holds the thread writer",
			Reason: "thread_writer", CanRead: true, CanFork: true}
	case native.Code == -32601:
		return codexProblem("UNSUPPORTED", "The installed Codex app server does not implement this operation")
	case strings.Contains(msg, "no rollout") || strings.Contains(msg, "not found") || strings.Contains(msg, "not materialized"):
		return codexProblem("NOT_FOUND", "The Codex thread or item could not be found")
	case strings.Contains(msg, "expected turn") || strings.Contains(msg, "not active") || strings.Contains(msg, "turn mismatch"):
		return codexProblem("STALE", "The active Codex turn changed")
	case strings.Contains(msg, "active turn") || strings.Contains(msg, "in progress") || strings.Contains(msg, "is closing; retry thread/resume"):
		return codexProblem("BUSY", "The Codex thread has active work")
	case strings.Contains(msg, "permission") || strings.Contains(msg, "sandbox"):
		return codexProblem("FORBIDDEN", "Codex refused the workspace permission policy")
	case native.Code == -32600 || native.Code == -32602:
		return codexProblem("INVALID_ARGUMENT", "Codex rejected the request")
	default:
		return codexProblem("ENGINE_UNAVAILABLE", "The Codex app server could not complete the request")
	}
}

type codexWorkspace struct {
	project project
	info    os.FileInfo
}

func openCodexWorkspace(workspace, data, home string) (codexWorkspace, error) {
	absolute, err := filepath.Abs(workspace)
	if err != nil {
		return codexWorkspace{}, err
	}
	path, err := canonical(absolute)
	if err != nil {
		return codexWorkspace{}, codexProblem("INVALID_ARGUMENT", "Select an existing workspace directory")
	}
	if deviceDirsOverlap(path, data) || deviceDirsOverlap(path, home) {
		return codexWorkspace{}, codexProblem("FORBIDDEN", "The workspace grant overlaps private device or Codex data")
	}
	info, err := os.Stat(path)
	if err != nil {
		return codexWorkspace{}, err
	}
	id := "codex-" + digest([]byte(pathKey(path)))[:24]
	return codexWorkspace{project: project{ID: id, Name: filepath.Base(path), Path: path}, info: info}, nil
}

func (w codexWorkspace) resolve(path string) (string, error) {
	root, err := canonical(w.project.Path)
	if err != nil || pathKey(root) != pathKey(w.project.Path) {
		return "", codexProblem("FORBIDDEN", "The granted workspace moved")
	}
	info, err := os.Stat(root)
	if err != nil || !os.SameFile(w.info, info) {
		return "", codexProblem("FORBIDDEN", "The granted workspace was replaced")
	}
	actual, err := canonical(path)
	if err != nil || !inside(root, actual) {
		return "", codexProblem("FORBIDDEN", "The thread is outside the granted workspace")
	}
	return actual, nil
}

func (w codexWorkspace) checkTarget(q rpc) error {
	if (q.Project != "" && q.Project != w.project.ID) || (q.RootID != "" && q.RootID != w.project.ID) {
		return codexProblem("FORBIDDEN", "This device has no grant for the requested workspace")
	}
	if q.params["cwd"] != nil || q.params["rootPath"] != nil {
		return codexProblem("FORBIDDEN", "The Codex workspace is granted on the device")
	}
	_, err := w.resolve(w.project.Path)
	return err
}

type codexThreadState struct {
	writer *codexRPC
	active string
	phase  string
	local  uint64

	history   codexHistoryState
	approvals map[string]*codexApproval
}

type codexBackend struct {
	ctx        context.Context
	supervisor *codexSupervisor
	workspace  codexWorkspace
	ledger     *codexActionLedger
	media      *codexMedia
	push       *codingPushClient
	owner      int64
	version    string

	mu           sync.Mutex
	threads      map[string]*codexThreadState
	revision     uint64
	actionChange chan struct{}
	historyReads historyReads
	events       chan EngineEvent
	done         chan struct{}
	files        bridgeBackend // Reuse the os.Root workspace file validation.
}

var _ EnginePort = (*codexBackend)(nil)

func newCodexBackend(ctx context.Context, s *codexSupervisor, storage *store, workspace codexWorkspace, origin, version string, push *codingPushClient) (*codexBackend, error) {
	owner := storage.deviceOwner()
	binding := origin + "\n" + storage.get("owner") + "\n" + storage.deviceID()
	ledger, err := openCodexLedger(storage.dir, binding)
	if err != nil {
		return nil, err
	}
	media, err := openCodexMedia(storage.dir, binding)
	if err != nil {
		return nil, err
	}
	b := &codexBackend{ctx: ctx, supervisor: s, workspace: workspace, ledger: ledger, media: media, push: push,
		owner: owner, version: version, actionChange: make(chan struct{}), threads: make(map[string]*codexThreadState),
		events: make(chan EngineEvent, 256), done: make(chan struct{})}
	go b.runEvents()
	return b, nil
}

func (b *codexBackend) Descriptor() EngineDescriptor {
	return EngineDescriptor{DeviceKind: codexKind, Engine: codexKind, ModelMode: "engine-config", EngineVersion: b.version,
		HistoryVersion: 2, StructuredErrors: true, Capabilities: codexCapabilities}
}

func (b *codexBackend) require(peer EnginePeer, capability string) error {
	if peer.OwnerID != b.owner || b.owner <= 0 {
		return codexProblem("FORBIDDEN", "This peer does not own the Codex device")
	}
	return peer.require(capability)
}

func (b *codexBackend) Events() <-chan EngineEvent { return b.events }
func (b *codexBackend) Detach(peer EnginePeer)     { b.media.detach(peer) }

// Caller holds b.mu.
func (b *codexBackend) thread(chat string) *codexThreadState {
	s := b.threads[chat]
	if s == nil {
		s = &codexThreadState{phase: "idle", approvals: make(map[string]*codexApproval)}
		b.threads[chat] = s
	}
	return s
}

type codexSession struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Project    string `json:"project"`
	Model      string `json:"model,omitempty"`
	ProviderID string `json:"providerId,omitempty"`
	Updated    int64  `json:"updated"`
	Archived   bool   `json:"archived,omitempty"`
}

func (b *codexBackend) session(t codexThread, archived bool) codexSession {
	return codexSession{ID: t.ID, Title: firstNonEmpty(t.Name, t.Preview, "New conversation"), Project: b.workspace.project.ID,
		Model: t.Model, ProviderID: t.ModelProvider, Updated: t.UpdatedAt * 1000, Archived: archived}
}

var codexOps = map[string]string{
	"state": "", "projects": "workspace.roots", "workspace-roots": "workspace.roots",
	"sessions.list": "sessions.list", "sessions.fork": "sessions.fork", "session.activity": "attention.v1",
	"send": "turn.send", "session.queue": "turn.queue", "session.queueState": "turn.queue", "session.steer": "turn.steer", "chat.stop": "turn.stop",
	"command.decide": "", "ask_user": "approval.ask", "operation.status": "actions.v1",
	"files.list": "files.read", "files.read": "files.read", "git.status": "git.review", "git.diff": "git.review", "git.branches": "git.review",
	"media.upload.begin": "media.upload", "media.upload.chunk": "media.upload", "media.upload.finish": "media.upload", "media.upload.abort": "media.upload",
}

func (b *codexBackend) Call(ctx context.Context, peer EnginePeer, q rpc) (any, error) {
	capability, ok := codexOps[q.Op]
	if !ok {
		return nil, codexProblem("UNSUPPORTED", "Operation unavailable on the Codex engine")
	}
	if err := b.require(peer, capability); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, codexRequestTimeout)
	defer cancel()
	switch q.Op {
	case "operation.status":
		return b.operationStatus(ctx, q.OperationID)
	case "session.activity":
		return b.activity(), nil
	case "send", "session.queue", "session.steer", "chat.stop", "sessions.fork", "command.decide", "ask_user":
		return b.mutate(ctx, peer, q)
	}
	if err := b.workspace.checkTarget(q); err != nil {
		return nil, err
	}
	switch q.Op {
	case "projects":
		pr := b.workspace.project
		return []map[string]any{{"id": pr.ID, "rootId": pr.ID, "name": pr.Name}}, nil
	case "workspace-roots":
		pr := b.workspace.project
		return []map[string]any{{"id": pr.ID, "rootId": pr.ID, "project": pr.ID, "name": pr.Name, "revision": pr.ID}}, nil
	case "files.list", "files.read", "git.status", "git.diff", "git.branches":
		pr := b.workspace.project
		root, err := projectRoot(pr)
		if err != nil {
			return nil, codexProblem("FORBIDDEN", "The granted workspace is unavailable")
		}
		defer root.Close()
		if strings.HasPrefix(q.Op, "git.") {
			return bridgeGit(ctx, root, pr, q)
		}
		return b.files.files(ctx, root, pr, q)
	case "media.upload.begin", "media.upload.chunk", "media.upload.finish", "media.upload.abort":
		return b.media.transfer(peer, q)
	}
	child, err := b.supervisor.child()
	if err != nil {
		return nil, err
	}
	if q.Op == "session.queueState" {
		if _, err := b.readThread(ctx, child.rpc, q.Chat); err != nil {
			return nil, err
		}
		entries, err := b.nativeQueue(ctx, child.rpc, q.Chat)
		if err != nil {
			return nil, codexNativeProblem(err)
		}
		return map[string]any{"items": entries}, nil
	}
	page, cursor, err := b.listSessions(ctx, child.rpc, q)
	if err != nil {
		return nil, err
	}
	if q.Op == "sessions.list" {
		if q.Cursor != "" || q.Limit != 0 {
			return map[string]any{"items": page, "nextCursor": cursor}, nil
		}
		return page, nil
	}
	pr := b.workspace.project
	return map[string]any{"chats": page, "activity": b.activity(), "projects": []map[string]any{{"id": pr.ID, "rootId": pr.ID, "name": pr.Name}},
		"workspaceVersion": 2, "gitReview": slices.Contains(peer.Capabilities, "git.review"), "gitBranches": slices.Contains(peer.Capabilities, "git.review"),
		"chatAttachments": slices.Contains(peer.Capabilities, "media.upload"), "sessionTools": true}, nil
}

func (b *codexBackend) listSessions(ctx context.Context, c *codexRPC, q rpc) ([]codexSession, string, error) {
	archived, _ := q.params["archived"].(bool)
	pageSize := 100
	if q.Limit > 0 {
		pageSize = min(q.Limit, 100)
	}
	items := make([]codexSession, 0)
	cursor := q.Cursor
	for {
		params := map[string]any{"limit": pageSize, "archived": archived,
			"sourceKinds": []string{"cli", "vscode", "exec", "appServer", "unknown"}}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []codexThread
			NextCursor string
		}
		if err := c.call(ctx, "thread/list", params, &page); err != nil {
			return nil, "", codexNativeProblem(err)
		}
		for _, thread := range page.Data {
			if codexID(thread.ID) {
				if _, err := b.workspace.resolve(thread.Cwd); err == nil {
					items = append(items, b.session(thread, archived))
				}
			}
		}
		if page.NextCursor == "" || q.Limit > 0 || q.Cursor != "" {
			return items, page.NextCursor, nil
		}
		if page.NextCursor == cursor {
			return nil, "", errors.New("Codex session cursor did not advance")
		}
		cursor = page.NextCursor
	}
}

func (b *codexBackend) readThread(ctx context.Context, c *codexRPC, chat string) (codexThread, error) {
	if !codexID(chat) {
		return codexThread{}, codexProblem("INVALID_ARGUMENT", "Invalid Codex thread ID")
	}
	var reply struct{ Thread codexThread }
	if err := c.call(ctx, "thread/read", map[string]any{"threadId": chat, "includeTurns": false}, &reply); err != nil {
		return codexThread{}, codexNativeProblem(err)
	}
	if reply.Thread.ID != chat {
		return codexThread{}, errors.New("Codex returned the wrong thread")
	}
	cwd, err := b.workspace.resolve(reply.Thread.Cwd)
	if err != nil {
		return codexThread{}, err
	}
	reply.Thread.Cwd = cwd
	return reply.Thread, nil
}

type codexApprovalPolicy struct {
	Granular struct {
		Sandbox     bool `json:"sandbox_approval"`
		Rules       bool `json:"rules"`
		Skill       bool `json:"skill_approval"`
		Permissions bool `json:"request_permissions"`
		Elicit      bool `json:"mcp_elicitations"`
	} `json:"granular"`
}

func codexHostApproval() codexApprovalPolicy {
	var policy codexApprovalPolicy
	policy.Granular.Rules = true
	return policy
}

func (b *codexBackend) hostPolicy(cwd string) map[string]any {
	return map[string]any{
		"cwd": cwd, "runtimeWorkspaceRoots": []string{b.workspace.project.Path}, "sandbox": "workspace-write",
		"approvalsReviewer": "user", "approvalPolicy": codexHostApproval(),
		"config": map[string]any{"features.default_mode_request_user_input": true, "sandbox_workspace_write": map[string]any{
			"network_access": false, "exclude_tmpdir_env_var": true, "exclude_slash_tmp": true, "writable_roots": []string{},
		}},
	}
}

type codexWriterReply struct {
	Thread                 codexThread
	Cwd, ApprovalsReviewer string
	RuntimeWorkspaceRoots  []string
	ApprovalPolicy         json.RawMessage
	Sandbox                struct {
		Type                                                string
		NetworkAccess, ExcludeTmpdirEnvVar, ExcludeSlashTmp bool
		WritableRoots                                       []string
	}
}

func (b *codexBackend) writerPolicy(reply codexWriterReply, cwd string) bool {
	var approval codexApprovalPolicy
	sandbox := reply.Sandbox
	root := b.workspace.project.Path
	replyCwd, cwdErr := b.workspace.resolve(reply.Cwd)
	threadCwd, threadErr := b.workspace.resolve(reply.Thread.Cwd)
	if !codexID(reply.Thread.ID) || cwdErr != nil || threadErr != nil || pathKey(replyCwd) != pathKey(cwd) || pathKey(threadCwd) != pathKey(cwd) ||
		reply.ApprovalsReviewer != "user" || json.Unmarshal(reply.ApprovalPolicy, &approval) != nil || approval != codexHostApproval() ||
		sandbox.Type != "workspaceWrite" || sandbox.NetworkAccess || !sandbox.ExcludeTmpdirEnvVar || !sandbox.ExcludeSlashTmp ||
		len(reply.RuntimeWorkspaceRoots) != 1 || pathKey(reply.RuntimeWorkspaceRoots[0]) != pathKey(root) {
		return false
	}
	for _, writable := range sandbox.WritableRoots {
		if _, err := b.workspace.resolve(writable); err != nil {
			return false
		}
	}
	return true
}

func (b *codexBackend) writer(ctx context.Context, c *codexRPC, method, cwd, chat, last string) (codexThread, error) {
	params := b.hostPolicy(cwd)
	if chat != "" {
		params["threadId"], params["excludeTurns"] = chat, true
	}
	switch method {
	case "thread/start":
		params["historyMode"] = "paginated"
	case "thread/fork":
		params["lastTurnId"], params["deferGoalContinuation"] = last, true
	}
	var reply codexWriterReply
	for {
		err := c.call(ctx, method, params, &reply)
		if err == nil {
			break
		}
		if method != "thread/resume" || !codexClosing(err) {
			return codexThread{}, err
		}
		// Native explicitly rejected the resume while the prior writer closes.
		// No input has been dispatched and this is safe to attempt again.
		select {
		case <-ctx.Done():
			return codexThread{}, err
		case <-time.After(40 * time.Millisecond):
		}
	}
	if !b.writerPolicy(reply, cwd) || (method == "thread/resume" && chat != reply.Thread.ID) {
		if codexID(reply.Thread.ID) {
			_ = c.call(ctx, "thread/unsubscribe", map[string]string{"threadId": reply.Thread.ID}, nil)
		}
		return codexThread{}, codexProblem("FORBIDDEN", "Codex did not apply the host's workspace permission ceiling")
	}
	b.supervisor.setWriter(c, reply.Thread.ID, 0, true)
	b.mu.Lock()
	b.thread(reply.Thread.ID).writer = c
	b.mu.Unlock()
	return reply.Thread, nil
}

func codexClosing(err error) bool {
	var native *codexNativeError
	return errors.As(err, &native) && native.Code == -32600 && strings.Contains(native.Message, "is closing; retry thread/resume")
}

type codexQueueEntry struct {
	ID                  string `json:"id"`
	ClientUserMessageID string `json:"clientUserMessageId"`
}

func (b *codexBackend) nativeQueue(ctx context.Context, c *codexRPC, chat string) ([]codexQueueEntry, error) {
	var result []codexQueueEntry
	var cursor string
	for {
		params := map[string]any{"threadId": chat, "limit": 64}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []codexQueueEntry
			NextCursor string
		}
		if err := c.call(ctx, "thread/queue/list", params, &page); err != nil {
			return nil, err
		}
		result = append(result, page.Data...)
		if page.NextCursor == "" {
			return result, nil
		}
		if page.NextCursor == cursor {
			return nil, errors.New("Codex queue cursor did not advance")
		}
		cursor = page.NextCursor
	}
}

func codexQueueMatch(entries []codexQueueEntry, id string) (codexQueueEntry, bool) {
	for _, entry := range entries {
		if entry.ClientUserMessageID == id {
			return entry, true
		}
	}
	return codexQueueEntry{}, false
}

func (b *codexBackend) activeTurn(ctx context.Context, c *codexRPC, thread codexThread) (string, error) {
	if thread.Status.Type != "active" {
		return "", nil
	}
	var page struct{ Data []codexTurn }
	err := c.call(ctx, "thread/turns/list", map[string]any{"threadId": thread.ID, "sortDirection": "desc", "limit": 1, "itemsView": "notLoaded"}, &page)
	if err != nil && thread.HistoryMode == "legacy" {
		var result struct{ Thread codexThread }
		err = c.call(ctx, "thread/read", map[string]any{"threadId": thread.ID, "includeTurns": true}, &result)
		page.Data = result.Thread.Turns
	}
	for _, turn := range page.Data {
		if turn.Status == "inProgress" && codexID(turn.ID) {
			return turn.ID, nil
		}
	}
	if err != nil {
		return "", codexNativeProblem(err)
	}
	return "", codexProblem("BUSY", "The active Codex turn has not appeared in history yet")
}

func (b *codexBackend) operationStatus(ctx context.Context, id string) (codexAction, error) {
	if !codexID(id) {
		return codexAction{}, codexProblem("INVALID_ARGUMENT", "Invalid operation ID")
	}
	action := b.ledger.get(id)
	if (action.Status == codexUnknown || action.Status == codexAccepted) && codexInputOperation(action.Op) && action.Chat != "" {
		if unlock, err := b.supervisor.mutation(ctx); err == nil {
			defer unlock()
			if child, err := b.supervisor.child(); err == nil {
				return b.reconcile(ctx, child.rpc, b.ledger.get(id)), nil
			}
		}
	}
	return action, nil
}

func codexInputOperation(op string) bool {
	return op == "send" || op == "session.queue" || op == "session.steer"
}

func (b *codexBackend) reconcile(ctx context.Context, c *codexRPC, action codexAction) codexAction {
	if action.Status == codexResolved || action.Status == codexFailed || action.Chat == "" {
		return action
	}
	thread, err := b.readThread(ctx, c, action.Chat)
	if err != nil {
		return action
	}
	turns, err := codexReadTurns(ctx, c, thread)
	if err == nil {
		for _, turn := range turns {
			for _, item := range turn.Items {
				if item.Type == "userMessage" && item.ClientID == action.OperationID {
					// Native queue acceptance becomes a durable resolution once
					// the client ID can be read from persisted turn history.
					updated, saveErr := b.setAction(action.OperationID, codexResolved, "", turn.ID, "", nil)
					if saveErr == nil {
						if turn.Status != "inProgress" {
							b.media.settle(action.OperationID, action.Media, true)
						}
						return updated
					}
					return action
				}
			}
		}
	}
	if entries, err := b.nativeQueue(ctx, c, action.Chat); err == nil {
		if match, ok := codexQueueMatch(entries, action.OperationID); ok {
			if updated, err := b.setAction(action.OperationID, codexAccepted, "", "", match.ID, nil); err == nil {
				return updated
			}
		}
	}
	return action
}

func (b *codexBackend) setAction(id string, state codexActionState, chat, turn, queue string, problem *engineProblem) (codexAction, error) {
	a, err := b.ledger.update(id, func(a *codexAction) {
		a.Status, a.Problem = state, problem
		if chat != "" {
			a.Chat = chat
		}
		if turn != "" {
			a.TurnID = turn
		}
		if queue != "" {
			a.QueueID = queue
		}
	})
	if err == nil {
		b.mu.Lock()
		close(b.actionChange)
		b.actionChange = make(chan struct{})
		b.mu.Unlock()
	}
	return a, err
}

func (b *codexBackend) waitForStop(ctx context.Context, action codexAction) codexAction {
	for action.Status == codexAccepted {
		b.mu.Lock()
		wake := b.actionChange
		b.mu.Unlock()
		if action = b.ledger.get(action.OperationID); action.Status != codexAccepted {
			break
		}
		select {
		case <-ctx.Done():
			return b.ledger.get(action.OperationID)
		case <-wake:
		}
	}
	return action
}

func (b *codexBackend) mutate(ctx context.Context, p EnginePeer, q rpc) (any, error) {
	if !codexID(q.OperationID) || (q.Chat != "" && !codexID(q.Chat)) {
		return nil, codexProblem("INVALID_ARGUMENT", "A valid operationId and thread ID are required")
	}
	last := firstNonEmpty(q.LastTurnID, q.Turn)
	if q.Op == "chat.stop" && q.ExpectedTurnID == "" {
		q.ExpectedTurnID = q.Turn
	}
	switch q.Op {
	case "send":
		expected, provided := q.params["expectedTurnId"]
		if q.ExpectedTurnID != "" || (q.params != nil && (!provided || expected != nil)) {
			return nil, codexProblem("INVALID_ARGUMENT", "Sending requires expectedTurnId to be null")
		}
	case "session.queue", "session.steer", "chat.stop", "command.decide", "ask_user":
		if !codexID(q.Chat) || !codexID(q.ExpectedTurnID) {
			return nil, codexProblem("INVALID_ARGUMENT", "This operation requires the expected active turn ID")
		}
	case "sessions.fork":
		if !codexID(q.Chat) || !codexID(last) {
			return nil, codexProblem("INVALID_ARGUMENT", "A fork requires the source thread and last turn ID")
		}
	}
	refs, err := b.media.attachments(q)
	if err != nil {
		return nil, err
	}
	if codexInputOperation(q.Op) && ((strings.TrimSpace(q.Text) == "" && len(refs) == 0) || len(q.Text) > 1<<20) {
		return nil, codexProblem("INVALID_ARGUMENT", "Provide a prompt or staged image")
	}
	mediaIDs := make([]string, 0, len(refs))
	attachmentHashes := make([]string, 0, len(refs))
	for _, ref := range refs {
		mediaIDs = append(mediaIDs, ref.ID)
		attachmentHashes = append(attachmentHashes, ref.Hash)
	}
	payload := struct {
		Op, Chat, Project, Root, ExpectedTurn, Last, Text, Decision, Action string
		Allow                                                               bool
		Hashes                                                              []string
		Answers                                                             [][]string
		AnswersByID                                                         map[string][]string
	}{q.Op, q.Chat, q.Project, q.RootID, q.ExpectedTurnID, last, q.Text, q.Decision, q.Action, q.Allow, attachmentHashes, q.Answers, q.AnswersByID}
	fingerprint, err := b.ledger.fingerprint(payload, q.Op == "ask_user" || (q.Op == "command.decide" && q.Text != "") || q.Answers != nil || q.AnswersByID != nil)
	if err != nil {
		return nil, err
	}

	unlock, err := b.supervisor.mutation(ctx)
	if err != nil {
		return nil, err
	}
	action, fresh, err := b.ledger.begin(codexAction{OperationID: q.OperationID, Op: q.Op, Fingerprint: fingerprint,
		Chat: q.Chat, TurnID: q.ExpectedTurnID, Decision: q.Decision, Media: mediaIDs})
	if err != nil {
		unlock()
		return nil, err
	}
	// Once admitted, allow the bounded native exchange to finish even if the browser disappears.
	if fresh {
		dispatch, cancel := context.WithTimeout(b.ctx, codexRequestTimeout)
		action, err = b.dispatchAction(dispatch, p, q, action, refs, last)
		cancel()
	}
	unlock()
	if err != nil {
		return nil, err
	}
	if action.Status == codexFailed && action.Problem != nil {
		return nil, action.Problem
	}
	if q.Op == "chat.stop" {
		action = b.waitForStop(ctx, action)
	}
	return action, nil
}

func (b *codexBackend) failAction(action codexAction, err error) (codexAction, error) {
	problem, ok := engineError(codexNativeProblem(err)).(*engineProblem)
	if !ok {
		problem = codexProblem("ENGINE_UNAVAILABLE", "The Codex request could not be completed")
	}
	a, saveErr := b.setAction(action.OperationID, codexFailed, "", "", "", problem)
	b.media.settle(action.OperationID, action.Media, false)
	return a, saveErr
}

func (b *codexBackend) unknownAction(action codexAction) (codexAction, error) {
	return b.setAction(action.OperationID, codexUnknown, "", "", "", nil)
}

func (b *codexBackend) markDispatch(id string) error {
	_, err := b.setAction(id, codexDispatching, "", "", "", nil)
	return err
}

func (b *codexBackend) dispatchAction(ctx context.Context, p EnginePeer, q rpc, action codexAction, refs []codexUpload, last string) (codexAction, error) {
	if err := b.workspace.checkTarget(q); err != nil {
		return b.failAction(action, err)
	}
	child, err := b.supervisor.child()
	if err != nil {
		return b.failAction(action, err)
	}
	c := child.rpc
	if q.Op == "command.decide" || q.Op == "ask_user" {
		return b.answerApproval(ctx, c, p, q, action)
	}
	var thread codexThread
	if action.Chat != "" {
		thread, err = b.readThread(ctx, c, action.Chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if q.Op != "sessions.fork" {
			if b.supervisor.foreignWriter(thread.ID, 0) {
				return b.failAction(action, &codexNativeError{Code: -32600, Message: "thread already has an active writer"})
			}
			active, err := b.activeTurn(ctx, c, thread)
			if err != nil {
				return b.failAction(action, err)
			}
			if q.Op == "send" && active != "" {
				return b.failAction(action, codexProblem("BUSY", "Send is available when the Codex thread is idle"))
			}
			if q.Op != "send" && active != q.ExpectedTurnID {
				return b.failAction(action, codexProblem("STALE", "The active Codex turn changed"))
			}
		}
	}
	var input []codexInput
	if codexInputOperation(q.Op) {
		if q.Text != "" {
			input = append(input, codexTextInput(q.Text))
		}
		images, err := b.media.claim(action.OperationID, refs)
		if err != nil {
			return b.failAction(action, err)
		}
		input = append(input, images...)
	}
	if err := b.markDispatch(action.OperationID); err != nil {
		return codexAction{}, err
	}
	if q.Op == "sessions.fork" {
		fork, err := b.writer(ctx, c, "thread/fork", thread.Cwd, thread.ID, last)
		if err != nil {
			return b.nativeMutationError(action, err)
		}
		a, err := b.setAction(action.OperationID, codexResolved, fork.ID, "", "", nil)
		b.releaseIdle(ctx, c, fork.ID)
		b.emit(EngineEvent{Name: "state.changed"})
		return a, err
	}
	if thread.ID == "" {
		thread, err = b.writer(ctx, c, "thread/start", b.workspace.project.Path, "", "")
		if err != nil {
			return b.nativeMutationError(action, err)
		}
		action, err = b.setAction(action.OperationID, codexDispatching, thread.ID, "", "", nil)
		if err != nil {
			b.releaseIdle(ctx, c, thread.ID)
			return codexAction{}, err
		}
	} else {
		b.mu.Lock()
		owned := b.thread(thread.ID).writer == c
		b.mu.Unlock()
		if !owned {
			thread, err = b.writer(ctx, c, "thread/resume", thread.Cwd, thread.ID, "")
			if err != nil {
				return b.nativeMutationError(action, err)
			}
		}
	}
	result, err := b.sendAction(ctx, c, q, action, input)
	if result.Status == codexFailed {
		b.releaseIdle(ctx, c, thread.ID)
	}
	return result, err
}

func (b *codexBackend) nativeMutationError(action codexAction, err error) (codexAction, error) {
	var native *codexNativeError
	var problem *engineProblem
	if errors.As(err, &native) || errors.As(err, &problem) {
		return b.failAction(action, err)
	}
	return b.unknownAction(action)
}

func (b *codexBackend) sendAction(ctx context.Context, c *codexRPC, q rpc, action codexAction, input []codexInput) (codexAction, error) {
	chat := action.Chat
	params := map[string]any{"threadId": chat, "input": input, "clientUserMessageId": action.OperationID}
	switch q.Op {
	case "chat.stop":
		if err := c.call(ctx, "turn/interrupt", map[string]string{"threadId": chat, "turnId": q.ExpectedTurnID}, nil); err != nil {
			return b.nativeMutationError(action, err)
		}
		return b.setAction(action.OperationID, codexAccepted, "", q.ExpectedTurnID, "", nil)
	case "session.steer":
		params["expectedTurnId"] = q.ExpectedTurnID
		var reply struct{ TurnID string }
		if err := c.call(ctx, "turn/steer", params, &reply); err != nil {
			return b.nativeMutationError(action, err)
		}
		return b.setAction(action.OperationID, codexAccepted, "", firstNonEmpty(reply.TurnID, q.ExpectedTurnID), "", nil)
	}
	if q.Op == "send" {
		thread, err := b.readThread(ctx, c, chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if thread.Status.Type == "active" {
			return b.failAction(action, codexProblem("BUSY", "Send is available when the Codex thread is idle"))
		}
		queued, err := b.nativeQueue(ctx, c, chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if len(queued) != 0 {
			return b.failAction(action, codexProblem("BUSY", "The Codex thread has queued work"))
		}
	}
	var addition struct{ QueuedSubmission codexQueueEntry }
	if err := c.call(ctx, "thread/queue/add", params, &addition); err != nil {
		return b.nativeMutationError(action, err)
	}
	entry := addition.QueuedSubmission
	if !codexID(entry.ID) || entry.ClientUserMessageID != action.OperationID {
		return b.unknownAction(action)
	}
	action, err := b.setAction(action.OperationID, codexAccepted, "", "", entry.ID, nil)
	if err != nil || q.Op == "session.queue" {
		return action, err
	}
	var started struct{ Turn codexTurn }
	err = c.call(ctx, "thread/queue/start", map[string]string{"threadId": chat, "queuedSubmissionId": entry.ID}, &started)
	if err == nil && codexID(started.Turn.ID) {
		return b.setAction(action.OperationID, codexAccepted, "", started.Turn.ID, "", nil)
	}
	// 0.174.0 can consume an idle entry as soon as queue/add returns.
	// Require evidence of that same entry before believing an ambiguous reply.
	action, saveErr := b.unknownAction(action)
	if saveErr != nil {
		return action, saveErr
	}
	return b.reconcile(ctx, c, action), nil
}

func (b *codexBackend) releaseIdle(ctx context.Context, c *codexRPC, chat string) {
	b.mu.Lock()
	s := b.thread(chat)
	held := s.writer == c && len(s.approvals) == 0
	b.mu.Unlock()
	if !held {
		return
	}
	thread, err := b.readThread(ctx, c, chat)
	if err != nil || thread.Status.Type == "active" {
		return
	}
	queued, err := b.nativeQueue(ctx, c, chat)
	if err != nil || len(queued) != 0 {
		return
	}
	var result struct{ Status string }
	if err := c.call(ctx, "thread/unsubscribe", map[string]string{"threadId": chat}, &result); err != nil {
		return
	}
	if result.Status == "unsubscribed" || result.Status == "notSubscribed" || result.Status == "notLoaded" {
		b.supervisor.setWriter(c, chat, 0, false)
		b.mu.Lock()
		if s.writer == c {
			s.writer = nil
		}
		b.mu.Unlock()
	}
}

func (b *codexBackend) emit(event EngineEvent) {
	select {
	case b.events <- event:
	case <-b.ctx.Done():
	default:
		// A snapshot repairs any dropped event without forwarding partial history.
		select {
		case <-b.events:
		default:
		}
		select {
		case b.events <- EngineEvent{Name: "invalidate"}:
		default:
		}
	}
}

func (b *codexBackend) persist(a codexAction, state codexActionState, turn string) {
	if _, err := b.setAction(a.OperationID, state, "", turn, "", nil); err != nil {
		log.Printf("Codex action status could not be persisted")
		return
	}
	if state == codexResolved {
		b.media.settle(a.OperationID, a.Media, true)
	}
}
