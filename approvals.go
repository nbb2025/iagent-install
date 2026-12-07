package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

type approvalReceipt struct {
	ID        string `json:"id"`
	Chat      string `json:"chat"`
	Status    string `json:"status"`
	Execution string `json:"execution,omitempty"`
	Revision  int    `json:"revision"`
	time      time.Time
}

// A duplicate or competing decision gets the outcome of the first decision.
// Receipts contain neither the command nor its output.
func (a *agent) decide(id, chat, status string) (approvalReceipt, error) {
	return a.decideWithAnswer(id, chat, status, "", "")
}

func (item *proposal) grantKey() string {
	return item.Project + "\x00" + item.Kind + "\x00" + item.Command
}

func (a *agent) decideWithAnswer(id, chat, status, scope, answer string) (approvalReceipt, error) {
	a.workMu.Lock()
	if prior, ok := a.receipts[id]; ok && prior.Chat == chat {
		a.workMu.Unlock()
		return prior, nil
	}
	item := a.proposals[id]
	if item == nil || item.Chat != chat {
		a.workMu.Unlock()
		return approvalReceipt{}, errors.New("找不到这条审批，请刷新会话")
	}
	if !time.Now().Before(item.deadline) {
		status = "expired"
	}
	if status == "allowed" {
		if item.Kind == "question" {
			answer = strings.TrimSpace(answer)
			if answer == "" || len(answer) > 8192 {
				a.workMu.Unlock()
				return approvalReceipt{}, errors.New("请输入回答")
			}
			item.answerText = answer
		} else if scope == "session" {
			if a.sessionGrants == nil {
				a.sessionGrants = make(map[string]map[string]bool)
			}
			if a.sessionGrants[chat] == nil {
				a.sessionGrants[chat] = make(map[string]bool)
			}
			a.sessionGrants[chat][item.grantKey()] = true
		}
	}
	receipt := approvalReceipt{ID: id, Chat: chat, Status: status, Revision: 1, time: time.Now()}
	if a.receipts == nil {
		a.receipts = make(map[string]approvalReceipt)
	}
	if time.Since(a.prunedReceipts) >= time.Minute {
		cutoff := time.Now().Add(-24 * time.Hour)
		for key, old := range a.receipts {
			if old.time.Before(cutoff) {
				delete(a.receipts, key)
			}
		}
		a.prunedReceipts = time.Now()
	}
	a.receipts[id] = receipt
	delete(a.proposals, id)
	a.publishActivityLocked(chat)
	item.answer <- receipt
	a.workMu.Unlock()
	a.broadcast(workEvent{Event: "command.receipt", Receipt: &receipt})
	a.changed()
	return receipt, nil
}

func (a *agent) commandExecution(id, execution string) {
	a.workMu.Lock()
	receipt, ok := a.receipts[id]
	if !ok || receipt.Status != "allowed" {
		a.workMu.Unlock()
		return
	}
	receipt.Revision++
	receipt.Execution = execution
	a.receipts[id] = receipt
	a.workMu.Unlock()
	a.broadcast(workEvent{Event: "command.receipt", Receipt: &receipt})
}

func (a *agent) awaitApproval(ctx context.Context, item *proposal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	item.answer = make(chan approvalReceipt, 1)
	item.deadline = time.Now().Add(10 * time.Minute)
	a.workMu.Lock()
	if item.Kind != "question" && a.sessionGrants[item.Chat][item.grantKey()] {
		a.workMu.Unlock()
		return nil
	}
	_, handled := a.receipts[item.ID]
	if handled || a.proposals[item.ID] != nil {
		a.workMu.Unlock()
		return errors.New("工具请求标识重复")
	}
	if a.proposals == nil {
		a.proposals = make(map[string]*proposal)
	}
	a.proposals[item.ID] = item
	a.publishActivityLocked(item.Chat)
	a.workMu.Unlock()
	a.changed()
	if item.approval != nil {
		item.approval.changed(true)
		defer item.approval.changed(false)
	}
	timer := time.NewTimer(time.Until(item.deadline))
	defer timer.Stop()
	var result approvalReceipt
	select {
	case result = <-item.answer:
	case <-ctx.Done():
		result, _ = a.decide(item.ID, item.Chat, "cancelled")
	case <-timer.C:
		result, _ = a.decide(item.ID, item.Chat, "expired")
	}
	if err := ctx.Err(); err != nil {
		if result.Status == "allowed" {
			a.commandExecution(item.ID, "cancelled")
		}
		return err
	}
	switch result.Status {
	case "allowed":
		return nil
	case "denied":
		return errors.New("用户拒绝执行命令")
	default:
		return errors.New("命令确认已超时")
	}
}
