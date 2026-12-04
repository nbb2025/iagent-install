package main

type turnTiming struct {
	Chat  string `json:"chat"`
	Turn  string `json:"turn"`
	Phase string `json:"phase"`
	At    int64  `json:"at"`
}

func (a *agent) timing(e turnTiming) {
	if len(e.Chat) != 36 || len(e.Turn) != 36 || e.At <= 0 {
		return
	}
	switch e.Phase {
	case "received", "modelRequested", "textRequested", "firstToken":
		a.broadcast(workEvent{Event: "turn.timing", Timing: &e})
	}
}
