package main

// Session activity is account-scoped via the authenticated device connection.
// Transitions carry no message, command, permission arguments or model output.
type sessionAttention struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	TurnID     string `json:"turnId,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	Actionable bool   `json:"actionable"`
}

type sessionActivity struct {
	Attention *[]sessionAttention `json:"attention,omitempty"`
	Chat      string              `json:"chat"`
	Phase     string              `json:"phase"`
	Pending   int                 `json:"pending,omitempty"`
}

func (s *sessionActivity) addPending(kind string) {
	s.Pending++
	if kind != "question" {
		s.Phase = "approval"
	} else if s.Phase != "approval" {
		s.Phase = "question"
	}
}

type sessionActivitySnapshot struct {
	Revision uint64            `json:"revision"`
	Items    []sessionActivity `json:"items"`
}

// workMu protects both the run phase and its Go-owned approval overlay.
func (a *agent) sessionActivityLocked(chat string) sessionActivity {
	s := sessionActivity{Chat: chat, Phase: a.sessionRuns[chat]}
	for _, p := range a.proposals {
		if p.Chat != chat {
			continue
		}
		s.addPending(p.Kind)
	}
	if s.Phase == "" {
		s.Phase = "idle"
	}
	return s
}

func (a *agent) publishActivityLocked(chat string) {
	a.activityRevision++
	update := a.sessionActivityLocked(chat)
	a.broadcast(workEvent{Event: "session.activity", Activity: &update, Revision: a.activityRevision})
}

func (a *agent) setSessionRun(chat, phase string) {
	if len(chat) != 36 || (phase != "running" && phase != "failed" && phase != "idle") {
		return
	}
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if phase == "idle" {
		if a.sessionRuns[chat] == "" {
			return
		}
		delete(a.sessionRuns, chat)
	} else {
		if a.sessionRuns[chat] == phase {
			return
		}
		if a.sessionRuns == nil {
			a.sessionRuns = make(map[string]string)
		}
		a.sessionRuns[chat] = phase
	}
	a.publishActivityLocked(chat)
}

func (a *agent) activitySnapshot() sessionActivitySnapshot {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	byChat := make(map[string]sessionActivity, len(a.sessionRuns))
	for id, phase := range a.sessionRuns {
		byChat[id] = sessionActivity{Chat: id, Phase: phase}
	}
	for _, proposal := range a.proposals {
		s := byChat[proposal.Chat]
		s.Chat = proposal.Chat
		s.addPending(proposal.Kind)
		byChat[s.Chat] = s
	}
	snapshot := sessionActivitySnapshot{Revision: a.activityRevision, Items: make([]sessionActivity, 0, len(byChat))}
	for _, item := range byChat {
		snapshot.Items = append(snapshot.Items, item)
	}
	return snapshot
}
