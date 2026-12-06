//go:build !pi_desktop_bridge

package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const codexHistoryPageSize = 64

type codexThread struct {
	ID, Cwd, Name, Preview, Model, ModelProvider, HistoryMode string
	CreatedAt, UpdatedAt                                      int64
	Status                                                    struct{ Type string }
	Turns                                                     []codexTurn
}

type codexTurn struct {
	ID, Status string
	DurationMs *int64
	Items      []codexItem
	Error      *struct{ Message string }
}

type codexInput struct {
	Type         string      `json:"type"`
	Text         string      `json:"text,omitempty"`
	TextElements *[]struct{} `json:"text_elements,omitempty"`
	Path         string      `json:"path,omitempty"`
}

func codexTextInput(text string) codexInput {
	return codexInput{Type: "text", Text: text, TextElements: &[]struct{}{}}
}

type codexItem struct {
	ID, Type, ClientID, Text, Tool, Name, Status, Command, AggregatedOutput, Review string
	Summary, ContentText                                                            []string
	Content                                                                         json.RawMessage
	Output, Changes, Result                                                         json.RawMessage
	Error                                                                           *struct{ Message string }
}

func (item codexItem) message(turn codexTurn, live bool) historyMessage {
	m := historyMessage{ID: item.ID, TurnID: turn.ID, Status: "done"}
	switch item.Type {
	case "userMessage":
		m.Role = "user"
		var inputs []codexInput
		_ = json.Unmarshal(item.Content, &inputs)
		var parts []string
		for _, input := range inputs {
			switch input.Type {
			case "text":
				parts = append(parts, input.Text)
			case "image", "localImage":
				parts = append(parts, "[image]")
			}
		}
		m.Text = strings.Join(parts, "\n")
	case "agentMessage", "plan", "enteredReviewMode", "exitedReviewMode":
		m.Role, m.Text = "assistant", firstNonEmpty(item.Text, item.Review)
		if live {
			m.Status = "streaming"
		}
	case "reasoning":
		m.Role, m.Tool, m.Text = "tool", "reasoning", strings.Join(item.Summary, "\n")
		if m.Text == "" {
			var parts []string
			_ = json.Unmarshal(item.Content, &parts)
			m.Text = strings.Join(parts, "\n")
		}
	case "commandExecution":
		m.Role, m.Tool = "tool", "commandExecution"
		m.Text = item.Command
		if item.AggregatedOutput != "" {
			m.Text += "\n" + item.AggregatedOutput
		}
	case "fileChange":
		m.Role, m.Tool, m.Text = "tool", "fileChange", string(item.Changes)
	case "mcpToolCall", "functionCallOutput", "dynamicToolCall":
		m.Role, m.Tool = "tool", firstNonEmpty(item.Tool, item.Name, item.Type)
		if item.Name != "request_user_input" {
			m.Text = firstNonEmpty(string(item.Output), string(item.Result))
		}
	default:
		m.Role, m.Tool, m.Text = "tool", item.Type, item.Text
	}
	if item.Error != nil {
		m.Status, m.Error = "failed", item.Error.Message
	}
	if item.Status != "" {
		m.Status = item.Status
	}
	return m
}

type codexLiveItem struct {
	turn      string
	item      codexItem
	completed bool
}

type codexHistoryState struct {
	live       []codexLiveItem
	prior      []string
	generation uint64
}

func (h *codexHistoryState) record(turn string, item codexItem, completed bool) bool {
	if !codexID(turn) || !codexID(item.ID) || item.Type == "" {
		return false
	}
	for i, existing := range h.live {
		if existing.item.ID == item.ID {
			if existing.turn != turn {
				h.invalidate()
				return false
			}
			if !existing.completed {
				if !completed && len(existing.item.Text) > len(item.Text) {
					item.Text = existing.item.Text
				}
				h.live[i] = codexLiveItem{turn, item, completed}
			}
			return true
		}
	}
	h.live = append(h.live, codexLiveItem{turn, item, completed})
	return true
}

func (h *codexHistoryState) delta(turn, item, text string) bool {
	for i := range h.live {
		live := &h.live[i]
		if live.turn == turn && live.item.ID == item {
			if !live.completed && live.item.Type == "agentMessage" {
				live.item.Text += text
				return true
			}
			return false
		}
	}
	h.invalidate()
	h.record(turn, codexItem{ID: item, Type: "agentMessage", Text: text}, false)
	return false
}

func (h *codexHistoryState) invalidate() {
	h.generation++
	h.prior = nil
	h.live = nil
}

func (h *codexHistoryState) page(turns []codexTurn, before int64) ([]historyMessage, int64, bool) {
	messages := make([]historyMessage, 0)
	ids := make([]string, 0)
	seen := make(map[string]bool)
	persisted := make(map[string]bool)
	live := make(map[string]codexLiveItem, len(h.live))
	for _, item := range h.live {
		live[item.item.ID] = item
	}
	add := func(item codexItem, turn codexTurn, streaming bool) {
		if item.ID == "" {
			h.generation++
			return
		}
		key := turn.ID + "\x00" + item.ID
		if seen[key] {
			h.generation++
			return
		}
		seen[key] = true
		row := item.message(turn, streaming)
		row.Seq = int64(len(messages) + 1)
		messages = append(messages, row)
		ids = append(ids, key)
	}
	for _, turn := range turns {
		for _, item := range turn.Items {
			current, ok := live[item.ID]
			if ok && current.turn == turn.ID && (current.completed || strings.HasPrefix(current.item.Text, item.Text)) {
				if turn.Status != "inProgress" && current.completed && current.item.message(turn, false).equal(item.message(turn, false)) {
					persisted[item.ID] = true
				}
				add(current.item, turn, turn.Status == "inProgress" && !current.completed)
			} else {
				add(item, turn, turn.Status == "inProgress" && item.Type == "agentMessage")
			}
		}
		for _, current := range h.live {
			if current.turn == turn.ID && !seen[turn.ID+"\x00"+current.item.ID] {
				add(current.item, turn, turn.Status == "inProgress" && !current.completed)
			}
		}
	}
	for _, current := range h.live {
		if !seen[current.turn+"\x00"+current.item.ID] {
			add(current.item, codexTurn{ID: current.turn}, !current.completed)
		}
	}
	h.live = slices.DeleteFunc(h.live, func(item codexLiveItem) bool { return persisted[item.item.ID] })
	prior := h.prior
	if !slices.Equal(prior, ids[:min(len(ids), len(prior))]) {
		h.generation++
	}
	h.prior = ids
	end := len(messages)
	if before > 0 {
		end = int(min(int64(end), before-1))
	}
	start := max(0, end-codexHistoryPageSize)
	var cursor int64
	if start > 0 {
		cursor = messages[start].Seq
	}
	return messages[start:end], cursor, start > 0
}

func codexReadTurns(ctx context.Context, client *codexRPC, thread codexThread) ([]codexTurn, error) {
	var turns []codexTurn
	var cursor string
	for {
		params := map[string]any{"threadId": thread.ID, "limit": 32, "sortDirection": "asc", "itemsView": "full"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []codexTurn
			NextCursor string
		}
		if err := client.call(ctx, "thread/turns/list", params, &page); err != nil {
			var native *codexNativeError
			if errors.As(err, &native) && strings.Contains(native.Message, "not materialized yet") {
				return nil, nil
			}
			if cursor == "" && (thread.HistoryMode == "legacy" || (native != nil && native.Code == -32601)) {
				var result struct{ Thread codexThread }
				err = client.call(ctx, "thread/read", map[string]any{"threadId": thread.ID, "includeTurns": true}, &result)
				if err != nil || len(result.Thread.Turns) > 0 || thread.HistoryMode == "legacy" {
					return result.Thread.Turns, err
				}
				// A paginated rollout may still be materializing. Keep the
				// original failure so a watch can reload instead of clearing it.
				return nil, native
			}
			return nil, err
		}
		turns = append(turns, page.Data...)
		if page.NextCursor == "" {
			return turns, nil
		}
		if page.NextCursor == cursor {
			return nil, errors.New("Codex history cursor did not advance")
		}
		cursor = page.NextCursor
	}
}

func (b *codexBackend) History(ctx context.Context, peer EnginePeer, chat string, before int64) (historySnapshot, error) {
	if err := b.require(peer, "history.v2"); err != nil {
		return historySnapshot{}, err
	}
	if !codexID(chat) || before < 0 {
		return historySnapshot{}, codexProblem("INVALID_ARGUMENT", "Invalid Codex history target")
	}
	if before == 0 {
		return b.historyReads.get(ctx, chat, func(ctx context.Context) (historySnapshot, error) {
			return b.historyPage(ctx, chat, before)
		})
	}
	ctx, cancel := context.WithTimeout(ctx, codexRequestTimeout)
	defer cancel()
	return b.historyPage(ctx, chat, before)
}

func (b *codexBackend) historyPage(ctx context.Context, chat string, before int64) (historySnapshot, error) {
	child, err := b.supervisor.child()
	if err != nil {
		return historySnapshot{}, err
	}
	thread, err := b.readThread(ctx, child.rpc, chat)
	if err != nil {
		return historySnapshot{}, err
	}
	turns, err := codexReadTurns(ctx, child.rpc, thread)
	if err != nil {
		return historySnapshot{}, codexNativeProblem(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.thread(chat)
	messages, cursor, more := s.history.page(turns, before)
	approvals := b.approvalsLocked(s)
	return historySnapshot{DigestVersion: 2, Messages: messages, Approvals: approvals, Project: b.workspace.project.ID,
		Busy: thread.Status.Type == "active", Before: cursor, More: more, generation: s.history.generation}, nil
}
