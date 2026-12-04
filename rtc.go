package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

const fragmentSize = 12 << 10

type rtcLink struct {
	pc          *webrtc.PeerConnection
	stage       string
	negotiation string
	mu          sync.Mutex
	dc          *webrtc.DataChannel
	sendMu      sync.Mutex
}

func (l *rtcLink) close() { _ = l.pc.Close() }
func (l *rtcLink) route() string {
	ice := l.pc.SCTP().Transport().ICETransport()
	pair, err := ice.GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return "wan"
	}
	remote := net.ParseIP(pair.Remote.Address)
	if remote != nil {
		interfaces, _ := net.InterfaceAddrs()
		for _, addr := range interfaces {
			if network, ok := addr.(*net.IPNet); ok && network.Contains(remote) {
				return "lan"
			}
		}
	}
	if strings.HasSuffix(pair.Remote.Address, ".local") && pair.Remote.Typ == webrtc.ICECandidateTypeHost {
		return "lan"
	}
	return "wan"
}
func (l *rtcLink) send(ctx context.Context, data []byte) error {
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	l.mu.Lock()
	dc := l.dc
	l.mu.Unlock()
	if dc == nil {
		return errors.New("直连未就绪")
	}
	deadline := time.Now().Add(wireWriteTimeout(len(data)))
	for len(data) > 0 {
		if dc.ReadyState() != webrtc.DataChannelStateOpen {
			return errors.New("直连已断开")
		}
		if dc.BufferedAmount() > 512<<10 {
			if time.Now().After(deadline) {
				return errors.New("直连发送超时")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(8 * time.Millisecond):
			}
			continue
		}
		n := min(len(data), fragmentSize)
		chunk := make([]byte, n+1)
		if n < len(data) {
			chunk[0] = 1
		}
		copy(chunk[1:], data[:n])
		if err := dc.Send(chunk); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Closing an abandoned ICE generation must never tear down its replacement.
func (p *peer) rtcGone(link *rtcLink) {
	p.mu.Lock()
	if p.rtc != link {
		p.mu.Unlock()
		return
	}
	p.rtc = nil
	active := p.active == "rtc"
	fallback := active && link.negotiation != "" && p.relayActivated && !p.signalLost
	if fallback {
		p.active = "relay"
	}
	p.mu.Unlock()
	go link.close()
	if active && !fallback {
		go p.close()
	} else if fallback {
		p.queueUpdate()
	}
}

func (p *peer) addCandidate(negotiation string, candidate *webrtc.ICECandidateInit) error {
	if negotiation == "" || len(negotiation) > 100 || candidate == nil || len(candidate.Candidate) > 4096 {
		return errors.New("无效的直连候选地址")
	}
	p.mu.Lock()
	link := p.rtc
	p.mu.Unlock()
	if link == nil || link.negotiation != negotiation {
		return errors.New("直连协商已结束")
	}
	return link.pc.AddICECandidate(*candidate)
}

func (p *peer) offer(stage, sdp, negotiation string) (any, error) {
	trickle := stage == "auto"
	if (!trickle && stage != "lan" && stage != "wan") || len(sdp) > 100<<10 ||
		(trickle && (negotiation == "" || len(negotiation) > 100)) ||
		(!trickle && negotiation != "") {
		return nil, errors.New("无效的直连协商")
	}
	config := webrtc.Configuration{}
	if stage != "lan" && p.a.stun != "" {
		config.ICEServers = []webrtc.ICEServer{{URLs: []string{p.a.stun}}}
	}
	pc, err := webrtc.NewPeerConnection(config)
	if err != nil {
		return nil, err
	}
	link := &rtcLink{pc: pc, stage: stage, negotiation: negotiation}
	p.mu.Lock()
	if p.ctx.Err() != nil || p.active == "rtc" {
		p.mu.Unlock()
		link.close()
		return nil, errors.New("当前直连仍在使用或会话已关闭")
	}
	old := p.rtc
	p.rtc = link
	p.mu.Unlock()
	if old != nil {
		old.close()
	}
	ok := false
	defer func() {
		if !ok {
			p.rtcGone(link)
		}
	}()
	if trickle {
		pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
			if candidate == nil {
				return
			}
			p.mu.Lock()
			current := p.rtc == link && !p.signalLost
			p.mu.Unlock()
			if current {
				_ = p.sendValue("relay", map[string]any{
					"event": "ice.candidate", "negotiation": negotiation, "candidate": candidate.ToJSON(),
				}, false)
			}
		})
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			p.rtcGone(link)
		}
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "workspace" {
			_ = dc.Close()
			return
		}
		link.mu.Lock()
		if link.dc != nil {
			link.mu.Unlock()
			_ = dc.Close()
			return
		}
		link.dc = dc
		link.mu.Unlock()
		dc.OnClose(func() { p.rtcGone(link) })
		var buffer []byte
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			b := msg.Data
			if msg.IsString || len(b) < 2 || len(b) > fragmentSize+1 || b[0] > 1 || len(buffer)+len(b) > wireLimit {
				_ = dc.Close()
				return
			}
			buffer = append(buffer, b[1:]...)
			if b[0] == 0 {
				p.mu.Lock()
				current := p.rtc == link
				p.mu.Unlock()
				if current && !p.enqueue(buffer, "rtc") {
					_ = dc.Close()
				}
				buffer = nil
			}
		})
	})
	if err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return nil, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return nil, err
	}
	var gathered <-chan struct{}
	if !trickle {
		gathered = webrtc.GatheringCompletePromise(pc)
	}
	if err = pc.SetLocalDescription(answer); err != nil {
		return nil, err
	}
	if !trickle {
		select {
		case <-gathered:
		case <-time.After(2500 * time.Millisecond):
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		}
	}
	ok = true
	if trickle {
		// All local candidates are sent on signaling, including ones gathered
		// between SetLocalDescription and this response.
		return map[string]string{"sdp": answer.SDP}, nil
	}
	return map[string]string{"sdp": pc.LocalDescription().SDP}, nil
}
