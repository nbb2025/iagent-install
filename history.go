package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

const historyUpdateInterval = 35 * time.Millisecond

type historyReplySource struct {
	Model        string `json:"model,omitempty"`
	GroupID      string `json:"groupId,omitempty"`
	GroupName    string `json:"groupName,omitempty"`
	API          string `json:"api,omitempty"`
	Provider     string `json:"provider,omitempty"`
	DurationMs   *int64 `json:"durationMs,omitempty"`
	InputTokens  *int64 `json:"inputTokens,omitempty"`
	OutputTokens *int64 `json:"outputTokens,omitempty"`
	FinishReason string `json:"finishReason,omitempty"`
	Status       string `json:"status,omitempty"`
	Error        string `json:"error,omitempty"`
}

type historyMessage struct {
	TurnID string              `json:"turnId,omitempty"`
	Seq    int64               `json:"seq"`
	ID     string              `json:"id"`
	Role   string              `json:"role"`
	Text   string              `json:"text"`
	Tool   string              `json:"tool,omitempty"`
	Error  string              `json:"error,omitempty"`
	Status string              `json:"status,omitempty"`
	Source *historyReplySource `json:"source,omitempty"`
}

func (m historyMessage) equal(other historyMessage) bool {
	source, otherSource := m.Source, other.Source
	m.Source, other.Source = nil, nil
	return m == other && reflect.DeepEqual(source, otherSource)
}

type historySnapshot struct {
	DigestVersion int              `json:"digestVersion,omitempty"`
	Messages      []historyMessage `json:"messages"`
	Approvals     []proposal       `json:"approvals"`
	Project       string           `json:"project"`
	Busy          bool             `json:"busy"`
	More          bool             `json:"more"`
	Before        int64            `json:"before,omitempty"`
	generation    uint64
}

type historyWatch struct {
	chat         string
	subscription string
	revision     int
	snapshot     historySnapshot
	checksum     func() string
}

type historyWatchResponse struct {
	Subscription string          `json:"subscription"`
	History      historySnapshot `json:"history"`
	Digest       string          `json:"digest"`
}

type historyMessageUpdate struct {
	Seq      int64           `json:"seq"`
	Message  *historyMessage `json:"message,omitempty"`
	Append   string          `json:"append,omitempty"`
	KeepText bool            `json:"keepText,omitempty"`
}

type historyUpdate struct {
	DigestVersion int                    `json:"digestVersion,omitempty"`
	Event         string                 `json:"event"`
	Subscription  string                 `json:"subscription"`
	Revision      int                    `json:"revision"`
	Digest        string                 `json:"digest,omitempty"`
	Messages      []historyMessageUpdate `json:"messages,omitempty"`
	Removed       []int64                `json:"removed,omitempty"`
	Approvals     *[]proposal            `json:"approvals,omitempty"`
	Project       *string                `json:"project,omitempty"`
	Busy          *bool                  `json:"busy,omitempty"`
	More          *bool                  `json:"more,omitempty"`
	Before        *int64                 `json:"before,omitempty"`
}

// The desktop can attach question or tool details to an approval. Preserve
// them on the wire while hashing the same fields as standalone history.
func (approval proposal) EncodeMsgpack(encoder *msgpack.Encoder) error {
	if approval.bridgeFields != "" {
		fields, err := decodeBridgeValue(json.RawMessage(approval.bridgeFields))
		if err != nil {
			return err
		}
		return encoder.Encode(fields)
	}
	type plainProposal proposal
	return encoder.Encode(plainProposal(approval))
}

func bridgeHistoryPage(raw json.RawMessage) (historySnapshot, error) {
	var envelope struct{ History json.RawMessage }
	if err := decodeBridgeObject(raw, &envelope); err != nil {
		return historySnapshot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history")
	}
	if len(envelope.History) > 0 {
		raw = envelope.History
	}
	var page struct {
		DigestVersion int
		Messages      []historyMessage
		Approvals     []json.RawMessage
		Project       string
		Busy          bool
		More          bool
	}
	if decodeBridgeObject(raw, &page) != nil || page.Messages == nil || (page.DigestVersion != 0 && page.DigestVersion != 2) {
		return historySnapshot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history")
	}
	result := historySnapshot{DigestVersion: 2, Messages: page.Messages, Approvals: make([]proposal, 0, len(page.Approvals)),
		Project: page.Project, Busy: page.Busy, More: page.More}
	var prior int64 = -1
	for _, message := range result.Messages {
		if message.Seq <= prior {
			return historySnapshot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history sequence")
		}
		prior = message.Seq
	}
	for _, raw := range page.Approvals {
		var digestFields struct{ ID, Command, Directory string }
		if err := decodeBridgeObject(raw, &digestFields); err != nil {
			return historySnapshot{}, newBridgeError("DESKTOP_UNAVAILABLE", "Invalid desktop history approval")
		}
		approval := proposal{ID: digestFields.ID, Command: digestFields.Command, Directory: digestFields.Directory}
		fields, err := decodeBridgeValue(raw)
		if err != nil {
			return historySnapshot{}, err
		}
		canonical, err := json.Marshal(fields)
		if err != nil {
			return historySnapshot{}, err
		}
		approval.bridgeFields = string(canonical)
		result.Approvals = append(result.Approvals, approval)
	}
	return result, nil
}

// Length-prefixed UTF-8 fields keep the browser and agent independent of JSON encoding.
func (s historySnapshot) digest() string {
	hash := sha256.New()
	var length [4]byte
	field := func(value string) {
		binary.BigEndian.PutUint32(length[:], uint32(len(value)))
		hash.Write(length[:])
		hash.Write([]byte(value))
	}
	flag := func(value bool) {
		if value {
			field("1")
		} else {
			field("0")
		}
	}
	number := func(value *int64) string {
		if value == nil {
			return ""
		}
		return strconv.FormatInt(*value, 10)
	}
	if s.DigestVersion == 2 {
		field("iagent.history.v2")
	} else {
		field("iagent.history.v1")
	}
	field(s.Project)
	flag(s.Busy)
	flag(s.More)
	field(strconv.Itoa(len(s.Messages)))
	for _, message := range s.Messages {
		field(strconv.FormatInt(message.Seq, 10))
		field(message.ID)
		field(message.Role)
		field(message.Text)
		field(message.Tool)
		field(message.Error)
		field(message.Status)
		if s.DigestVersion == 2 {
			flag(message.Source != nil)
			if source := message.Source; source != nil {
				field(source.Model)
				field(source.GroupID)
				field(source.GroupName)
				field(source.API)
				field(source.Provider)
				field(number(source.DurationMs))
				field(number(source.InputTokens))
				field(number(source.OutputTokens))
				field(source.FinishReason)
				field(source.Status)
				field(source.Error)
			}
		}
	}
	field(strconv.Itoa(len(s.Approvals)))
	for _, approval := range s.Approvals {
		field(approval.ID)
		field(approval.Command)
		field(approval.Directory)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Published revisions are immutable. A busy revision is hashed only if a browser checks it.
func newHistoryWatch(chat, subscription string, revision int, page historySnapshot, digest string) *historyWatch {
	checksum := func() string { return digest }
	if digest == "" {
		checksum = sync.OnceValue(page.digest)
	}
	return &historyWatch{chat: chat, subscription: subscription, revision: revision, snapshot: page, checksum: checksum}
}

func (a *agent) readHistory(ctx context.Context, chat string, before int64) (map[string]any, error) {
	value, err := a.pi.call(ctx, "history", map[string]any{"chat": chat, "before": before})
	if err != nil {
		return nil, err
	}
	data, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("会话记录格式无效")
	}
	data["approvals"] = a.pendingCommands(chat)
	return data, nil
}

func (a *agent) historySnapshot(ctx context.Context, chat string, before int64) (historySnapshot, error) {
	if before == 0 {
		return a.latestHistory.get(ctx, chat, func(readCtx context.Context) (historySnapshot, error) {
			return a.readSnapshot(readCtx, chat, 0)
		})
	}
	return a.readSnapshot(ctx, chat, before)
}

func (a *agent) readSnapshot(ctx context.Context, chat string, before int64) (historySnapshot, error) {
	data, err := a.readHistory(ctx, chat, before)
	if err != nil {
		return historySnapshot{}, err
	}
	messages, ok := data["messages"].([]any)
	if !ok {
		return historySnapshot{}, errors.New("会话消息格式无效")
	}
	snapshot := historySnapshot{Messages: make([]historyMessage, 0, len(messages))}
	snapshot.Approvals, _ = data["approvals"].([]proposal)
	snapshot.Project, _ = data["project"].(string)
	snapshot.Busy, _ = data["busy"].(bool)
	snapshot.More, _ = data["more"].(bool)
	for _, entry := range messages {
		fields, ok := entry.(map[string]any)
		if !ok {
			return historySnapshot{}, errors.New("会话消息格式无效")
		}
		seq, ok := fields["seq"].(float64)
		if !ok || seq < 0 || seq != float64(int64(seq)) {
			return historySnapshot{}, errors.New("会话消息序号无效")
		}
		var message historyMessage
		message.Seq = int64(seq)
		message.ID, _ = fields["id"].(string)
		message.Role, _ = fields["role"].(string)
		message.Text, _ = fields["text"].(string)
		message.Tool, _ = fields["tool"].(string)
		message.Error, _ = fields["error"].(string)
		message.Status, _ = fields["status"].(string)
		if source, ok := fields["source"].(map[string]any); ok && message.Role == "assistant" {
			data, err := json.Marshal(source)
			if err != nil {
				return historySnapshot{}, err
			}
			message.Source = &historyReplySource{}
			if err := json.Unmarshal(data, message.Source); err != nil {
				return historySnapshot{}, err
			}
		}
		snapshot.Messages = append(snapshot.Messages, message)
	}
	return snapshot, nil
}

func (view *historyWatch) update(next historySnapshot) (historyUpdate, bool) {
	update := historyUpdate{Event: "history.update", Subscription: view.subscription, Revision: view.revision + 1}
	prior := view.snapshot
	next.DigestVersion = prior.DigestVersion
	previous := make(map[int64]historyMessage, len(prior.Messages))
	for _, message := range prior.Messages {
		previous[message.Seq] = message
	}
	for _, message := range next.Messages {
		before, exists := previous[message.Seq]
		delete(previous, message.Seq)
		if exists && before.equal(message) {
			continue
		}
		change := historyMessageUpdate{Seq: message.Seq}
		if exists && strings.HasPrefix(message.Text, before.Text) {
			change.Append = message.Text[len(before.Text):]
			before.Text, message.Text = "", ""
			if !before.equal(message) {
				change.Message, change.KeepText = &message, true
			}
		} else {
			change.Message = &message
		}
		update.Messages = append(update.Messages, change)
	}
	for seq := range previous {
		update.Removed = append(update.Removed, seq)
	}
	if !slices.Equal(prior.Approvals, next.Approvals) {
		update.Approvals = &next.Approvals
	}
	if prior.Project != next.Project {
		update.Project = &next.Project
	}
	if prior.Busy != next.Busy {
		update.Busy = &next.Busy
	}
	if prior.More != next.More {
		update.More = &next.More
	}
	if prior.Before != next.Before {
		update.Before = &next.Before
	}
	changed := len(update.Messages) > 0 || len(update.Removed) > 0 ||
		update.Approvals != nil || update.Project != nil || update.Busy != nil || update.More != nil || update.Before != nil
	// Approval text must match the pending command before the browser enables execution.
	if changed && (!next.Busy || len(next.Approvals) > 0) {
		update.Digest = next.digest()
	}
	return update, changed
}

type engineHistoryControl interface {
	historyControl(context.Context, EnginePeer, rpc) (historySnapshot, bool, error)
}

func (p *peer) dispatchHistory(port EnginePort, enginePeer EnginePeer, q rpc) (any, error) {
	descriptor := port.Descriptor()
	watch := q.Op == "history.watch"
	pageRequest := q.Op == "history.page"
	if descriptor.StructuredErrors {
		if err := enginePeer.require("history.v2"); err != nil {
			return nil, err
		}
		if !bridgeIdentifier(q.Chat) || (!pageRequest && !bridgeIdentifier(q.Subscription)) || (pageRequest && q.Before <= 0) {
			return nil, newBridgeError("INVALID_ARGUMENT", "Invalid history cursor or subscription")
		}
		if q.HistoryDigestVersion != 0 && q.HistoryDigestVersion != descriptor.HistoryVersion {
			return nil, newBridgeError("UNSUPPORTED", "The engine requires history digest version 2")
		}
	} else if len(q.Chat) != 36 || (!pageRequest && (q.Subscription == "" || len(q.Subscription) > 100)) || (pageRequest && q.Before <= 0) {
		return nil, errors.New("会话订阅无效")
	}
	if watch {
		p.mu.Lock()
		p.history = nil
		p.viewChat = ""
		p.mu.Unlock()
	}
	var page historySnapshot
	var reset bool
	var err error
	if controls, ok := port.(engineHistoryControl); ok && !pageRequest {
		page, reset, err = controls.historyControl(p.ctx, enginePeer, q)
	} else if q.Op != "history.check" {
		before := int64(0)
		if pageRequest {
			before = q.Before
		}
		page, err = port.History(p.ctx, enginePeer, q.Chat, before)
	}
	if err != nil {
		return nil, err
	}
	if q.Op == "history.check" {
		reply := p.checkHistory(q.Chat, q.Subscription)
		if reset {
			p.mu.Lock()
			if view := p.history; view != nil && view.chat == q.Chat && view.subscription == q.Subscription {
				p.history = nil
			}
			p.mu.Unlock()
			reply = map[string]any{"subscription": q.Subscription, "reset": true}
		}
		if descriptor.HistoryVersion == 2 {
			reply["digestVersion"] = 2
		}
		return reply, nil
	}
	if descriptor.HistoryVersion == 2 || q.HistoryDigestVersion == 2 {
		page.DigestVersion = 2
	}
	hash := page.digest()
	if watch {
		return historyWatchResponse{Subscription: q.Subscription, History: page, Digest: hash}, nil
	}
	return map[string]any{"history": page, "digest": hash}, nil
}

func (p *peer) startHistoryWatch(chat string, response historyWatchResponse) {
	p.mu.Lock()
	p.history = newHistoryWatch(chat, response.Subscription, 0, response.History, response.Digest)
	p.mu.Unlock()
	// Catch updates that arrived between reading the initial page and sending it.
	p.queueUpdate()
}

func (p *peer) checkHistory(chat, subscription string) map[string]any {
	p.mu.Lock()
	view := p.history
	p.mu.Unlock()
	if view == nil || view.chat != chat || view.subscription != subscription {
		return map[string]any{"subscription": subscription, "reset": true}
	}
	p.queueUpdate()
	return map[string]any{"subscription": subscription, "revision": view.revision, "digest": view.checksum()}
}

func (p *peer) sendHistoryUpdate() {
	p.mu.Lock()
	route, view := p.active, p.history
	p.mu.Unlock()
	if route == "" || view == nil {
		return
	}
	if err := p.revalidate(); err != nil {
		p.resetHistoryWatch(route, view)
		return
	}
	next, err := p.port.History(p.ctx, p.enginePeer(route), view.chat, 0)
	if err != nil || next.generation != view.snapshot.generation {
		p.resetHistoryWatch(route, view)
		return
	}
	update, changed := view.update(next)
	if next.DigestVersion == 2 && p.descriptor.HistoryVersion == 2 {
		update.DigestVersion = 2
	}
	if !changed {
		return
	}
	p.mu.Lock()
	current := p.history == view
	route = p.active
	p.mu.Unlock()
	if !current || route == "" {
		return
	}
	if err := p.send(route, update); err != nil {
		p.disconnectHistoryPeer()
		return
	}
	p.mu.Lock()
	if p.history == view {
		next.DigestVersion = view.snapshot.DigestVersion
		p.history = newHistoryWatch(view.chat, view.subscription, update.Revision, next, update.Digest)
	}
	p.mu.Unlock()
}

func (p *peer) resetHistoryWatch(route string, view *historyWatch) {
	p.mu.Lock()
	if p.history != view || p.active != route {
		p.mu.Unlock()
		return
	}
	p.history = nil
	p.mu.Unlock()
	reset := map[string]any{"event": "history.reset", "subscription": view.subscription}
	if p.descriptor.HistoryVersion == 2 {
		reset["digestVersion"] = 2
	}
	if err := p.send(route, reset); err != nil {
		p.disconnectHistoryPeer()
	}
}

func (p *peer) disconnectHistoryPeer() {
	p.close()
	if !p.local {
		_ = p.signal.send(packet{Kind: "leave", Peer: p.id})
	}
}
