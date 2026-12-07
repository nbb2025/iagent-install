package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/vmihailenco/msgpack/v5"
)

var b64 = base64.RawURLEncoding

const wireLimit = 16 << 20

// A generated image can contain 16 MiB of pixels, encoded once in its JSON
// result and again in the encrypted relay envelope.
const largeWireLimit = 32 << 20

func wireWriteTimeout(size int) time.Duration {
	if size > wireLimit {
		return 25 * time.Second
	}
	return 8 * time.Second
}

var errWireLimit = errors.New("WebSocket packet exceeds the wire limit")

func randomID(size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b64.EncodeToString(b)
}

type messageAttachment struct {
	UploadID string `json:"uploadId,omitempty"`
	ID       string `json:"id,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	MIME     string `json:"mime"`
	Data     string `json:"data"`
}

type rpc struct {
	params               map[string]any
	BridgeProtocol       *int                `json:"bridgeProtocol,omitempty"`
	ClientCapabilities   []string            `json:"clientCapabilities,omitempty"`
	Cursor               string              `json:"cursor,omitempty"`
	UploadID             string              `json:"uploadId,omitempty"`
	AttachmentIDs        []string            `json:"attachmentIds,omitempty"`
	Data                 string              `json:"data,omitempty"`
	MIME                 string              `json:"mime,omitempty"`
	Size                 int64               `json:"size,omitempty"`
	SHA256               string              `json:"sha256,omitempty"`
	RootID               string              `json:"rootId,omitempty"`
	OperationID          string              `json:"operationId,omitempty"`
	Action               string              `json:"action,omitempty"`
	LastTurnID           string              `json:"lastTurnId,omitempty"`
	ProviderID           string              `json:"providerId,omitempty"`
	ModelID              string              `json:"modelId,omitempty"`
	AnswersByID          map[string][]string `json:"answersById,omitempty"`
	ExpectedTurnID       string              `json:"expectedTurnId,omitempty"`
	Answers              [][]string          `json:"answers,omitempty"`
	Attachments          []messageAttachment `json:"attachments,omitempty"`
	receivedAt           int64
	acceptedRoute        bool
	Capabilities         map[string]any           `json:"capabilities"`
	Run                  map[string]any           `json:"run"`
	Project              string                   `json:"project"`
	Path                 string                   `json:"path"`
	Target               string                   `json:"target"`
	Version              string                   `json:"version"`
	Name                 string                   `json:"name"`
	Command              string                   `json:"command"`
	ScriptName           string                   `json:"scriptName"`
	Force                bool                     `json:"force"`
	Terminal             string                   `json:"terminal"`
	Decision             string                   `json:"decision"`
	Allow                bool                     `json:"allow"`
	Rows                 int                      `json:"rows"`
	Cols                 int                      `json:"cols"`
	Offset               int64                    `json:"offset"`
	Limit                int                      `json:"limit,omitempty"`
	ID                   string                   `json:"id"`
	Op                   string                   `json:"op"`
	Token                string                   `json:"token"`
	ActivateSocket       bool                     `json:"activateSocket"`
	Stage                string                   `json:"stage"`
	SDP                  string                   `json:"sdp"`
	Negotiation          string                   `json:"negotiation"`
	Candidate            *webrtc.ICECandidateInit `json:"candidate"`
	Chat                 string                   `json:"chat"`
	Subscription         string                   `json:"subscription"`
	HistoryDigestVersion int                      `json:"digestVersion"`
	Turn                 string                   `json:"turn"`
	Text                 string                   `json:"text"`
	Model                string                   `json:"model"`
	Group                int64                    `json:"group"`
	ModelMode            string                   `json:"modelMode,omitempty"`
	ThinkingLevel        string                   `json:"thinkingLevel,omitempty"`
	Before               int64                    `json:"before"`
}
type engineProblem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
	CanRead bool   `json:"canRead,omitempty"`
	CanFork bool   `json:"canFork,omitempty"`
}

func (p *engineProblem) Error() string { return p.Message }

func engineError(err error) any {
	var engine *engineProblem
	var bridge *bridgeProblem
	switch {
	case errors.As(err, &engine):
		return engine
	case errors.As(err, &bridge):
		return bridge
	case errors.Is(err, context.DeadlineExceeded):
		return &engineProblem{Code: "BUSY", Message: "The engine request timed out"}
	default:
		return &engineProblem{Code: "ENGINE_UNAVAILABLE", Message: "The engine could not complete the request"}
	}
}

type packet struct {
	Installation *deviceInstallation `json:"installation,omitempty"`
	RemoteRevoke bool                `json:"remoteRevoke,omitempty"`
	Lease        string              `json:"lease,omitempty"`
	Kind         string              `json:"kind"`
	Device       string              `json:"device,omitempty"`
	Pub          string              `json:"pub,omitempty"`
	Peer         string              `json:"peer,omitempty"`
	Name         string              `json:"name,omitempty"`
	Owner        int64               `json:"owner,omitempty"`
	Token        string              `json:"token,omitempty"`
	Body         string              `json:"body,omitempty"`
	Code         string              `json:"code,omitempty"`
	Error        string              `json:"error,omitempty"`
}
type socket struct {
	conn *websocket.Conn
}

func wrap(c *websocket.Conn) *socket { c.SetReadLimit(largeWireLimit); return &socket{conn: c} }
func (s *socket) sendBox(peer string, data []byte) error {
	return s.sendBoxLimit(peer, data, wireLimit)
}

func (s *socket) sendBoxLimit(peer string, data []byte, limit int) error {
	const envelopeOverhead = 128
	if b64.EncodedLen(len(data))+envelopeOverhead > limit {
		return errWireLimit
	}
	return s.send(packet{Kind: "box", Peer: peer, Body: b64.EncodeToString(data)})
}

func (s *socket) send(p packet) error {
	var envelope any = p
	if p.Kind == "agent" && p.Installation == nil {
		envelope = struct {
			packet
			Installation *deviceInstallation `json:"installation"`
		}{packet: p}
	}
	b, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	limit := wireLimit
	if p.Kind == "box" {
		limit = largeWireLimit
	}
	if len(b) > limit {
		return errWireLimit
	}
	ctx, cancel := context.WithTimeout(context.Background(), wireWriteTimeout(len(b)))
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, b)
}
func (s *socket) read(ctx context.Context) (packet, error) {
	var p packet
	kind, data, err := s.conn.Read(ctx)
	if err == nil {
		if kind != websocket.MessageText {
			return p, errors.New("无效的 WebSocket 帧类型")
		}
		err = json.Unmarshal(data, &p)
	}
	return p, err
}
func (s *socket) first(ctx context.Context) (packet, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return s.read(ctx)
}
func (s *socket) close() { s.conn.CloseNow() }
func (s *socket) heartbeat(ctx context.Context) {
	t := time.NewTicker(25 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c, done := context.WithTimeout(ctx, 8*time.Second)
			err := s.conn.Ping(c)
			done()
			if err != nil {
				s.close()
				return
			}
		}
	}
}

// Each browser connection uses a fresh ephemeral key. Direction-specific keys also
// keep the cloud's device-registration challenge separate from application traffic.
type channelKeys struct{ send, receive cipher.AEAD }

func keysFor(private *ecdh.PrivateKey, peer, scope string, initiator bool) (channelKeys, error) {
	raw, err := b64.DecodeString(peer)
	if err != nil {
		return channelKeys{}, err
	}
	public, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return channelKeys{}, err
	}
	secret, err := private.ECDH(public)
	if err != nil {
		return channelKeys{}, err
	}
	makeKey := func(direction string) (cipher.AEAD, error) {
		key, e := hkdf.Key(sha256.New, secret, []byte("iagent-browser/v1"), scope+"/"+direction, 32)
		if e != nil {
			return nil, e
		}
		block, e := aes.NewCipher(key)
		if e != nil {
			return nil, e
		}
		return cipher.NewGCM(block)
	}
	outgoing, err := makeKey("out")
	if err != nil {
		return channelKeys{}, err
	}
	incoming, err := makeKey("in")
	if !initiator {
		outgoing, incoming = incoming, outgoing
	}
	return channelKeys{outgoing, incoming}, err
}
func (k channelKeys) seal(data []byte) []byte {
	nonce := make([]byte, k.send.NonceSize())
	rand.Read(nonce)
	return k.send.Seal(nonce, nonce, data, nil)
}
func (k channelKeys) open(data []byte) ([]byte, error) {
	n := k.receive.NonceSize()
	if len(data) < n {
		return nil, errors.New("无效的加密帧")
	}
	return k.receive.Open(nil, data[:n], data[n:], nil)
}
func pack(v any) ([]byte, error) {
	var b bytes.Buffer
	e := msgpack.NewEncoder(&b)
	e.SetCustomStructTag("json")
	err := e.Encode(v)
	return b.Bytes(), err
}
func unpack(data []byte, v any) error {
	d := msgpack.NewDecoder(bytes.NewReader(data))
	d.SetCustomStructTag("json")
	return d.Decode(v)
}
func jsonReply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
