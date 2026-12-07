package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	bridgeRequestTimeout = 15 * time.Second
	bridgeImageChunk     = 512 << 10
	bridgeImageMax       = 16 << 20
)

var bridgeV1Capabilities = []string{
	"sessions.list", "sessions.organize", "history.v2", "turn.send", "turn.queue", "turn.steer",
	"turn.stop", "approval.tool", "approval.ask", "workspace.roots", "files.read", "files.write",
	"git.review", "git.write", "media.generated", "media.upload", "model.desktop-config",
	"terminal.pty", "subagents.v1",
}

func bridgeIntersection(main, web []string) []string {
	result := make([]string, 0, len(bridgeV1Capabilities))
	for _, capability := range bridgeV1Capabilities {
		if slices.Contains(main, capability) && (web == nil || slices.Contains(web, capability)) {
			result = append(result, capability)
		}
	}
	return result
}

type bridgeOperation struct {
	capability string
	rootAccess string
}

var bridgeOperations = map[string]bridgeOperation{
	"state": {}, "projects": {},
	"workspace-roots":     {capability: "workspace.roots"},
	"sessions.list":       {capability: "sessions.list"},
	"sessions.create":     {capability: "sessions.organize"},
	"sessions.rename":     {capability: "sessions.organize"},
	"sessions.archive":    {capability: "sessions.organize"},
	"sessions.restore":    {capability: "sessions.organize"},
	"sessions.delete":     {capability: "sessions.organize"},
	"history.watch":       {capability: "history.v2"},
	"history.page":        {capability: "history.v2"},
	"history.check":       {capability: "history.v2"},
	"send":                {capability: "turn.send"},
	"choose":              {capability: "model.desktop-config"},
	"session.queue":       {capability: "turn.queue"},
	"session.steer":       {capability: "turn.steer"},
	"chat.stop":           {capability: "turn.stop"},
	"subagents.snapshot":  {capability: "subagents.v1"},
	"subagents.trace":     {capability: "subagents.v1"},
	"subagents.stop":      {capability: "subagents.v1"},
	"command.decide":      {capability: "approval.tool"},
	"ask_user":            {capability: "approval.ask"},
	"chat.generatedImage": {capability: "media.generated"},
	"media.upload.begin":  {capability: "media.upload"},
	"media.upload.chunk":  {capability: "media.upload"},
	"media.upload.finish": {capability: "media.upload"},
	"media.upload.abort":  {capability: "media.upload"},
	"files.list":          {"files.read", "read"},
	"files.read":          {"files.read", "read"},
	"files.write":         {"files.write", "write"},
	"files.mkdir":         {"files.write", "write"},
	"files.rename":        {"files.write", "write"},
	"files.remove":        {"files.write", "write"},
	"git.status":          {"git.review", "git-read"},
	"git.diff":            {"git.review", "git-read"},
	"git.branches":        {"git.review", "git-read"},
	"git.stage":           {"git.write", "git-write"},
	"git.unstage":         {"git.write", "git-write"},
	"git.commit":          {"git.write", "git-write"},
	"terminal.list":       {capability: "terminal.pty"},
	"terminal.open":       {capability: "terminal.pty", rootAccess: "write"},
	"terminal.attach":     {capability: "terminal.pty", rootAccess: "write"},
	"terminal.read":       {capability: "terminal.pty", rootAccess: "write"},
	"terminal.input":      {capability: "terminal.pty", rootAccess: "write"},
	"terminal.resize":     {capability: "terminal.pty", rootAccess: "write"},
	"terminal.close":      {capability: "terminal.pty", rootAccess: "write"},
}

type bridgeBackend struct {
	agent        *agent
	ipc          *bridgeIPC
	capabilities []string
	workspaces   workspaces
	events       chan EngineEvent
	eventMu      sync.Mutex
	sequences    map[string]int64
}

func newBridgeBackend(a *agent, ipc *bridgeIPC, capabilities []string) *bridgeBackend {
	return &bridgeBackend{agent: a, ipc: ipc, capabilities: bridgeIntersection(capabilities, nil),
		events: make(chan EngineEvent, 64), sequences: make(map[string]int64)}
}

func (b *bridgeBackend) Descriptor() EngineDescriptor {
	return EngineDescriptor{DeviceKind: desktopKind, Engine: desktopKind, BridgeProtocol: bridgeProtocol,
		BridgeVersion: companionVersion(), Capabilities: b.capabilities, ModelMode: "desktop-config", HistoryVersion: 2, StructuredErrors: true}
}

func (b *bridgeBackend) Detach(peer EnginePeer) {
	peer.transport.detachTerminals()
	// A replacement transport can already have queued events for this peer ID.
	b.agent.mu.Lock()
	defer b.agent.mu.Unlock()
	if b.agent.peers[peer.PeerID] == nil {
		b.eventMu.Lock()
		delete(b.sequences, "peer:"+peer.PeerID)
		b.eventMu.Unlock()
	}
}

func (b *bridgeBackend) Events() <-chan EngineEvent { return b.events }

func bridgeParams(q rpc) map[string]any {
	params := maps.Clone(q.params)
	if params == nil {
		params = make(map[string]any)
	}
	for _, key := range []string{"id", "op", "token", "authorization", "peer", "peerId", "ownerId", "generation", "rootPath"} {
		delete(params, key)
	}
	if q.Op == "choose" {
		if q.ProviderID != "" {
			params["providerId"] = q.ProviderID
		}
		if model := firstNonEmpty(q.Model, q.ModelID); model != "" {
			params["model"] = model
		}
		if q.ModelID != "" {
			params["modelId"] = q.ModelID
		}
	}
	return params
}

func (b *bridgeBackend) Call(ctx context.Context, p EnginePeer, q rpc) (any, error) {
	op, ok := bridgeOperations[q.Op]
	if !ok {
		return nil, newBridgeError("UNSUPPORTED", "Operation unsupported by the PI-Desktop bridge")
	}
	// The older approval wire uses command.decide for questions as well.
	// Explicit question answers use approval.ask, independently of tool approvals.
	_, answersProvided := q.params["answers"]
	_, namedAnswersProvided := q.params["answersById"]
	if q.Op == "command.decide" && (answersProvided || namedAnswersProvided || q.Answers != nil || q.params["kind"] == "question" || q.Text != "") {
		op.capability = "approval.ask"
	}
	if err := p.require(op.capability); err != nil {
		return nil, err
	}
	peer := bridgePeerIdentity{OwnerID: p.OwnerID, PeerID: p.PeerID}
	ctx, cancel := context.WithTimeout(ctx, bridgeRequestTimeout)
	defer cancel()
	switch {
	case q.Op == "terminal.list":
		return b.agent.listTerminals(), nil
	case q.Op == "terminal.close" && q.Project == "":
		return nil, p.transport.closeTerminal(q)
	case op.capability == "terminal.pty":
		root, err := b.workspaceRoot(ctx, peer, q.Project, q.RootID, op.rootAccess)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return p.transport.terminalRPC(q, project{ID: q.Project, Name: root.Name, Path: root.Path})
	case op.rootAccess != "":
		return b.workspace(ctx, peer, q, op.rootAccess)
	}
	params := bridgeParams(q)
	switch q.Op {
	case "choose", "send":
		params["modelMode"] = "desktop-config"
	case "session.steer":
		if !bridgeIdentifier(q.ExpectedTurnID) {
			return nil, newBridgeError("INVALID_ARGUMENT", "Steering requires expectedTurnId")
		}
	case "subagents.snapshot", "subagents.trace", "subagents.stop":
		if !bridgeIdentifier(q.Chat) {
			return nil, newBridgeError("INVALID_ARGUMENT", "Subagent requests require a valid chat")
		}
		child, provided := params["childId"]
		if q.Op == "subagents.trace" || (q.Op == "subagents.stop" && provided) {
			if id, ok := child.(string); !ok || !bridgeIdentifier(id) {
				return nil, newBridgeError("INVALID_ARGUMENT", "Subagent requests require a valid childId")
			}
		}
		params["chat"] = q.Chat
	case "chat.generatedImage":
		return b.generatedImage(ctx, peer, q)
	}
	raw, err := b.ipc.call(ctx, peer, q.Op, params)
	if err != nil {
		return nil, err
	}
	value, err := decodeBridgeValue(raw)
	if err != nil {
		return nil, err
	}
	if q.Op == "state" {
		state, ok := value.(map[string]any)
		if !ok {
			return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop state")
		}
		if slices.Contains(p.Capabilities, "terminal.pty") {
			state["terminalList"] = true
			state["terminalCommands"] = true
		}
	}
	return value, nil
}

func decodeBridgeValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop response")
	}
	return bridgeWireValue(value)
}

// MessagePack preserves numeric types. The JSON decoder's json.Number would
// otherwise encode as a string, including session sequence and revision IDs.
func bridgeWireValue(value any) (any, error) {
	switch value := value.(type) {
	case json.Number:
		if number, err := value.Int64(); err == nil {
			return number, nil
		}
		if number, err := strconv.ParseUint(string(value), 10, 64); err == nil {
			return number, nil
		}
		if number, err := value.Float64(); err == nil {
			return number, nil
		}
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid number in desktop response")
	case map[string]any:
		delete(value, "rootPath")
		for key, entry := range value {
			converted, err := bridgeWireValue(entry)
			if err != nil {
				return nil, err
			}
			value[key] = converted
		}
	case []any:
		for index, entry := range value {
			converted, err := bridgeWireValue(entry)
			if err != nil {
				return nil, err
			}
			value[index] = converted
		}
	}
	return value, nil
}

type bridgeImage struct {
	Name       string `json:"name"`
	MIMEType   string `json:"mimeType"`
	Bytes      int64  `json:"bytes"`
	Data       string `json:"data"`
	Offset     int64  `json:"offset"`
	ChunkBytes int64  `json:"chunkBytes"`
	EOF        bool   `json:"eof"`
	PreviewURL string `json:"previewUrl"`
}

func (b *bridgeBackend) generatedImage(ctx context.Context, peer bridgePeerIdentity, q rpc) (any, error) {
	if q.Chat == "" || q.Path == "" || q.Offset < 0 || q.Offset > bridgeImageMax || q.Limit < 0 {
		return nil, newBridgeError("INVALID_ARGUMENT", "Invalid generated image range or identity")
	}
	limit := bridgeImageChunk
	if q.Limit != 0 {
		limit = min(limit, q.Limit)
	}
	params := map[string]any{"chat": q.Chat, "path": q.Path, "offset": q.Offset, "limit": limit}
	raw, err := b.ipc.call(ctx, peer, q.Op, params)
	if err != nil {
		return nil, err
	}
	var image bridgeImage
	if json.Unmarshal(raw, &image) != nil || image.Name == "" || image.MIMEType == "" ||
		image.Bytes <= 0 || image.Bytes > bridgeImageMax || image.Offset != q.Offset || image.Offset > image.Bytes ||
		image.ChunkBytes < 0 || image.ChunkBytes > int64(limit) ||
		image.ChunkBytes > image.Bytes-image.Offset || image.EOF != (image.Offset+image.ChunkBytes == image.Bytes) ||
		(!image.EOF && image.ChunkBytes == 0) || len(image.Data) != base64.StdEncoding.EncodedLen(int(image.ChunkBytes)) {
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid generated image chunk")
	}
	if data, err := base64.StdEncoding.Strict().DecodeString(image.Data); err != nil || int64(len(data)) != image.ChunkBytes {
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid generated image data")
	}
	return image, nil
}

// Preserve the Desktop IPC watch/check handshake while sharing the wire watch.
func (b *bridgeBackend) historyControl(ctx context.Context, p EnginePeer, q rpc) (historySnapshot, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, bridgeRequestTimeout)
	defer cancel()
	identity := bridgePeerIdentity{OwnerID: p.OwnerID, PeerID: p.PeerID}
	raw, err := b.ipc.call(ctx, identity, q.Op, map[string]any{"chat": q.Chat, "digestVersion": 2, "subscription": q.Subscription})
	if err != nil {
		return historySnapshot{}, false, err
	}
	if q.Op == "history.check" {
		var check struct{ Reset bool }
		if err := json.Unmarshal(raw, &check); err != nil {
			return historySnapshot{}, false, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history check")
		}
		return historySnapshot{}, check.Reset, nil
	}
	page, err := bridgeHistoryPage(raw)
	return page, false, err
}

func (b *bridgeBackend) History(ctx context.Context, p EnginePeer, chat string, before int64) (historySnapshot, error) {
	if err := p.require("history.v2"); err != nil {
		return historySnapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, bridgeRequestTimeout)
	defer cancel()
	raw, err := b.ipc.call(ctx, bridgePeerIdentity{OwnerID: p.OwnerID, PeerID: p.PeerID}, "history.page",
		map[string]any{"chat": chat, "before": before, "digestVersion": 2})
	if err != nil {
		return historySnapshot{}, err
	}
	return bridgeHistoryPage(raw)
}

var bridgeEvents = map[string]string{
	"state.changed": "", "session.activity": "sessions.list", "fs": "files.read",
	"history.changed": "history.v2", "history.update": "history.v2", "history.reset": "history.v2",
	"turn.timing": "turn.send", "command.receipt": "approval.tool", "approval.receipt": "approval.tool",
	"ask_user": "approval.ask", "chat.delta": "turn.send", "subagents.changed": "subagents.v1", "invalidate": "",
}

func (b *bridgeBackend) emit(e EngineEvent) {
	select {
	case b.events <- e:
	case <-b.agent.ctx.Done():
	}
}

func (b *bridgeBackend) event(event bridgeEvent) {
	id, targeted := strings.CutPrefix(event.Stream, "peer:")
	if event.Stream != "device" && (!targeted || id == "") {
		return
	}
	b.agent.mu.Lock()
	if targeted && b.agent.peers[id] == nil {
		b.agent.mu.Unlock()
		return
	}
	b.eventMu.Lock()
	prior := b.sequences[event.Stream]
	if event.Seq > prior {
		b.sequences[event.Stream] = event.Seq
	}
	b.eventMu.Unlock()
	b.agent.mu.Unlock()
	if event.Seq <= prior {
		return
	}
	if prior != 0 && event.Seq != prior+1 {
		b.emit(EngineEvent{Name: "invalidate", PeerID: id})
	}
	if capability, known := bridgeEvents[event.Event]; known {
		value, err := decodeBridgeValue(event.Value)
		if err == nil {
			payload, _ := value.(map[string]any)
			b.emit(EngineEvent{Name: event.Event, PeerID: id, Capability: capability, Value: payload})
		}
	}
}

type bridgeRoot struct {
	Path       string          `json:"rootPath"`
	ID         string          `json:"rootId"`
	Name       string          `json:"name,omitempty"`
	Writable   *bool           `json:"writable,omitempty"`
	Revision   json.RawMessage `json:"revision"`
	Generation string          `json:"generation"`
}

func (b *bridgeBackend) workspaceRoot(ctx context.Context, peer bridgePeerIdentity, projectID, rootID, access string) (bridgeRoot, error) {
	if !bridgeIdentifier(projectID) || (rootID != "" && !bridgeIdentifier(rootID)) {
		return bridgeRoot{}, newBridgeError("INVALID_ARGUMENT", "Invalid workspace project or root")
	}
	// Main resolves the project's primary root when rootId is omitted.
	params := map[string]any{"project": projectID, "access": access}
	if rootID != "" {
		params["rootId"] = rootID
	}
	raw, err := b.ipc.call(ctx, peer, "workspace.resolveRoot", params)
	if err != nil {
		return bridgeRoot{}, err
	}
	var grant bridgeRoot
	if json.Unmarshal(raw, &grant) != nil {
		return bridgeRoot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop workspace authorization")
	}
	if grant.Generation != b.ipc.generation || (rootID != "" && grant.ID != rootID) {
		return bridgeRoot{}, newBridgeError("STALE", "The workspace authorization has changed")
	}
	if grant.Path == "" || !bridgeIdentifier(grant.ID) || len(grant.Revision) == 0 || bytes.Equal(grant.Revision, []byte("null")) {
		return bridgeRoot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop workspace authorization")
	}
	if (access == "write" || access == "git-write") && grant.Writable != nil && !*grant.Writable {
		return bridgeRoot{}, newBridgeError("FORBIDDEN", "The workspace root is read-only")
	}
	path, err := canonical(grant.Path)
	if err != nil || pathKey(path) != pathKey(grant.Path) {
		return bridgeRoot{}, newBridgeError("FORBIDDEN", "The authorized workspace is unavailable")
	}
	grant.Path = path
	grant.Name = firstNonEmpty(grant.Name, filepath.Base(path))
	return grant, nil
}

func (b *bridgeBackend) workspace(ctx context.Context, peer bridgePeerIdentity, q rpc, access string) (any, error) {
	grant, err := b.workspaceRoot(ctx, peer, q.Project, q.RootID, access)
	if err != nil {
		return nil, err
	}

	unlock, err := b.agent.lockGit(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	project := project{ID: q.Project, Path: grant.Path}
	root, err := projectRoot(project)
	if err != nil {
		return nil, newBridgeError("FORBIDDEN", "The authorized workspace moved")
	}
	defer root.Close()
	var value any
	if strings.HasPrefix(access, "git-") {
		value, err = bridgeGit(ctx, root, project, q)
	} else {
		value, err = b.files(ctx, root, project, q)
	}
	if err == nil && (access == "write" || access == "git-write") {
		b.emit(EngineEvent{Name: "fs", Capability: "files.read", Value: map[string]any{"project": q.Project, "rootId": grant.ID, "path": q.Path}})
	}
	return value, err
}

func (b *bridgeBackend) files(ctx context.Context, root *os.Root, pr project, q rpc) (any, error) {
	name, err := bridgeWorkspacePath(root, q.Path, q.Op != "files.list" && q.Op != "files.read")
	if err != nil {
		return nil, err
	}
	if name == "." && q.Op != "files.list" && q.Op != "files.read" {
		return nil, newBridgeError("INVALID_ARGUMENT", "Select a file or directory within the workspace")
	}
	if q.Op == "files.rename" {
		target, err := bridgeWorkspacePath(root, q.Target, true)
		if err != nil {
			return nil, err
		}
		if target == "." {
			return nil, newBridgeError("INVALID_ARGUMENT", "Invalid rename destination")
		}
		q.Target = filepath.ToSlash(target)
	}
	if q.Op == "files.write" && (len(q.Text) > maxFileSize || !utf8.ValidString(q.Text) || strings.ContainsRune(q.Text, 0)) {
		return nil, newBridgeError("INVALID_ARGUMENT", "Only UTF-8 text up to 2 MiB can be written")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := b.workspaces.filesAtRoot(pr, root, q.Op, name, q.Text, q.Version, q.Target)
	if err != nil {
		return nil, bridgeFileError(err)
	}
	if items, ok := value.([]fileItem); ok {
		gitDirs := bridgeWorkspaceGitDirs(root)
		value = slices.DeleteFunc(items, func(item fileItem) bool {
			_, err := bridgeRelativePath(item.Name)
			return err != nil || bridgeGitPathContains(gitDirs, filepath.Join(name, item.Name))
		})
	}
	return value, nil
}

func bridgeFileError(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return newBridgeError("NOT_FOUND", "Workspace item was not found")
	case errors.Is(err, os.ErrExist), errors.Is(err, errFileConflict):
		return newBridgeError("CONFLICT", "Workspace item has changed")
	case errors.Is(err, os.ErrPermission):
		return newBridgeError("FORBIDDEN", "Workspace item is inaccessible")
	case errors.Is(err, errFileText):
		return newBridgeError("INVALID_ARGUMENT", "Only UTF-8 text files up to 2 MiB are supported")
	default:
		return newBridgeError("FORBIDDEN", "The workspace operation could not be completed")
	}
}
