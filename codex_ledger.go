//go:build !pi_desktop_bridge

package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
)

type codexActionState string

const (
	codexQueued      codexActionState = "queued"
	codexDispatching codexActionState = "dispatching"
	codexAccepted    codexActionState = "accepted"
	codexResolved    codexActionState = "resolved"
	codexFailed      codexActionState = "failed"
	codexUnknown     codexActionState = "unknown"
)

type codexAction struct {
	OperationID string           `json:"operationId"`
	Status      codexActionState `json:"status"`
	Chat        string           `json:"chat,omitempty"`
	TurnID      string           `json:"turnId,omitempty"`
	QueueID     string           `json:"queueId,omitempty"`

	Op          string         `json:"-"`
	Fingerprint string         `json:"-"`
	Media       []string       `json:"-"`
	Decision    string         `json:"-"`
	Problem     *engineProblem `json:"-"`
}

type codexStoredAction struct {
	codexAction
	Op          string         `json:"op"`
	Fingerprint string         `json:"fingerprint"`
	Media       []string       `json:"media,omitempty"`
	Decision    string         `json:"decision,omitempty"`
	Problem     *engineProblem `json:"problem,omitempty"`
}

type codexActionLedger struct {
	dir       string
	mu        sync.Mutex
	actions   map[string]codexAction
	secretKey [32]byte
}

func openCodexLedger(dir, binding string) (*codexActionLedger, error) {
	dir = filepath.Join(dir, "actions", digest([]byte(binding)))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	ledger := &codexActionLedger{dir: dir, actions: make(map[string]codexAction)}
	if _, err := rand.Read(ledger.secretKey[:]); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range files {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		var record codexStoredAction
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, fmt.Errorf("invalid Codex action record: %w", err)
		}
		a := record.codexAction
		a.Op, a.Fingerprint, a.Media, a.Decision, a.Problem = record.Op, record.Fingerprint, record.Media, record.Decision, record.Problem
		if !codexID(a.OperationID) || entry.Name() != codexActionFilename(a.OperationID) || a.Fingerprint == "" || a.Op == "" {
			return nil, errors.New("invalid Codex action identity")
		}
		switch a.Status {
		case codexQueued:
			a.Status = codexFailed
			a.Problem = codexProblem("ENGINE_UNAVAILABLE", "The device restarted before dispatch")
		case codexDispatching:
			a.Status = codexUnknown
		case codexAccepted:
			if !codexInputReceipt(a) {
				a.Status = codexUnknown
			}
		case codexResolved, codexFailed, codexUnknown:
		default:
			return nil, errors.New("invalid Codex action status")
		}
		if a.Status != record.Status {
			if err := ledger.save(a); err != nil {
				return nil, err
			}
		} else {
			ledger.actions[a.OperationID] = a
		}
	}
	return ledger, nil
}

func codexActionFilename(operationID string) string {
	return digest([]byte(operationID)) + ".json"
}

func (l *codexActionLedger) fingerprint(payload any, secret bool) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if !secret {
		return digest(raw), nil
	}
	// A PIN or password must not be guessable from the record after a restart.
	mac := hmac.New(sha256.New, l.secretKey[:])
	_, _ = mac.Write(raw)
	return "volatile:" + hex.EncodeToString(mac.Sum(nil)), nil
}

func (l *codexActionLedger) save(a codexAction) error {
	data, err := json.Marshal(codexStoredAction{a, a.Op, a.Fingerprint, a.Media, a.Decision, a.Problem})
	if err != nil {
		return err
	}
	if err := saveFileReplacing(filepath.Join(l.dir, codexActionFilename(a.OperationID)), data, 0600, codexAtomicReplace); err != nil {
		return err
	}
	// Even if syncing the rename reports an error, another invocation in this
	// process must see the record and may not repeat its mutation.
	l.actions[a.OperationID] = a
	return codexSyncDir(l.dir)
}

func (l *codexActionLedger) begin(action codexAction) (codexAction, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if prior, ok := l.actions[action.OperationID]; ok {
		if prior.Fingerprint != action.Fingerprint {
			return codexAction{}, false, codexProblem("CONFLICT", "The operation ID already belongs to a different request")
		}
		return prior, false, nil
	}
	action.Status = codexQueued
	if err := l.save(action); err != nil {
		return codexAction{}, false, err
	}
	return action, true, nil
}

func (l *codexActionLedger) get(id string) codexAction {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.actions[id]; ok {
		return a
	}
	return codexAction{OperationID: id, Status: codexUnknown}
}

func (l *codexActionLedger) update(id string, apply func(*codexAction)) (codexAction, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.actions[id]
	if !ok {
		return a, errors.New("unknown Codex action")
	}
	prior := a
	apply(&a)
	if reflect.DeepEqual(a, prior) {
		return a, nil
	}
	if (prior.Status == codexResolved || prior.Status == codexFailed) && a.Status != prior.Status {
		return prior, nil
	}
	return a, l.save(a)
}

func (l *codexActionLedger) pending(match func(codexAction) bool) []codexAction {
	l.mu.Lock()
	defer l.mu.Unlock()
	var actions []codexAction
	for _, a := range l.actions {
		if a.Status != codexResolved && a.Status != codexFailed && match(a) {
			actions = append(actions, a)
		}
	}
	return actions
}

func (l *codexActionLedger) mediaForTurn(chat, turn string) []codexAction {
	l.mu.Lock()
	defer l.mu.Unlock()
	var actions []codexAction
	for _, a := range l.actions {
		if a.Status == codexResolved && a.Chat == chat && a.TurnID == turn && len(a.Media) > 0 {
			actions = append(actions, a)
		}
	}
	return actions
}
