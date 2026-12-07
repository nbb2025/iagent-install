//go:build !pi_desktop_bridge

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const codexHistoryPageSize = 64

type codexThread struct {
	ID, Cwd, Name, Preview, Model, ModelProvider, HistoryMode string
	CreatedAt, UpdatedAt                                      int64
	Status                                                    struct{ Type string }
	Turns                                                     []codexTurn
	workspace                                                 codexWorkspace
}

type codexTurn struct {
	ID, Status, Model string
	Metadata          struct{ Model string }
	DurationMs        *int64
	Items             []codexItem
	Error             *struct{ Message string }
}

func (t codexTurn) model() string { return firstNonEmpty(t.Model, t.Metadata.Model) }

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
		if model := turn.model(); model != "" {
			m.Source = &historyReplySource{Model: model}
		}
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
	prior      []codexPersistedTurn
	generation uint64
}

type codexPersistedTurn struct {
	id    string
	items [][sha256.Size]byte
}

func (h *codexHistoryState) record(turn string, item codexItem, completed bool) bool {
	if !codexID(turn) || !codexID(item.ID) || item.Type == "" {
		return false
	}
	for i, existing := range h.live {
		if existing.turn == turn && existing.item.ID == item.ID {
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
	return h.record(turn, codexItem{ID: item, Type: "agentMessage", Text: text}, false)
}

func (h *codexHistoryState) invalidate() {
	h.generation++
	h.prior = nil
	h.live = nil
}

func (h *codexHistoryState) observePersisted(turns []codexTurn) {
	prior := h.prior
	next := make([]codexPersistedTurn, len(turns))
	rewritten := make(map[string]bool)
	for _, removed := range prior[min(len(turns), len(prior)):] {
		rewritten[removed.id] = true
	}
	for i, turn := range turns {
		current := &next[i]
		current.id = turn.ID
		var previous codexPersistedTurn
		if i < len(prior) {
			previous = prior[i]
			if previous.id != turn.ID {
				rewritten[previous.id] = true
			}
		}
		// Items can materialize in a different order from live notifications.
		// Check durable items only after their turn is earlier than the latest one.
		if i+1 == len(turns) || turn.Status == "inProgress" {
			continue
		}
		matched := 0
		current.items = make([][sha256.Size]byte, 0, len(turn.Items))
		for _, item := range turn.Items {
			row := item.message(turn, false)
			row.Source = nil // Model attribution updates in place.
			sum := sha256.Sum256(codexJSON(row))
			current.items = append(current.items, sum)
			if matched < len(previous.items) && previous.items[matched] == sum {
				matched++
			}
		}
		if matched != len(previous.items) {
			rewritten[turn.ID] = true
		}
	}
	if len(rewritten) != 0 {
		h.generation++
		h.live = slices.DeleteFunc(h.live, func(item codexLiveItem) bool { return rewritten[item.turn] })
	}
	h.prior = next
}

func (h *codexHistoryState) page(turns []codexTurn, before int64, models map[string]string) ([]historyMessage, int64, bool) {
	h.observePersisted(turns)
	messages := make([]historyMessage, 0)
	type itemKey struct{ turn, id string }
	seen := make(map[itemKey]bool)
	persisted := make(map[itemKey]bool)
	live := make(map[string][]codexLiveItem)
	for _, item := range h.live {
		live[item.turn] = append(live[item.turn], item)
	}
	add := func(item codexItem, turn codexTurn, streaming bool) {
		if item.ID == "" {
			return
		}
		key := itemKey{turn.ID, item.ID}
		if seen[key] {
			return
		}
		seen[key] = true
		row := item.message(turn, streaming)
		row.Seq = int64(len(messages) + 1)
		messages = append(messages, row)
	}
	for i, turn := range turns {
		turn.Model = firstNonEmpty(models[turn.ID], turn.model())
		currentItems := live[turn.ID]
		positions := make(map[string]int, len(currentItems))
		for pos, current := range currentItems {
			positions[current.item.ID] = pos
		}
		stored := make(map[string]bool, len(turn.Items))
		for _, item := range turn.Items {
			stored[item.ID] = true
		}
		nextLive := 0
		addLive := func(upTo int) {
			for ; nextLive < upTo; nextLive++ {
				current := currentItems[nextLive]
				if !stored[current.item.ID] {
					add(current.item, turn, turn.Status == "inProgress" && !current.completed)
				}
			}
		}
		for _, item := range turn.Items {
			if pos, ok := positions[item.ID]; ok {
				addLive(pos)
				current := currentItems[pos]
				terminal := turn.Status != "inProgress"
				if terminal && (i+1 < len(turns) || current.item.message(turn, false).equal(item.message(turn, false))) {
					persisted[itemKey{turn.ID, item.ID}] = true
				} else if current.completed || strings.HasPrefix(current.item.Text, item.Text) {
					add(current.item, turn, !terminal && !current.completed)
					continue
				}
			}
			add(item, turn, turn.Status == "inProgress" && item.Type == "agentMessage")
		}
		addLive(len(currentItems))
	}
	for _, current := range h.live {
		add(current.item, codexTurn{ID: current.turn, Model: models[current.turn]}, !current.completed)
	}
	h.live = slices.DeleteFunc(h.live, func(item codexLiveItem) bool { return persisted[itemKey{item.turn, item.item.ID}] })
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
	child, err := b.childForThread(ctx, chat)
	if err != nil {
		return historySnapshot{}, err
	}
	thread, err := b.readThread(ctx, child.rpc, chat)
	if err != nil {
		return historySnapshot{}, err
	}
	b.mu.Lock()
	s := b.thread(chat)
	b.mu.Unlock()
	s.historyRead.Lock()
	defer s.historyRead.Unlock()
	turns, err := codexReadTurns(ctx, child.rpc, thread)
	if err != nil {
		return historySnapshot{}, codexNativeProblem(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fallback := firstNonEmpty(thread.Model, s.model)
	for _, turn := range turns {
		if s.turnModels[turn.ID] == "" {
			s.rememberTurnModel(turn, "", fallback)
		}
	}
	for _, item := range s.history.live {
		s.rememberTurnModel(codexTurn{ID: item.turn}, "", fallback)
	}
	messages, cursor, more := s.history.page(turns, before, s.turnModels)
	if record, ok := b.iagentThreads[chat]; ok {
		for i := range messages {
			row := &messages[i]
			if row.Role != "assistant" {
				continue
			}
			source, ok := record.Turns[row.TurnID]
			if !ok {
				source = record.codexIagentModel
			}
			row.Source = &historyReplySource{Model: source.Model, GroupID: strconv.FormatInt(source.Group, 10), GroupName: source.GroupName, Provider: source.Provider}
		}
	}
	project := thread.workspace.project.ID
	approvals := b.approvalsLocked(s, project)
	return historySnapshot{DigestVersion: 2, Messages: messages, Approvals: approvals, Project: project,
		Busy: thread.Status.Type == "active", Before: cursor, More: more, generation: s.history.generation}, nil
}
