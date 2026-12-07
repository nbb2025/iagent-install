package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type agent struct {
	catalog                         catalogCache
	activityRevision                uint64
	sessionRuns                     map[string]string
	engine                          string
	control                         *agentControl
	projects                        *workspaces
	workMu                          sync.Mutex
	gitLockOnce                     sync.Once
	gitLock                         chan struct{}
	proposals                       map[string]*proposal
	sessionGrants                   map[string]map[string]bool
	receipts                        map[string]approvalReceipt
	prunedReceipts                  time.Time
	latestHistory                   historyReads
	terminals                       map[string]*workTerminal
	terminalGrace                   time.Duration
	terminalPaused                  map[string]bool
	pi                              *piBridge
	ctx                             context.Context
	store                           *store
	api                             *upstream
	webClient                       *http.Client
	multiRelay                      bool
	upgradeMu                       sync.Mutex
	upgradeCapability               upgradeCapability
	id, name, web, connectURL, stun string
	origins                         map[string]bool
	mu                              sync.Mutex
	owner                           int64
	bindingUntil                    time.Time
	link                            *socket
	relayCooldown                   map[string]relayCooldownState
	peers                           map[string]*peer
	peerWorkers                     sync.WaitGroup
}

func (a *agent) lockGit(ctx context.Context) (func(), error) {
	a.gitLockOnce.Do(func() { a.gitLock = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case a.gitLock <- struct{}{}:
	}
	unlock := func() { <-a.gitLock }
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (a *agent) local(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.Host)
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		http.Error(w, "loopback host required", 403)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_iagent/") {
		w.Header().Set("Cache-Control", "no-store")
		a.controlRequest(w, r)
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "" && !a.origins[origin] {
		http.Error(w, "origin rejected", 403)
		return
	}
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == "OPTIONS" {
		w.WriteHeader(204)
		return
	}
	switch {
	case r.URL.Path == "/" && r.Method == "GET":
		http.Redirect(w, r, a.web+"/", http.StatusFound)
	case r.URL.Path == "/presence" && r.Method == "GET":
		a.mu.Lock()
		online := a.link != nil
		a.mu.Unlock()
		jsonReply(w, 200, map[string]any{"id": a.id, "name": a.name, "online": online, "workspaceVersion": 2})
	case r.URL.Path == "/local" && r.Method == "GET" && a.origins[origin]:
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		s := wrap(c)
		defer s.close()
		hello, err := s.first(r.Context())
		if err != nil || hello.Kind != "client" || hello.Device != a.id {
			return
		}
		p, e := a.newPeer(randomID(16), hello.Pub, s, true)
		if e != nil {
			return
		}
		defer p.close()
		if s.send(packet{Kind: "ready"}) != nil {
			return
		}
		for {
			frame, e := s.read(p.ctx)
			if e != nil || frame.Kind != "box" || !p.fromSocket(frame.Body) {
				return
			}
		}
	default:
		http.NotFound(w, r)
	}
}

type uplinkPort struct {
	peer         EnginePort
	installation *deviceInstallation
	ready        func(string)
	reconnecting func()
	revoked      func()
}

func (a *agent) standaloneUplinkPort() uplinkPort {
	return uplinkPort{peer: standaloneEngine{name: a.engine}, installation: runningInstallation()}
}

func (a *agent) runUplink() {
	a.runUplinkWith(a.standaloneUplinkPort())
}

func (a *agent) runUplinkWith(port uplinkPort) {
	if events := port.peer.Events(); events != nil {
		go a.forwardEngineEvents(events)
	}
	delay := time.Second
	var previousRelay string
	for a.ctx.Err() == nil {
		started := time.Now()
		var err error
		if a.multiRelay {
			err = a.relayUplink(&previousRelay, port)
		} else {
			err = a.uplinkWith(port)
		}
		if a.ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			delay = time.Second
		}
		if port.reconnecting != nil {
			port.reconnecting()
		} else if err != nil {
			log.Printf("设备信令连接中断，将重新连接: %v", err)
		}
		select {
		case <-time.After(delay + time.Duration(rand.Int64N(int64(delay/4)))):
		case <-a.ctx.Done():
			return
		}
		delay = min(delay*2, 8*time.Second)
	}
}
func (a *agent) uplink() error {
	return a.uplinkWith(a.standaloneUplinkPort())
}

func (a *agent) uplinkWith(port uplinkPort) error {
	address, _ := url.Parse(a.connectURL)
	if address.Scheme == "https" {
		address.Scheme = "wss"
	} else {
		address.Scheme = "ws"
	}
	address.Path = "/wire"
	return a.uplinkTo(address.String(), a.webClient, port, nil)
}

func (a *agent) uplinkTo(address string, client *http.Client, port uplinkPort, ready func()) error {
	ctx, done := context.WithTimeout(a.ctx, 10*time.Second)
	c, resp, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: client})
	done()
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}
	s := wrap(c)
	defer s.close()
	stopClose := context.AfterFunc(a.ctx, s.close)
	defer stopClose()
	a.mu.Lock()
	owner := a.owner
	a.mu.Unlock()
	if err = s.send(packet{Kind: "agent", Device: a.id, Name: a.name, Owner: owner, RemoteRevoke: true, Installation: port.installation}); err != nil {
		return err
	}
	challenge, err := s.first(a.ctx)
	if err != nil {
		return fmt.Errorf("等待 Relay 注册质询: %w", err)
	}
	if challenge.Kind == "revoked" {
		a.uplinkRevoked(port)
		return errors.New("设备绑定已解除")
	}
	if challenge.Kind != "challenge" {
		return errors.New("注册握手失败")
	}
	k, err := keysFor(a.store.identity, challenge.Pub, "registration", false)
	if err != nil {
		return err
	}
	raw, err := b64.DecodeString(challenge.Body)
	if err != nil {
		return err
	}
	answer, err := k.open(raw)
	if err != nil {
		return err
	}
	if err = s.send(packet{Kind: "proof", Body: string(answer)}); err != nil {
		return err
	}
	reply, err := s.first(a.ctx)
	if err == nil && reply.Kind == "revoked" {
		a.uplinkRevoked(port)
		return errors.New("设备绑定已解除")
	}
	if err != nil {
		return fmt.Errorf("等待设备注册确认: %w", err)
	}
	if reply.Kind != "ready" {
		return errors.New("设备注册失败")
	}
	liveCtx, cancelHeartbeat := context.WithCancel(a.ctx)
	defer cancelHeartbeat()
	go s.heartbeat(liveCtx)
	a.mu.Lock()
	a.link = s
	if ready != nil {
		ready()
	}
	a.bindingUntil = time.Time{}
	a.mu.Unlock()
	if port.ready != nil {
		port.ready(address)
	}
	defer func() {
		a.mu.Lock()
		if a.link == s {
			a.link = nil
			// Keep direct sessions alive across a transient signaling outage, then fail closed.
			until := time.Now().Add(time.Minute)
			a.bindingUntil = until
			time.AfterFunc(time.Until(until), func() { a.expireBinding(until) })
		}
		var list []*peer
		for _, p := range a.peers {
			if p.signal == s {
				list = append(list, p)
			}
		}
		a.mu.Unlock()
		for _, p := range list {
			p.signalGone()
		}
	}()
	for {
		frame, e := s.read(a.ctx)
		if e != nil {
			return e
		}
		switch frame.Kind {
		case "revoked":
			a.uplinkRevoked(port)
			return nil
		case "join":
			_, _ = a.startPeer(frame.Peer, frame.Pub, s, false, port.peer)
		case "box", "leave":
			a.mu.Lock()
			p := a.peers[frame.Peer]
			a.mu.Unlock()
			if p != nil && p.signal == s {
				if frame.Kind == "leave" {
					p.signalGone()
				} else if !p.fromSocket(frame.Body) {
					p.close()
				}
			}
		}
	}
}

func (a *agent) uplinkRevoked(port uplinkPort) {
	a.revokePeers()
	if port.revoked != nil {
		port.revoked()
	}
}

// A newer successful registration supersedes an old disconnect timer.
func (a *agent) expireBinding(until time.Time) {
	a.mu.Lock()
	if a.link != nil || a.bindingUntil != until {
		a.mu.Unlock()
		return
	}
	a.bindingUntil = time.Time{}
	peers := make([]*peer, 0, len(a.peers))
	for _, p := range a.peers {
		peers = append(peers, p)
	}
	a.mu.Unlock()
	for _, p := range peers {
		p.close()
	}
}

func (a *agent) revokePeers() {
	a.mu.Lock()
	a.link = nil
	a.bindingUntil = time.Time{}
	peers := make([]*peer, 0, len(a.peers))
	for _, p := range a.peers {
		peers = append(peers, p)
	}
	a.mu.Unlock()
	for _, p := range peers {
		p.close()
	}
}

func (a *agent) changed() {
	a.latestHistory.invalidate("")
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.peers {
		p.queueUpdate()
	}
}

func (a *agent) stateChanged() {
	a.broadcast(workEvent{Event: "state.changed"})
	a.changed()
}

type streamDelta struct {
	Event   string `json:"event"`
	Chat    string `json:"chat"`
	Turn    string `json:"turn"`
	Model   string `json:"model"`
	Offset  int    `json:"offset"`
	Text    string `json:"text"`
	Created int64  `json:"created"`
}

func (a *agent) delta(d streamDelta) {
	a.latestHistory.invalidate(d.Chat)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.peers {
		p.mu.Lock()
		view := p.history
		subscribed := p.active != "" && p.viewChat == d.Chat
		p.mu.Unlock()
		if view != nil {
			if view.chat == d.Chat {
				p.queueUpdate()
			}
			continue
		}
		if !subscribed {
			continue
		}
		select {
		case p.deltas <- d:
		default:
			p.queueUpdate()
		}
	}
}

type incoming struct {
	data  []byte
	route string
}
type queuedRPC struct {
	request rpc
	route   string
}

type EnginePort interface {
	Descriptor() EngineDescriptor
	Call(ctx context.Context, peer EnginePeer, request rpc) (any, error)
	History(ctx context.Context, peer EnginePeer, chat string, before int64) (historySnapshot, error)
	Detach(peer EnginePeer)
	Events() <-chan EngineEvent
}

type EngineDescriptor struct {
	DeviceKind, Engine, EngineVersion, ModelMode string
	BridgeProtocol, HistoryVersion               int
	BridgeVersion                                string
	Capabilities                                 []string
	StructuredErrors                             bool
}

func (d EngineDescriptor) negotiatesCapabilities() bool {
	return d.StructuredErrors || len(d.Capabilities) != 0
}

func (d EngineDescriptor) describe(reply map[string]any, capabilities []string) {
	reply["deviceKind"], reply["engine"] = d.DeviceKind, d.Engine
	reply["capabilities"] = capabilities
	if d.ModelMode != "" {
		reply["modelMode"] = d.ModelMode
	}
	if d.EngineVersion != "" {
		reply["engineVersion"] = d.EngineVersion
	}
	if d.BridgeProtocol != 0 {
		reply["bridgeProtocol"], reply["bridgeVersion"] = d.BridgeProtocol, d.BridgeVersion
	}
}

func (d EngineDescriptor) negotiate(q rpc) []string {
	result := make([]string, 0, len(d.Capabilities))
	_, provided := q.params["clientCapabilities"]
	for _, capability := range d.Capabilities {
		if (!provided && q.ClientCapabilities == nil) || slices.Contains(q.ClientCapabilities, capability) {
			result = append(result, capability)
		}
	}
	return result
}

type EnginePeer struct {
	OwnerID      int64
	PeerID       string
	Capabilities []string

	// Standalone uses the existing route and local device services during migration.
	// Other engines can read the authenticated account through accountToken.
	transport *peer
	route     string
}

func (p EnginePeer) accountToken() (int64, string, bool) {
	if p.transport == nil || p.OwnerID <= 0 {
		return p.OwnerID, "", false
	}
	account := p.transport.modelAccount()
	if account.user != p.OwnerID || account.token == "" {
		return p.OwnerID, "", false
	}
	return p.OwnerID, account.token, true
}

func (p EnginePeer) require(capability string) error {
	if p.OwnerID <= 0 {
		return newBridgeError("FORBIDDEN", "The peer is not authorized for this device")
	}
	if capability != "" && !slices.Contains(p.Capabilities, capability) {
		return newBridgeError("UNSUPPORTED", "This peer did not negotiate "+capability)
	}
	return nil
}

type EngineEvent struct {
	PeerID, Name, Capability string
	Value                    map[string]any
}

type standaloneEngine struct{ name string }

func standalonePeerPort() EnginePort { return standaloneEngine{} }

func (e standaloneEngine) Descriptor() EngineDescriptor {
	descriptor := EngineDescriptor{DeviceKind: "agent", Engine: firstNonEmpty(e.name, "agent"), HistoryVersion: 1}
	if e.name == "paseo" {
		descriptor.Capabilities = []string{subagentsCapability}
	}
	return descriptor
}

func (standaloneEngine) Call(_ context.Context, p EnginePeer, q rpc) (any, error) {
	return p.transport.callStandalone(q, p.route)
}

func (standaloneEngine) History(ctx context.Context, p EnginePeer, chat string, before int64) (historySnapshot, error) {
	return p.transport.a.historySnapshot(ctx, chat, before)
}

func (standaloneEngine) Detach(p EnginePeer)        { p.transport.detachTerminals() }
func (standaloneEngine) Events() <-chan EngineEvent { return nil }

func (p *peer) enginePeer(route string) EnginePeer {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	return EnginePeer{OwnerID: p.user, PeerID: p.id, Capabilities: p.capabilities, transport: p, route: route}
}

func (a *agent) forwardEngineEvents(events <-chan EngineEvent) {
	for {
		select {
		case <-a.ctx.Done():
			return
		case e, ok := <-events:
			if !ok {
				return
			}
			a.mu.Lock()
			for id, p := range a.peers {
				if e.PeerID == "" || id == e.PeerID {
					p.queueEngineEvent(e)
				}
			}
			a.mu.Unlock()
		}
	}
}

func (p *peer) queueEngineEvent(event EngineEvent) {
	select {
	case p.engineEvents <- event:
	default:
		select {
		case p.missed <- struct{}{}:
		default:
		}
	}
}

func (p *peer) deliverEngineEvent(event EngineEvent) {
	if p.enginePeer("").require(event.Capability) != nil || p.revalidate() != nil {
		return
	}
	p.mu.Lock()
	route, view := p.active, p.history
	p.mu.Unlock()
	if route == "" {
		return
	}
	switch event.Name {
	case "invalidate":
		if view != nil {
			p.resetHistoryWatch(route, view)
		}
		_ = p.send(route, map[string]string{"event": "invalidate"})
	case "history.changed", "history.update", "history.reset":
		if view == nil {
			return
		}
		if chat, _ := event.Value["chat"].(string); chat != "" && chat != view.chat {
			return
		}
		if subscription, _ := event.Value["subscription"].(string); subscription != "" && subscription != view.subscription {
			return
		}
		if event.Name == "history.reset" {
			p.resetHistoryWatch(route, view)
		} else {
			p.queueUpdate()
		}
	default:
		payload := maps.Clone(event.Value)
		if payload == nil {
			payload = make(map[string]any)
		}
		payload["event"] = event.Name
		if err := p.send(route, payload); errors.Is(err, errWireLimit) {
			p.queueEngineEvent(EngineEvent{Name: "invalidate"})
		}
	}
}

type peer struct {
	port           EnginePort
	descriptor     EngineDescriptor
	capabilities   []string // Protected by authMu.
	engineEvents   chan EngineEvent
	ops            chan queuedRPC
	readOps        chan queuedRPC
	catalogOps     chan queuedRPC
	controls       chan queuedRPC
	transportOps   chan queuedRPC
	notices        chan workEvent
	events         chan workEvent
	missed         chan struct{}
	a              *agent
	id             string
	keys           channelKeys
	signal         *socket
	local          bool
	ctx            context.Context
	cancel         context.CancelFunc
	stop           sync.Once
	incoming       chan incoming
	updates        chan struct{}
	deltas         chan streamDelta
	viewChat       string
	history        *historyWatch
	mu             sync.Mutex
	authMu         sync.Mutex
	rtc            *rtcLink
	active         string
	signalLost     bool
	relayActivated bool
	token          string
	user           int64
	validated      time.Time
}

func (a *agent) newPeer(id, pub string, s *socket, local bool) (*peer, error) {
	return a.startPeer(id, pub, s, local, standaloneEngine{name: a.engine})
}

func (a *agent) startPeer(id, pub string, s *socket, local bool, port EnginePort) (*peer, error) {
	keys, e := keysFor(a.store.identity, pub, "workspace", false)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(a.ctx)
	p := &peer{a: a, port: port, descriptor: port.Descriptor(), id: id, keys: keys, signal: s, local: local, ctx: ctx, cancel: cancel, incoming: make(chan incoming, 24), updates: make(chan struct{}, 1), deltas: make(chan streamDelta, 24)}
	p.events = make(chan workEvent, 32)
	p.notices = make(chan workEvent, 32)
	p.ops = make(chan queuedRPC, 32)
	p.readOps = make(chan queuedRPC, 32)
	p.controls = make(chan queuedRPC, 8)
	p.transportOps = make(chan queuedRPC, 64)
	p.catalogOps = make(chan queuedRPC, 4)
	p.missed = make(chan struct{}, 1)
	p.engineEvents = make(chan EngineEvent, 32)
	a.mu.Lock()
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		cancel()
		return nil, err
	}
	if a.link == nil && !time.Now().Before(a.bindingUntil) {
		a.mu.Unlock()
		cancel()
		return nil, errors.New("请先确认设备绑定")
	}
	previous := a.peers[id]
	a.peers[id] = p
	a.mu.Unlock()
	if previous != nil {
		previous.close()
	}
	a.peerWorkers.Go(p.process)
	a.peerWorkers.Go(func() { p.respond(p.ops) })
	for range 4 {
		a.peerWorkers.Go(func() { p.respond(p.readOps) })
	}
	for _, queue := range []chan queuedRPC{p.controls, p.transportOps, p.catalogOps} {
		a.peerWorkers.Go(func() { p.respond(queue) })
	}
	a.peerWorkers.Go(p.controlNotices)
	a.peerWorkers.Go(p.notifications)
	return p, nil
}
func (p *peer) signalGone() {
	p.mu.Lock()
	p.signalLost = true
	direct := p.active == "rtc" && p.rtc != nil
	p.mu.Unlock()
	if !direct {
		p.close()
	}
}

func (p *peer) close() {
	p.stop.Do(func() {
		p.cancel()
		p.a.mu.Lock()
		if p.a.peers[p.id] == p {
			delete(p.a.peers, p.id)
		}
		p.a.mu.Unlock()
		p.port.Detach(p.enginePeer(""))
		p.mu.Lock()
		link := p.rtc
		p.rtc = nil
		p.mu.Unlock()
		if link != nil {
			link.close()
		}
		if p.local {
			p.signal.close()
		}
	})
}
func (p *peer) fromSocket(body string) bool {
	raw, e := b64.DecodeString(body)
	if e != nil {
		return false
	}
	return p.enqueue(raw, p.socketRoute())
}
func (p *peer) socketRoute() string {
	if p.local {
		return "loopback"
	}
	return "relay"
}
func (p *peer) enqueue(data []byte, route string) bool {
	select {
	case p.incoming <- incoming{data, route}:
		return true
	case <-p.ctx.Done():
		return false
	default:
		return false
	}
}
func (p *peer) send(route string, value any) error {
	return p.sendValue(route, value, true)
}

// Only responses and notifications can travel back over a surviving path.
// Route activation and signaling must prove the specific transport they use.
func (p *peer) sendValue(route string, value any, fallback bool) error {
	return p.sendValueWithLimit(route, value, fallback, wireLimit)
}

func (p *peer) sendValueWithLimit(route string, value any, fallback bool, limit int) error {
	plain, err := pack(value)
	if err != nil {
		return err
	}
	data := p.keys.seal(plain)
	p.mu.Lock()
	link := p.rtc
	p.mu.Unlock()
	sendSignal := func() error {
		return p.signal.sendBoxLimit(p.id, data, limit)
	}
	if route == "rtc" {
		err := errors.New("直连已断开")
		if link != nil {
			err = link.send(p.ctx, data)
			if err == nil {
				return nil
			}
			p.rtcGone(link)
		}
		p.mu.Lock()
		useRelay := fallback && p.relayActivated && !p.signalLost && p.active == "relay"
		p.mu.Unlock()
		if useRelay {
			return sendSignal()
		}
		return err
	}
	err = sendSignal()
	if err != nil && !errors.Is(err, errWireLimit) && fallback && link != nil && link.negotiation != "" {
		p.mu.Lock()
		useDirect := p.rtc == link && p.active == "rtc"
		p.mu.Unlock()
		if useDirect {
			return link.send(p.ctx, data)
		}
	}
	return err
}
func (p *peer) queueUpdate() {
	select {
	case p.updates <- struct{}{}:
	default:
	}
}

func (p *peer) notifications() {
	var historyTick <-chan time.Time
	for {
		select {
		case <-p.ctx.Done():
			return
		case e := <-p.events:
			p.mu.Lock()
			route := p.active
			p.mu.Unlock()
			if route != "" {
				if e.Activity != nil && p.revalidate() != nil {
					continue
				}
				_ = p.send(route, e)
			}
		case event := <-p.engineEvents:
			p.deliverEngineEvent(event)
		case <-p.missed:
			if p.descriptor.StructuredErrors {
				p.deliverEngineEvent(EngineEvent{Name: "invalidate"})
				continue
			}
			p.mu.Lock()
			route := p.active
			p.mu.Unlock()
			if route != "" {
				_ = p.send(route, workEvent{Event: "invalidate"})
			}
		case d := <-p.deltas:
			p.mu.Lock()
			route, chat, view := p.active, p.viewChat, p.history
			p.mu.Unlock()
			if route != "" && view == nil && chat == d.Chat {
				_ = p.send(route, d)
			}
		case <-p.updates:
			p.mu.Lock()
			route, view := p.active, p.history
			p.mu.Unlock()
			if route != "" {
				if view == nil {
					_ = p.send(route, map[string]string{"event": "changed"})
				} else if historyTick == nil {
					historyTick = time.After(historyUpdateInterval)
				}
			}
		case <-historyTick:
			historyTick = nil
			p.sendHistoryUpdate()
		}
	}
}
func (a *agent) broadcast(e workEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.peers {
		p.queueWorkEvent(e)
	}
}

func (p *peer) queueWorkEvent(e workEvent) {
	target := p.events
	if e.Receipt != nil || e.Timing != nil {
		target = p.notices
	}
	select {
	case target <- e:
	default:
		select {
		case p.missed <- struct{}{}:
		default:
		}
	}
}

func (p *peer) decodeRPC(raw []byte, q *rpc) error {
	if p.descriptor.negotiatesCapabilities() {
		if err := unpack(raw, &q.params); err != nil {
			return err
		}
		if q.params["op"] == "subagents.trace" && (p.descriptor.DeviceKind == desktopKind || slices.Contains(p.descriptor.Capabilities, subagentsCapability)) {
			// Trace cursors are numeric. Preserve them in the forwarded params.
			q.ID, _ = q.params["id"].(string)
			q.Chat, _ = q.params["chat"].(string)
			q.Op = "subagents.trace"
			return nil
		}
	}
	return unpack(raw, q)
}

func (p *peer) process() {
	for {
		select {
		case <-p.ctx.Done():
			return
		case frame := <-p.incoming:
			raw, e := p.keys.open(frame.data)
			if e != nil {
				p.close()
				return
			}
			var q rpc
			if p.decodeRPC(raw, &q) != nil || q.ID == "" || len(q.ID) > 100 {
				p.close()
				return
			}
			q.receivedAt = time.Now().UnixMilli()
			p.mu.Lock()
			q.acceptedRoute = p.active == frame.route
			p.mu.Unlock()
			target := p.ops
			switch q.Op {
			case "offer", "ice.candidate", "activate", "route.barrier":
				target = p.transportOps
			case "command.decide", "diagnostics.ping", "computer.stop", "subagents.stop":
				target = p.controls
			case "models.sync", "models", "image.models":
				target = p.catalogOps
			case "agent.upgrade":
				// Downloads can run while the peer continues to use the workspace.
				target = p.readOps
			case "state", "run.get", "files.list", "files.read", "git.status", "git.diff",
				"worktree.list", "worktree.mergePreview", "git.branches", "git.prStatus", "scripts.list",
				"session.queueState", "session.overview", "session.search", "session.message", "session.locate",
				"extensions.list", "extensions.get", "extensions.loaded", "projects.browse", "chat.attachment", "capabilities.get", "chat.generatedImage",
				"subagents.snapshot", "subagents.trace":
				target = p.readOps
			}
			if p.descriptor.StructuredErrors {
				switch q.Op {
				case "ask_user", "chat.stop", "session.steer":
					target = p.controls
				case "projects", "workspace-roots", "sessions.list", "history.page", "operation.status", "session.activity":
					target = p.readOps
				}
			}
			select {
			case target <- queuedRPC{q, frame.route}:
			case <-p.ctx.Done():
				return
			default:
				p.close()
				return
			}
		}
	}
}

func (p *peer) controlNotices() {
	for {
		select {
		case <-p.ctx.Done():
			return
		case e := <-p.notices:
			p.mu.Lock()
			route, chat := p.active, p.viewChat
			if p.history != nil {
				chat = p.history.chat
			}
			p.mu.Unlock()
			if route == "" || (e.Receipt != nil && e.Receipt.Chat != chat) || (e.Timing != nil && e.Timing.Chat != chat) {
				continue
			}
			if p.revalidate() == nil {
				_ = p.send(route, e)
			}
		}
	}
}

func (p *peer) respond(requests <-chan queuedRPC) {
	for {
		select {
		case <-p.ctx.Done():
			return
		case request := <-requests:
			q := request.request
			value, e := p.dispatch(q, request.route, p.port)
			reply := map[string]any{"id": q.ID}
			if e != nil {
				if p.descriptor.StructuredErrors {
					if p.descriptor.DeviceKind == desktopKind {
						reply["error"] = bridgeError(e)
					} else {
						reply["error"] = engineError(e)
					}
				} else {
					reply["error"] = e.Error()
				}
			} else {
				reply["value"] = value
			}
			negotiating := q.Op == "offer" || q.Op == "ice.candidate" || q.Op == "activate" || q.Op == "authorize" || q.Op == "route.barrier"
			limit := wireLimit
			if !p.descriptor.StructuredErrors && q.Op == "chat.generatedImage" {
				limit = largeWireLimit
			}
			sendErr := p.sendValueWithLimit(request.route, reply, !negotiating, limit)
			if upgrade, ok := value.(agentUpgradeReply); ok && upgrade.handoff != nil {
				go p.a.finishUpgrade(upgrade.handoff, sendErr)
			}
			if errors.Is(sendErr, errWireLimit) {
				value = nil
				var problem any = "设备响应过大，无法通过中继传输"
				if p.descriptor.StructuredErrors {
					problem = newBridgeError("BUSY", "The device response exceeds the wire limit")
				}
				sendErr = p.sendValue(request.route, map[string]any{"id": q.ID, "error": problem}, !negotiating)
			}
			if q.Op == "history.watch" {
				if sendErr != nil {
					p.disconnectHistoryPeer()
					return
				}
				if watch, ok := value.(historyWatchResponse); ok {
					p.startHistoryWatch(q.Chat, watch)
				}
			}
		}
	}
}

type modelAccount struct {
	user  int64
	token string
}

func (p *peer) modelAccount() modelAccount {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	return modelAccount{user: p.user, token: p.token}
}

func (p *peer) revalidate() error {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	if p.user == 0 {
		return errors.New("请先绑定并登录设备")
	}
	if time.Since(p.validated) < whoCacheTTL {
		return nil
	}
	u, err := p.a.api.who(p.ctx, p.token)
	if err != nil || u.ID != p.user {
		return errors.New("登录已失效，请重新连接设备")
	}
	p.validated = u.checked
	return nil
}

func (p *peer) validateImageSelection(value any) (map[string]any, error) {
	patch, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("生图配置无效")
	}
	for key := range patch {
		if key != "model" && key != "groupId" {
			return nil, errors.New("生图配置无效")
		}
	}
	if len(patch) == 0 {
		return patch, nil
	}
	modelID, ok := patch["model"].(string)
	modelID = strings.TrimSpace(modelID)
	if !ok || (modelID != "" && !imageModelID.MatchString(modelID)) {
		return nil, fmt.Errorf("请选择有效的生图模型，%s", imageSelectionHelp)
	}
	var groupID int64
	rawGroup, groupProvided := patch["groupId"]
	if rawGroup != nil {
		// MessagePack can decode a group number into several Go integer types.
		raw, err := json.Marshal(rawGroup)
		if err != nil || json.Unmarshal(raw, &groupID) != nil || groupID <= 0 || groupID > 1<<53-1 {
			return nil, fmt.Errorf("请选择有效的生图分组，%s", imageSelectionHelp)
		}
	}
	if modelID == "" && groupID == 0 {
		return map[string]any{"groupId": nil, "model": ""}, nil
	}
	if groupProvided && (groupID == 0 || modelID == "") {
		return nil, fmt.Errorf("生图分组和模型须同时选择，%s", imageSelectionHelp)
	}
	catalog, err := p.a.imageCatalog(p.ctx, p.modelAccount())
	if err != nil {
		return nil, err
	}
	id, _, err := catalog.resolve(groupID, 0, modelID, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"groupId": id, "model": modelID}, nil
}

func (p *peer) call(q rpc, route string) (any, error) {
	return p.dispatch(q, route, standaloneEngine{name: p.a.engine})
}

func (p *peer) dispatch(q rpc, route string, port EnginePort) (any, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	a := p.a
	descriptor := port.Descriptor()
	if q.Op == "authorize" {
		if q.ActivateSocket && route != p.socketRoute() {
			return nil, errors.New("设备连接与请求线路不匹配")
		}
		u, err := a.api.who(p.ctx, q.Token)
		if err != nil {
			if descriptor.StructuredErrors {
				return nil, newBridgeError("FORBIDDEN", "The peer's login could not be verified")
			}
			return nil, err
		}
		if u.ID != a.owner {
			if descriptor.StructuredErrors {
				return nil, newBridgeError("FORBIDDEN", "This device belongs to another owner")
			}
			return nil, errors.New("这台设备属于其他账号")
		}
		reply := map[string]any{"id": a.id, "name": a.name, "parallelRTC": 1}
		p.authMu.Lock()
		defer p.authMu.Unlock()
		if q.ActivateSocket {
			p.mu.Lock()
			defer p.mu.Unlock()
			firstAuth := p.user == 0 && p.active == ""
			if p.signalLost || p.ctx.Err() != nil || (!firstAuth && p.active != route) {
				return nil, errors.New("设备连接已切换")
			}
		}
		if descriptor.BridgeProtocol != 0 && q.BridgeProtocol != nil && *q.BridgeProtocol != descriptor.BridgeProtocol {
			return nil, &bridgeProblem{Code: "UNSUPPORTED", Message: "The companion supports bridge protocol 1",
				BridgeProtocol: descriptor.BridgeProtocol, BridgeVersion: descriptor.BridgeVersion}
		}
		if descriptor.negotiatesCapabilities() {
			p.capabilities = descriptor.negotiate(q)
			descriptor.describe(reply, p.capabilities)
		}
		if q.ActivateSocket {
			p.active = route
			p.relayActivated = route == "relay"
			reply["route"] = route
		}
		p.user = u.ID
		p.token = q.Token
		p.validated = u.checked
		return reply, nil
	}
	if err := p.revalidate(); err != nil {
		if descriptor.StructuredErrors {
			return nil, newBridgeError("FORBIDDEN", "The peer's login is no longer authorized")
		}
		return nil, err
	}
	if q.Op == "route.barrier" {
		p.mu.Lock()
		ready := route == "relay" && p.active == route && !p.signalLost
		p.mu.Unlock()
		if !ready {
			return nil, errors.New("中继尚未就绪")
		}
		// The serial socket reader and process loop have queued every earlier
		// request from this socket and recorded its authorized ingress route.
		return true, nil
	}
	if q.Op == "offer" && route == "relay" {
		return p.offer(q.Stage, q.SDP, q.Negotiation)
	}
	if q.Op == "ice.candidate" && route == "relay" {
		return nil, p.addCandidate(q.Negotiation, q.Candidate)
	}
	if q.Op == "activate" {
		label := route
		candidates := ""
		var link *rtcLink
		if route == "rtc" {
			p.mu.Lock()
			link = p.rtc
			p.mu.Unlock()
			if link == nil {
				return nil, errors.New("直连已断开")
			}
			label = link.route()
			pair, err := link.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
			if err == nil && pair != nil {
				candidates = pair.Remote.Typ.String() + " ↔ " + pair.Local.Typ.String()
			}
			if link.stage == "lan" && label != "lan" {
				return nil, errors.New("本轮未建立局域网连接")
			}
		}
		p.mu.Lock()
		if route == "rtc" && p.rtc != link {
			p.mu.Unlock()
			return nil, errors.New("直连已断开")
		}
		if route == "relay" {
			if p.signalLost {
				p.mu.Unlock()
				return nil, errors.New("中继已断开")
			}
			p.relayActivated = true
		}
		p.active = route
		p.mu.Unlock()
		p.queueUpdate()
		return map[string]string{"route": label, "candidates": candidates}, nil
	}
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	if !q.acceptedRoute && (active == "" || active != route) {
		return nil, errors.New("工作区连接尚未就绪")
	}
	enginePeer := p.enginePeer(route)
	if q.Op == "history.watch" || q.Op == "history.page" || q.Op == "history.check" {
		return p.dispatchHistory(port, enginePeer, q)
	}
	value, err := port.Call(p.ctx, enginePeer, q)
	if state, ok := value.(map[string]any); err == nil && ok && q.Op == "state" && descriptor.negotiatesCapabilities() {
		descriptor.describe(state, enginePeer.Capabilities)
		if descriptor.StructuredErrors {
			state["historyIntegrity"] = descriptor.HistoryVersion
			state["historyUpdates"] = slices.Contains(enginePeer.Capabilities, "history.v2")
		}
	}
	return value, err
}

func (p *peer) callStandalone(q rpc, route string) (any, error) {
	a := p.a
	if (strings.HasPrefix(q.Op, "session.") && q.Op != "session.compact" && q.Op != "session.deliver") || strings.HasPrefix(q.Op, "sessions.") || strings.HasPrefix(q.Op, "extensions.") {
		return p.managementRPC(q)
	}
	switch q.Op {
	case "git.status", "git.diff", "git.stage", "git.unstage", "git.commit", "git.branches", "git.checkout", "git.prStatus",
		"worktree.list", "worktree.create", "worktree.remove", "worktree.mergePreview", "worktree.merge", "scripts.list":
		pr, err := a.projects.project(q.Project)
		if err != nil {
			return nil, err
		}
		switch q.Op {
		case "git.status", "git.diff":
			return gitReviewRPC(p.ctx, pr, q, a.projects.nestedManagedWorktrees(pr.Path)...)
		case "git.stage", "git.unstage", "git.commit":
			return a.gitWriteRPC(p.ctx, pr, q)
		case "git.branches":
			return gitBranchesRPC(p.ctx, pr)
		case "git.checkout":
			return a.gitCheckoutRPC(p.ctx, pr, q)
		case "git.prStatus":
			return gitPrStatusRPC(p.ctx, pr)
		case "scripts.list":
			return projectScriptsRPC(pr)
		default:
			return a.worktreeRPC(p.ctx, pr, q)
		}
	}
	switch q.Op {
	case "terminal.list":
		return a.listTerminals(), nil
	case "terminal.close":
		if q.Project == "" || q.Force {
			return nil, p.closeTerminal(q)
		}
	}
	if strings.HasPrefix(q.Op, "files.") || strings.HasPrefix(q.Op, "terminal.") {
		pr, err := a.projects.project(q.Project)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(q.Op, "terminal.") {
			return p.terminalRPC(q, pr)
		}
		return a.projects.files(pr, q.Op, q.Path, q.Text, q.Version, q.Target)
	}
	switch q.Op {
	case "agent.upgrade":
		if p.modelAccount().user != a.owner {
			return nil, errors.New("只有设备所属账号可以升级 Agent")
		}
		var notify func(upgradeProgress)
		if q.ID != "" {
			notify = func(progress upgradeProgress) {
				p.mu.Lock()
				current := p.active
				p.mu.Unlock()
				if current == "" {
					current = route
				}
				_ = p.send(current, map[string]any{"event": "agent.upgrade.progress", "requestId": q.ID, "value": progress})
			}
		}
		return a.prepareUpgrade(p.ctx, notify)
	case "projects.browse":
		return a.projects.browse(q.Path, p.local)
	case "projects.open", "projects.create":
		name := ""
		if q.Op == "projects.create" {
			if _, err := singleName(q.Name); err != nil {
				return nil, err
			}
			name = q.Name
		}
		pr, err := a.projects.selectPath(q.Path, name, p.local)
		if err == nil {
			a.stateChanged()
		}
		return pr, err
	case "projects.pick":
		path, err := pickDirectory(p.ctx)
		if err != nil {
			return nil, err
		}
		pr, err := a.projects.grant(path)
		if err == nil {
			a.stateChanged()
		}
		return pr, err
	case "command.decide":
		status := "denied"
		if q.Allow {
			status = "allowed"
		}
		return a.decideWithAnswer(q.Decision, q.Chat, status, q.Name, q.Text)
	case "diagnostics.ping":
		return time.Now().UnixMilli(), nil
	case "chat.stop":
		return a.pi.call(p.ctx, "stop", map[string]any{"chat": q.Chat})
	case "subagents.snapshot", "subagents.trace", "subagents.stop":
		if a.engine != "paseo" {
			return nil, errors.New("请先升级 iAgent 设备端")
		}
		if err := p.enginePeer(route).require(subagentsCapability); err != nil {
			return nil, err
		}
		args := map[string]any{"chat": q.Chat}
		for _, key := range []string{"childId", "rootTurnId", "cursor", "limit"} {
			if value, ok := q.params[key]; ok {
				args[key] = value
			}
		}
		return a.pi.call(p.ctx, q.Op, args)
	case "state":
		chats, err := a.pi.call(p.ctx, "list", nil)
		if err != nil {
			return nil, err
		}
		choice := a.store.get("choice")
		return map[string]any{
			"activity": a.activitySnapshot(), "chats": chats, "choice": choice, "storage": a.store.path, "device": a.name,
			"projects": a.projects.projects(), "workspaceVersion": 2, "defaultPath": a.projects.defaultPath, "engine": a.engine,
			"gitReview": true, "gitWrite": true, "gitWorktrees": true, "gitBranches": true, "projectScripts": true,
			"imageGeneration": a.engine == "paseo", "computerUse": a.engine == "paseo",
			"chatAttachments": a.engine == "paseo", "deviceManagement": a.engine == "paseo", "deviceImports": a.engine == "paseo", "webSearch": a.engine == "paseo",
			"selfUpgrade": a.canSelfUpgrade(), "sessionTools": a.engine == "paseo", "forkBySeq": a.engine == "paseo", "terminalList": true, "terminalCommands": true, "historyUpdates": true, "historyIntegrity": 1,
		}, nil
	case "history":
		p.mu.Lock()
		p.viewChat = q.Chat
		p.mu.Unlock()
		return a.readHistory(p.ctx, q.Chat, q.Before)
	case "models.sync":
		return p.syncModelCatalog(p.modelAccount(), q.Version)
	case "models":
		catalog, err := a.modelCatalog(p.ctx, p.modelAccount(), true)
		return catalog.models, err
	case "image.models":
		return a.imageCatalog(p.ctx, p.modelAccount())
	case "run.get", "run.set", "goal.pause", "goal.stop":
		if a.engine != "paseo" || len(q.Chat) != 36 {
			return nil, errors.New("运行设置需要新版设备 Agent")
		}
		value, err := a.pi.call(p.ctx, q.Op, map[string]any{"chat": q.Chat, "run": q.Run})
		if err == nil && q.Op != "run.get" {
			a.stateChanged()
		}
		return value, err
	case "capabilities.get", "capabilities.set", "computer.permission", "computer.stop", "chat.generatedImage":
		if a.engine != "paseo" {
			return nil, errors.New("请先升级 iAgent 设备端")
		}
		if value, exists := q.Capabilities["imageGeneration"]; q.Op == "capabilities.set" && exists {
			selection, err := p.validateImageSelection(value)
			if err != nil {
				return nil, err
			}
			q.Capabilities["imageGeneration"] = selection
		}
		args := map[string]any{"chat": q.Chat, "path": q.Path, "capabilities": q.Capabilities}
		if q.Op == "chat.generatedImage" && (q.Offset != 0 || q.Limit != 0) {
			args["offset"] = q.Offset
			if q.Limit != 0 {
				args["limit"] = q.Limit
			}
		}
		return a.pi.call(p.ctx, q.Op, args)
	case "chat.attachment":
		return a.pi.call(p.ctx, q.Op, map[string]any{"chat": q.Chat, "turn": q.Turn, "index": q.Offset})
	case "choose", "send", "goal.resume", "plan.execute", "session.compact", "session.deliver":
		if q.Op == "session.compact" {
			q.Text = "/compact"
		}
		if q.Op == "plan.execute" {
			if a.engine != "paseo" {
				return nil, errors.New("规划模式需要新版设备 Agent")
			}
			q.Text = "执行我已批准的计划，并核验结果。"
		}
		if q.Op == "goal.resume" {
			if a.engine != "paseo" {
				return nil, errors.New("目标模式需要新版 Agent")
			}
			q.Text = "继续当前目标并验证验收条件。"
		}
		if q.Op == "send" && len(q.Chat) == 36 && len(q.Turn) == 36 {
			a.timing(turnTiming{Chat: q.Chat, Turn: q.Turn, Phase: "received", At: q.receivedAt})
		}
		account := p.modelAccount()
		catalog, err := a.modelCatalog(p.ctx, account, false)
		choices := catalog.models
		if err != nil {
			return nil, err
		}
		var selected *model
		for i := range choices {
			if choices[i].ID == q.Model && choices[i].Group == q.Group {
				selected = &choices[i]
				break
			}
		}
		if selected == nil {
			return nil, errors.New("请从账号可用的对话模型中选择")
		}
		if q.Op == "choose" {
			if q.Chat != "" && a.engine == "paseo" {
				if _, err = a.pi.call(p.ctx, "model.choose", map[string]any{"chat": q.Chat, "modelInfo": selected}); err != nil {
					return nil, err
				}
			}
			data, _ := json.Marshal(selected)
			err = a.store.put("choice", string(data))
			if err == nil {
				a.stateChanged()
			}
			return nil, err
		}
		if len(q.Chat) != 36 || len(q.Turn) != 36 || len(q.Text) > 128<<10 || strings.TrimSpace(q.Text) == "" {
			return nil, errors.New("消息内容或会话标识无效")
		}
		var pr project
		var rules string
		if q.Project != "" {
			pr, err = a.projects.project(q.Project)
			if err != nil {
				return nil, err
			}
			r, e := projectRoot(pr)
			if e != nil {
				return nil, e
			}
			rules, e = projectRules(r, ".", false)
			r.Close()
			if e != nil {
				return nil, e
			}
		}
		key, err := a.api.chatKey(p.ctx, account.token, account.user, q.Group)
		if err != nil {
			return nil, err
		}
		args := map[string]any{"chat": q.Chat, "turn": q.Turn, "text": strings.TrimSpace(q.Text), "attachments": q.Attachments, "model": q.Model, "group": q.Group, "key": key, "context": selected.Context, "maxOutput": selected.MaxOutput, "user": account.user, "sessionToken": account.token, "grantCheckedAt": catalog.checked.UnixMilli(), "modelInfo": selected, "resumeGoal": q.Op == "goal.resume", "approvePlan": q.Op == "plan.execute", "queued": q.Op == "session.deliver", "compact": q.Op == "session.compact", "rules": rules, "project": pr.ID, "workdir": pr.Path}
		if a.engine == "paseo" {
			args["catalog"] = choices
			if pr.Worktree != nil {
				args["worktreeBranch"] = pr.Worktree.Branch
			}
		}
		result, err := a.pi.call(p.ctx, "send", args)
		if err == nil {
			a.stateChanged()
		}
		return result, err
	default:
		return nil, fmt.Errorf("未知操作 %q", q.Op)
	}
}
