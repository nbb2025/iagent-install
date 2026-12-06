//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const codingPushPath = controlCodingPath + "push/dispatch"

type codingPushEvent struct {
	EventID    string `json:"eventId"`
	OwnerID    int64  `json:"ownerId"`
	Kind       string `json:"kind"`
	Chat       string `json:"chat"`
	TurnID     string `json:"turnId"`
	ApprovalID string `json:"approvalId,omitempty"`
}

type codingPushClient struct {
	origin   string
	client   *http.Client
	identity *ecdh.PrivateKey
	owner    int64
	events   chan codingPushEvent

	key   []byte
	until time.Time
}

func newCodingPushClient(origin string, client *http.Client, identity *ecdh.PrivateKey, owner int64) *codingPushClient {
	return &codingPushClient{origin: origin, client: client, identity: identity, owner: owner, events: make(chan codingPushEvent, 256)}
}

func codingPushKey(device *ecdh.PrivateKey, encodedServer string) ([]byte, error) {
	raw, err := b64.Strict().DecodeString(encodedServer)
	if err != nil {
		return nil, err
	}
	server, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, err
	}
	shared, err := device.ECDH(server)
	if err != nil {
		return nil, err
	}
	info := append(device.PublicKey().Bytes(), raw...)
	return hkdf.Key(sha256.New, shared, []byte("iagent.coding.push.v1"), string(info), sha256.Size)
}

func codingPushAuthorization(key []byte, device string, now time.Time, body []byte) string {
	seconds := strconv.FormatInt(now.Unix(), 10)
	canonical := strings.Join([]string{"POST", codingPushPath, device, seconds, digest(body)}, "\n")
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(canonical))
	return "IAgentDeviceV1 " + device + "." + seconds + "." + b64.EncodeToString(mac.Sum(nil))
}

func (p *codingPushClient) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.origin+controlCodingPath+"config", nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("push configuration HTTP %d", resp.StatusCode)
	}
	var config struct {
		PushServerPublicKey string `json:"pushServerPublicKey"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&config); err != nil {
		return errors.New("invalid push configuration")
	}
	key, err := codingPushKey(p.identity, config.PushServerPublicKey)
	if err != nil {
		return errors.New("push signing key is unavailable")
	}
	p.key, p.until = key, time.Now().Add(10*time.Minute)
	return nil
}

func (p *codingPushClient) dispatch(ctx context.Context, event codingPushEvent) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if time.Now().After(p.until) {
		if err := p.refresh(ctx); err != nil {
			return 0, err
		}
	}
	body, err := json.Marshal(event)
	if err != nil {
		return 0, err
	}
	device := b64.EncodeToString(p.identity.PublicKey().Bytes())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+codingPushPath, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", codingPushAuthorization(p.key, device, time.Now(), body))
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.until = time.Time{}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("push dispatch HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (p *codingPushClient) publish(kind, chat, turn, approval string) {
	if p == nil || !codexID(chat) || !codexID(turn) {
		return
	}
	switch kind {
	case "approval_required", "ask_user":
		if !codexID(approval) {
			return
		}
	case "turn_completed", "turn_failed":
		approval = ""
	default:
		return
	}
	id := digest([]byte(strings.Join([]string{kind, chat, turn, approval}, "\x00")))
	e := codingPushEvent{EventID: id, OwnerID: p.owner, Kind: kind, Chat: chat, TurnID: turn, ApprovalID: approval}
	select {
	case p.events <- e:
	default:
		log.Print("Codex push queue is full")
	}
}

func (p *codingPushClient) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-p.events:
			for attempt := 0; attempt < 3; attempt++ {
				status, err := p.dispatch(ctx, e)
				if err == nil || ctx.Err() != nil {
					break
				}
				if attempt == 2 || (status >= 400 && status < 500 && status != 401 && status != 403 && status != 429) {
					log.Printf("Codex push dispatch failed (HTTP %d)", status)
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(1<<attempt) * time.Second):
				}
			}
		}
	}
}
