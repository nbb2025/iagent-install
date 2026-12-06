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
}

type bridgeBackend struct {
	agent          *agent
	ipc            *bridgeIPC
	capabilities   []string
	workspaces     workspaces
	deviceSequence int64 // Owned by the IPC reader.
}

func newBridgeBackend(a *agent, ipc *bridgeIPC, capabilities []string) *bridgeBackend {
	return &bridgeBackend{agent: a, ipc: ipc, capabilities: bridgeIntersection(capabilities, nil)}
}

func (b *bridgeBackend) port() peerPort {
	return peerPort{authorize: b.authorize, call: b.call, history: b.latestHistory, bridge: true}
}

func bridgeMetadata(value map[string]any, capabilities []string) {
	value["deviceKind"] = desktopKind
	value["engine"] = desktopKind
	value["bridgeVersion"] = companionVersion()
	value["bridgeProtocol"] = bridgeProtocol
	value["capabilities"] = capabilities
	value["modelMode"] = "desktop-config"
}

// The transport calls authorize with the authenticated peer's authMu held.
func (b *bridgeBackend) authorize(p *peer, q rpc, reply map[string]any) error {
	if q.BridgeProtocol != nil && *q.BridgeProtocol != bridgeProtocol {
		return &bridgeProblem{Code: "UNSUPPORTED", Message: "The companion supports bridge protocol 1",
			BridgeProtocol: bridgeProtocol, BridgeVersion: companionVersion()}
	}
	if _, provided := q.params["clientCapabilities"]; provided && q.ClientCapabilities == nil {
		q.ClientCapabilities = []string{}
	}
	p.capabilities = bridgeIntersection(b.capabilities, q.ClientCapabilities)
	bridgeMetadata(reply, p.capabilities)
	return nil
}

func (p *peer) bridgeIdentity(capability string) (bridgePeerIdentity, []string, error) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	if p.user <= 0 || p.user != p.a.owner {
		return bridgePeerIdentity{}, nil, newBridgeError("FORBIDDEN", "The peer is not authorized for this device")
	}
	if capability != "" && !slices.Contains(p.capabilities, capability) {
		return bridgePeerIdentity{}, nil, newBridgeError("UNSUPPORTED", "This peer did not negotiate "+capability)
	}
	return bridgePeerIdentity{OwnerID: p.user, PeerID: p.id}, p.capabilities, nil
}

func bridgeParams(q rpc) map[string]any {
	params := maps.Clone(q.params)
	if params == nil {
		params = make(map[string]any)
	}
	for _, key := range []string{"id", "op", "token", "authorization", "peer", "peerId", "ownerId", "generation", "rootPath"} {
		delete(params, key)
	}
	return params
}

func (b *bridgeBackend) call(p *peer, q rpc, _ string) (any, error) {
	op, ok := bridgeOperations[q.Op]
	if !ok {
		return nil, newBridgeError("UNSUPPORTED", "Operation unsupported by the PI-Desktop bridge")
	}
	// The older approval wire uses command.decide for questions as well.
	// Explicit question answers use approval.ask, independently of tool approvals.
	_, answersProvided := q.params["answers"]
	if q.Op == "command.decide" && (answersProvided || q.Answers != nil || q.params["kind"] == "question" || q.Text != "") {
		op.capability = "approval.ask"
	}
	peer, capabilities, err := p.bridgeIdentity(op.capability)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(p.ctx, bridgeRequestTimeout)
	defer cancel()
	if op.rootAccess != "" {
		return b.workspace(ctx, peer, q, op.rootAccess)
	}
	params := bridgeParams(q)
	switch q.Op {
	case "history.watch", "history.check", "history.page":
		return b.history(ctx, p, peer, q)
	case "choose", "send":
		params["modelMode"] = "desktop-config"
	case "session.steer":
		if !bridgeIdentifier(q.ExpectedTurnID) {
			return nil, newBridgeError("INVALID_ARGUMENT", "Steering requires expectedTurnId")
		}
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
		bridgeMetadata(state, capabilities)
		state["historyIntegrity"] = 2
		state["historyUpdates"] = slices.Contains(capabilities, "history.v2")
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

func (b *bridgeBackend) history(ctx context.Context, p *peer, peer bridgePeerIdentity, q rpc) (any, error) {
	if !bridgeIdentifier(q.Chat) || (q.Op != "history.page" && !bridgeIdentifier(q.Subscription)) ||
		(q.Op == "history.page" && q.Before <= 0) {
		return nil, newBridgeError("INVALID_ARGUMENT", "Invalid history cursor or subscription")
	}
	if q.HistoryDigestVersion != 0 && q.HistoryDigestVersion != 2 {
		return nil, newBridgeError("UNSUPPORTED", "The companion requires history digest version 2")
	}
	params := map[string]any{"chat": q.Chat, "digestVersion": 2}
	if q.Op == "history.page" {
		params["before"] = q.Before
	} else {
		params["subscription"] = q.Subscription
	}
	if q.Op == "history.watch" {
		p.mu.Lock()
		p.history = nil
		p.mu.Unlock()
	}
	raw, err := b.ipc.call(ctx, peer, q.Op, params)
	if err != nil {
		return nil, err
	}
	if q.Op == "history.check" {
		var check struct{ Reset bool }
		if err := json.Unmarshal(raw, &check); err != nil {
			return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history check")
		}
		reply := p.checkHistory(q.Chat, q.Subscription)
		if check.Reset {
			p.mu.Lock()
			if view := p.history; view != nil && view.chat == q.Chat && view.subscription == q.Subscription {
				p.history = nil
			}
			p.mu.Unlock()
			reply = map[string]any{"subscription": q.Subscription, "reset": true}
		}
		reply["digestVersion"] = 2
		return reply, nil
	}
	page, err := bridgeHistoryPage(raw)
	if err != nil {
		return nil, err
	}
	hash := page.digest()
	if q.Op == "history.watch" {
		return historyWatchResponse{Subscription: q.Subscription, History: page, Digest: hash}, nil
	}
	return map[string]any{"history": page, "digest": hash}, nil
}

func (b *bridgeBackend) latestHistory(p *peer, chat string) (historySnapshot, error) {
	identity, _, err := p.bridgeIdentity("history.v2")
	if err != nil {
		return historySnapshot{}, err
	}
	ctx, cancel := context.WithTimeout(p.ctx, bridgeRequestTimeout)
	defer cancel()
	raw, err := b.ipc.call(ctx, identity, "history.page", map[string]any{"chat": chat, "before": 0, "digestVersion": 2})
	if err != nil {
		return historySnapshot{}, err
	}
	return bridgeHistoryPage(raw)
}

type bridgePeerEvent struct {
	name  string
	value json.RawMessage
}

var bridgeEvents = map[string]string{
	"state.changed": "", "session.activity": "sessions.list", "fs": "files.read",
	"history.changed": "history.v2", "history.update": "history.v2", "history.reset": "history.v2",
	"turn.timing": "turn.send", "command.receipt": "approval.tool", "approval.receipt": "approval.tool",
	"ask_user": "approval.ask", "chat.delta": "turn.send", "invalidate": "",
}

func (b *bridgeBackend) event(event bridgeEvent) {
	id, targeted := strings.CutPrefix(event.Stream, "peer:")
	if event.Stream != "device" && (!targeted || id == "") {
		return
	}
	b.agent.mu.Lock()
	defer b.agent.mu.Unlock()
	sequence := &b.deviceSequence
	if targeted {
		p := b.agent.peers[id]
		if p == nil {
			return
		}
		sequence = &p.bridgeSequence
	}
	prior := *sequence
	if event.Seq <= prior {
		return
	}
	*sequence = event.Seq
	_, known := bridgeEvents[event.Event]
	for peerID, p := range b.agent.peers {
		if targeted && id != peerID {
			continue
		}
		if prior != 0 && event.Seq != prior+1 {
			p.queueBridgeEvent(bridgePeerEvent{name: "invalidate"})
		}
		if known {
			p.queueBridgeEvent(bridgePeerEvent{name: event.Event, value: event.Value})
		}
	}
}

func (p *peer) queueBridgeEvent(event bridgePeerEvent) {
	select {
	case p.bridgeEvents <- event:
	default:
		select {
		case p.missed <- struct{}{}:
		default:
		}
	}
}

func (p *peer) deliverBridgeEvent(event bridgePeerEvent) {
	if _, _, err := p.bridgeIdentity(bridgeEvents[event.name]); err != nil || p.revalidate() != nil {
		return
	}
	p.mu.Lock()
	route, view := p.active, p.history
	p.mu.Unlock()
	if route == "" {
		return
	}
	if event.name == "invalidate" {
		if view != nil {
			p.resetHistoryWatch(route, view)
		}
		_ = p.send(route, map[string]string{"event": "invalidate"})
		return
	}
	value, err := decodeBridgeValue(event.value)
	if err != nil {
		return
	}
	payload, ok := value.(map[string]any)
	if !ok {
		payload = make(map[string]any)
	}
	switch event.name {
	case "history.changed", "history.update", "history.reset":
		if view == nil {
			return // The initial watch queues a refresh after its response.
		}
		if chat, _ := payload["chat"].(string); chat != "" && chat != view.chat {
			return
		}
		if subscription, _ := payload["subscription"].(string); subscription != "" && subscription != view.subscription {
			return
		}
		if event.name == "history.reset" {
			p.resetHistoryWatch(route, view)
		} else {
			p.queueUpdate()
		}
	default:
		payload["event"] = event.name
		if err := p.send(route, payload); err != nil && errors.Is(err, errWireLimit) {
			p.queueBridgeEvent(bridgePeerEvent{name: "invalidate"})
		}
	}
}

type bridgeRoot struct {
	Path       string          `json:"rootPath"`
	ID         string          `json:"rootId"`
	Revision   json.RawMessage `json:"revision"`
	Generation string          `json:"generation"`
}

func (b *bridgeBackend) workspace(ctx context.Context, peer bridgePeerIdentity, q rpc, access string) (any, error) {
	if !bridgeIdentifier(q.Project) || (q.RootID != "" && !bridgeIdentifier(q.RootID)) {
		return nil, newBridgeError("INVALID_ARGUMENT", "Invalid workspace project or root")
	}
	params := map[string]any{"project": q.Project, "access": access}
	if q.RootID != "" {
		params["rootId"] = q.RootID
	}
	raw, err := b.ipc.call(ctx, peer, "workspace.resolveRoot", params)
	if err != nil {
		return nil, err
	}
	var grant bridgeRoot
	if json.Unmarshal(raw, &grant) != nil {
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop workspace authorization")
	}
	if grant.Generation != b.ipc.generation || (q.RootID != "" && grant.ID != q.RootID) {
		return nil, newBridgeError("STALE", "The workspace authorization has changed")
	}
	if grant.Path == "" || !bridgeIdentifier(grant.ID) || len(grant.Revision) == 0 || bytes.Equal(grant.Revision, []byte("null")) {
		return nil, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop workspace authorization")
	}

	unlock, err := b.agent.lockGit(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	path, err := canonical(grant.Path)
	if err != nil || pathKey(path) != pathKey(grant.Path) {
		return nil, newBridgeError("FORBIDDEN", "The authorized workspace is unavailable")
	}
	project := project{ID: q.Project, Path: path}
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
		data, _ := json.Marshal(map[string]string{"project": q.Project, "rootId": grant.ID, "path": q.Path})
		b.agent.mu.Lock()
		for _, p := range b.agent.peers {
			p.queueBridgeEvent(bridgePeerEvent{name: "fs", value: data})
		}
		b.agent.mu.Unlock()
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
