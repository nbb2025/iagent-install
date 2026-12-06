package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	bridgeProtocol         = 1
	bridgeFrameMax         = 4 << 20
	bridgeLineMax          = 16 << 10
	bridgePending          = 64
	bridgeHandshakeTimeout = 5 * time.Second
)

var errBridgeFrameSize = errors.New("IPC frame length is outside the allowed range")

type bridgeBootstrap struct {
	Transport  string `json:"transport"`
	Address    string `json:"address"`
	Token      string `json:"token"`
	Generation string `json:"generation"`
	OwnerID    int64  `json:"ownerId"`
	DeviceID   string `json:"deviceId"`
	Server     string `json:"server,omitempty"`
}

func (b bridgeBootstrap) validate() error {
	if b.OwnerID <= 0 || b.DeviceID == "" || !bridgeIdentifier(b.Generation) {
		return newBridgeError("INVALID_ARGUMENT", "Invalid IPC identity or generation")
	}
	if !bridgeToken(b.Token) {
		return newBridgeError("INVALID_ARGUMENT", "IPC token must encode 32 bytes")
	}
	switch b.Transport {
	case "unix":
		if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && filepath.IsAbs(b.Address) && !strings.ContainsRune(b.Address, 0) {
			return nil
		}
	case "tcp":
		host, rawPort, err := net.SplitHostPort(b.Address)
		port, portErr := strconv.ParseUint(rawPort, 10, 16)
		if runtime.GOOS == "windows" && err == nil && portErr == nil && host == "127.0.0.1" && port != 0 {
			return nil
		}
	}
	return newBridgeError("INVALID_ARGUMENT", "Invalid local IPC transport or address")
}

func bridgeToken(token string) bool {
	if strings.ContainsAny(token, "\r\n") {
		return false
	}
	if len(token) == 64 {
		_, err := hex.DecodeString(token)
		return err == nil
	}
	if len(token) != 43 && len(token) != 44 {
		return false
	}
	for _, encoding := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		if raw, err := encoding.Strict().DecodeString(token); err == nil && len(raw) == 32 {
			return true
		}
	}
	return false
}

func bridgeIdentifier(id string) bool {
	return id != "" && len(id) <= 256 && !strings.ContainsAny(id, "\x00\r\n")
}

type bridgeProblem struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	BridgeProtocol int    `json:"bridgeProtocol,omitempty"`
	BridgeVersion  string `json:"bridgeVersion,omitempty"`
}

func newBridgeError(code, message string) *bridgeProblem {
	return &bridgeProblem{Code: code, Message: message}
}

func (p *bridgeProblem) Error() string { return p.Message }

func bridgeError(err error) *bridgeProblem {
	var problem *bridgeProblem
	if errors.As(err, &problem) {
		return problem
	}
	if errors.Is(err, context.Canceled) {
		return newBridgeError("DESKTOP_UNAVAILABLE", "The desktop connection closed")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newBridgeError("BUSY", "The desktop request timed out")
	}
	return newBridgeError("DESKTOP_UNAVAILABLE", "The device could not complete the request")
}

type bridgeHello struct {
	Type          string `json:"type"`
	IPCMin        int    `json:"ipcMin"`
	IPCMax        int    `json:"ipcMax"`
	Authorization string `json:"authorization"`
	Generation    string `json:"generation"`
	OwnerID       int64  `json:"ownerId"`
	DeviceID      string `json:"deviceId"`
	BridgeVersion string `json:"bridgeVersion"`
}

type bridgeHelloOK struct {
	Type         string   `json:"type"`
	IPCVersion   int      `json:"ipcVersion"`
	Capabilities []string `json:"capabilities"`
}

type bridgePeerIdentity struct {
	OwnerID int64  `json:"ownerId"`
	PeerID  string `json:"peerId"`
}

type bridgeRequest struct {
	Type       string             `json:"type"`
	ID         string             `json:"id"`
	Generation string             `json:"generation"`
	Peer       bridgePeerIdentity `json:"peer"`
	Op         string             `json:"op"`
	Params     any                `json:"params"`
}

type bridgeResult struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value,omitempty"`
	Error *bridgeProblem  `json:"error,omitempty"`
}

type bridgeEvent struct {
	Type       string          `json:"type"`
	Generation string          `json:"generation"`
	Stream     string          `json:"stream"`
	Seq        int64           `json:"seq"`
	Event      string          `json:"event"`
	Value      json.RawMessage `json:"value"`
}

func readBridgeLine(reader *bufio.Reader, value any) error {
	raw, err := reader.ReadSlice('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(raw) != 0) {
		return err
	}
	return decodeBridgeObject(raw, value)
}

func decodeBridgeObject(raw []byte, value any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
		return errors.New("expected a UTF-8 JSON object")
	}
	return json.Unmarshal(raw, value)
}

func readBridgeFrame(reader io.Reader) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(reader, size[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length == 0 || length > bridgeFrameMax {
		return nil, errBridgeFrameSize
	}
	data := make([]byte, length)
	_, err := io.ReadFull(reader, data)
	return data, err
}

func bridgeFrame(value any) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(payload) > bridgeFrameMax {
		return nil, errBridgeFrameSize
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame, uint32(len(payload)))
	copy(frame[4:], payload)
	return frame, nil
}

type bridgeIPC struct {
	conn       net.Conn
	generation string
	writing    chan struct{}
	mu         sync.Mutex
	pending    map[string]chan bridgeResult
	requestID  uint64
}

func connectBridgeIPC(ctx context.Context, b bridgeBootstrap, timeout time.Duration) (*bridgeIPC, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, b.Transport, b.Address)
	if err != nil {
		return nil, nil, newBridgeError("DESKTOP_UNAVAILABLE", "Could not connect to PI-Desktop IPC")
	}
	closeOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	ipc := &bridgeIPC{conn: conn, generation: b.Generation, writing: make(chan struct{}, 1), pending: make(map[string]chan bridgeResult)}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err == nil {
		hello := bridgeHello{Type: "hello", IPCMin: bridgeProtocol, IPCMax: bridgeProtocol, Authorization: "Bearer " + b.Token,
			Generation: b.Generation, OwnerID: b.OwnerID, DeviceID: b.DeviceID, BridgeVersion: companionVersion()}
		var reply bridgeHelloOK
		raw, err := bridgeFrame(hello)
		if err == nil {
			err = bridgeWrite(conn, raw)
		}
		if err == nil {
			raw, err = readBridgeFrame(conn)
		}
		if err == nil && decodeBridgeObject(raw, &reply) == nil && reply.Type == "hello.ok" && reply.Capabilities != nil {
			if reply.IPCVersion != bridgeProtocol {
				_ = conn.Close()
				return nil, nil, newBridgeError("UNSUPPORTED", "PI-Desktop selected an unsupported IPC version")
			}
			if closeOnCancel() && conn.SetDeadline(time.Time{}) == nil {
				return ipc, reply.Capabilities, nil
			}
		}
	}
	closeOnCancel()
	_ = conn.Close()
	return nil, nil, newBridgeError("DESKTOP_UNAVAILABLE", "PI-Desktop did not authenticate the IPC connection")
}

func bridgeWrite(conn net.Conn, frame []byte) error {
	n, err := conn.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func (c *bridgeIPC) write(ctx context.Context, value any) error {
	frame, err := bridgeFrame(value)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.writing <- struct{}{}:
	}
	defer func() { <-c.writing }()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	// A partial write corrupts framing. The reader will stop when we close it.
	if err := bridgeWrite(c.conn, frame); err != nil {
		_ = c.conn.Close()
		return err
	}
	return nil
}

func (c *bridgeIPC) call(ctx context.Context, peer bridgePeerIdentity, op string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if len(c.pending) >= bridgePending {
		c.mu.Unlock()
		return nil, newBridgeError("BUSY", "Too many desktop requests are in flight")
	}
	c.requestID++
	id := strconv.FormatUint(c.requestID, 10)
	received := make(chan bridgeResult, 1)
	c.pending[id] = received
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	request := bridgeRequest{Type: "request", ID: id, Generation: c.generation, Peer: peer, Op: op, Params: params}
	if err := c.write(ctx, request); err != nil {
		if errors.Is(err, errBridgeFrameSize) {
			return nil, newBridgeError("INVALID_ARGUMENT", "The desktop request exceeds 4 MiB")
		}
		return nil, bridgeError(err)
	}
	select {
	case <-ctx.Done():
		return nil, bridgeError(ctx.Err())
	case result := <-received:
		if result.Error != nil {
			return nil, result.Error
		}
		return result.Value, nil
	}
}

func (c *bridgeIPC) serve(ctx context.Context, event func(bridgeEvent), shutdown func()) error {
	for ctx.Err() == nil {
		raw, err := readBridgeFrame(c.conn)
		if errors.Is(err, errBridgeFrameSize) {
			return newBridgeError("INVALID_ARGUMENT", "Invalid IPC frame length")
		}
		if err != nil {
			return nil // A disconnected Main ends the companion lifecycle.
		}
		var envelope struct {
			Type string `json:"type"`
		}
		if err := decodeBridgeObject(raw, &envelope); err != nil {
			return newBridgeError("INVALID_ARGUMENT", "Invalid IPC JSON frame")
		}
		switch envelope.Type {
		case "result":
			var result bridgeResult
			if json.Unmarshal(raw, &result) != nil || !bridgeIdentifier(result.ID) ||
				(result.Error == nil) == (len(result.Value) == 0) ||
				(result.Error != nil && (result.Error.Code == "" || result.Error.Message == "")) {
				return newBridgeError("INVALID_ARGUMENT", "Invalid IPC result")
			}
			c.mu.Lock()
			received := c.pending[result.ID]
			delete(c.pending, result.ID)
			c.mu.Unlock()
			if received != nil {
				received <- result
			}
		case "event":
			var notice bridgeEvent
			if json.Unmarshal(raw, &notice) != nil || !bridgeIdentifier(notice.Stream) ||
				!bridgeIdentifier(notice.Event) || notice.Seq <= 0 || len(notice.Value) == 0 {
				return newBridgeError("INVALID_ARGUMENT", "Invalid IPC event")
			}
			if notice.Generation == c.generation {
				event(notice)
			}
		case "request":
			var request bridgeRequest
			if json.Unmarshal(raw, &request) != nil || !bridgeIdentifier(request.ID) {
				return newBridgeError("INVALID_ARGUMENT", "Invalid IPC control request")
			}
			result := bridgeResult{Type: "result", ID: request.ID}
			switch {
			case request.Generation != c.generation:
				result.Error = newBridgeError("STALE", "IPC generation has changed")
			case request.Op != "shutdown":
				result.Error = newBridgeError("UNSUPPORTED", "Unsupported desktop control request")
			default:
				shutdown()
				result.Value = json.RawMessage(`null`)
			}
			replyCtx, cancel := context.WithTimeout(ctx, time.Second)
			err := c.write(replyCtx, result)
			cancel()
			if err != nil || result.Error == nil {
				return nil
			}
		default:
			return newBridgeError("INVALID_ARGUMENT", "Unknown IPC frame type")
		}
	}
	return nil
}
