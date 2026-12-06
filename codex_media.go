//go:build !pi_desktop_bridge

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	codexMediaLimit = 16 << 20
	codexMediaChunk = 512 << 10
)

type codexUpload struct {
	ID, Name, MIME, Hash, Claim string
	Size                        int64
	Consumed                    bool
}

type codexUploadProgress struct {
	codexUpload
	peer    *peer
	peerID  string
	offset  int64
	started time.Time
}

type codexMedia struct {
	dir     string
	mu      sync.Mutex
	uploads map[string]*codexUploadProgress
}

func openCodexMedia(data, binding string) (*codexMedia, error) {
	dir := filepath.Join(data, "media", digest([]byte(binding)))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	m := &codexMedia{dir: dir, uploads: make(map[string]*codexUploadProgress)}
	for _, entry := range files {
		switch filepath.Ext(entry.Name()) {
		case ".part":
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		case ".image":
			id := strings.TrimSuffix(entry.Name(), ".image")
			item, err := m.metadata(id)
			var problem *engineProblem
			if item.Consumed || (errors.As(err, &problem) && problem.Code == "NOT_FOUND") {
				_ = os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
	return m, nil
}

func codexUploadID(id string) bool {
	raw, err := b64.Strict().DecodeString(id)
	return err == nil && len(raw) == 18
}

func (m *codexMedia) metadata(id string) (codexUpload, error) {
	var item codexUpload
	if !codexUploadID(id) {
		return item, codexProblem("INVALID_ARGUMENT", "Invalid Codex upload ID")
	}
	raw, err := os.ReadFile(filepath.Join(m.dir, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return item, codexProblem("NOT_FOUND", "The Codex attachment was not found")
	}
	if err != nil {
		return item, err
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return item, err
	}
	if item.ID != id || len(item.Hash) != 64 {
		return item, errors.New("invalid Codex attachment record")
	}
	return item, nil
}

func (m *codexMedia) save(item codexUpload) error {
	if err := savePrivateFile(filepath.Join(m.dir, item.ID+".json"), codexJSON(item)); err != nil {
		return err
	}
	return codexSyncDir(m.dir)
}

func (m *codexMedia) transfer(peer EnginePeer, q rpc) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q.Op == "media.upload.begin" {
		now := time.Now()
		for id, transfer := range m.uploads {
			if now.Sub(transfer.started) > 20*time.Minute {
				delete(m.uploads, id)
				_ = os.Remove(filepath.Join(m.dir, id+".part"))
			}
		}
		if len(m.uploads) >= 16 {
			return nil, codexProblem("BUSY", "Too many Codex uploads are in progress")
		}
		name, err := singleName(q.Name)
		if err != nil || q.Size <= 0 || q.Size > codexMediaLimit {
			return nil, codexProblem("INVALID_ARGUMENT", "Provide an image filename and a size up to 16 MiB")
		}
		switch q.MIME {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return nil, codexProblem("INVALID_ARGUMENT", "The attachment must be a PNG, JPEG, GIF, or WebP image")
		}
		id := randomID(18)
		path := filepath.Join(m.dir, id+".part")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return nil, err
		}
		m.uploads[id] = &codexUploadProgress{codexUpload: codexUpload{ID: id, Name: name, MIME: q.MIME, Size: q.Size, Hash: q.SHA256},
			peer: peer.transport, peerID: peer.PeerID, started: now}
		return map[string]any{"uploadId": id, "offset": 0, "maxChunkBytes": codexMediaChunk}, nil
	}
	id := firstNonEmpty(q.UploadID, q.Target)
	transfer := m.uploads[id]
	if transfer == nil || transfer.peerID != peer.PeerID || transfer.peer != peer.transport {
		if q.Op == "media.upload.finish" {
			if item, err := m.metadata(id); err == nil {
				return item.receipt(), nil
			}
		}
		if q.Op == "media.upload.abort" && transfer == nil {
			item, err := m.metadata(id)
			if err != nil || item.Claim == "" {
				if err == nil {
					_ = os.Remove(filepath.Join(m.dir, id+".json"))
					_ = os.Remove(filepath.Join(m.dir, id+".image"))
				}
				return true, nil
			}
			return nil, codexProblem("CONFLICT", "The attachment already belongs to an operation")
		}
		return nil, codexProblem("NOT_FOUND", "The Codex upload was not found")
	}
	part := filepath.Join(m.dir, id+".part")
	switch q.Op {
	case "media.upload.chunk":
		if q.Offset != transfer.offset || len(q.Data) > (codexMediaChunk+2)/3*4 {
			return nil, codexProblem("CONFLICT", "The upload offset or chunk size is invalid")
		}
		chunk, err := base64.StdEncoding.Strict().DecodeString(q.Data)
		if err != nil {
			chunk, err = b64.Strict().DecodeString(q.Data)
		}
		if err != nil || len(chunk) == 0 || len(chunk) > codexMediaChunk || q.Offset+int64(len(chunk)) > transfer.Size {
			return nil, codexProblem("INVALID_ARGUMENT", "Invalid Codex upload bytes")
		}
		f, err := os.OpenFile(part, os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		written, err := f.WriteAt(chunk, transfer.offset)
		closeErr := f.Close()
		transfer.offset += int64(written)
		if err != nil {
			return nil, err
		}
		return map[string]any{"uploadId": id, "offset": transfer.offset}, closeErr
	case "media.upload.finish":
		if transfer.offset != transfer.Size {
			return nil, codexProblem("CONFLICT", "The upload is incomplete")
		}
		raw, err := os.ReadFile(part)
		if err != nil {
			return nil, err
		}
		sum := digest(raw)
		if http.DetectContentType(raw) != transfer.MIME || (transfer.Hash != "" && !strings.EqualFold(transfer.Hash, sum)) ||
			(q.SHA256 != "" && !strings.EqualFold(q.SHA256, sum)) {
			return nil, codexProblem("INVALID_ARGUMENT", "The image type or SHA-256 does not match")
		}
		image := filepath.Join(m.dir, id+".image")
		if err := savePrivateFile(image, raw); err != nil {
			return nil, err
		}
		transfer.Hash = sum
		if err := m.save(transfer.codexUpload); err != nil {
			return nil, err
		}
		delete(m.uploads, id)
		_ = os.Remove(part)
		return transfer.receipt(), nil
	default: // media.upload.abort
		delete(m.uploads, id)
		_ = os.Remove(part)
		return true, nil
	}
}

func (a codexUpload) receipt() map[string]any {
	return map[string]any{"uploadId": a.ID, "attachmentId": a.ID, "sha256": a.Hash,
		"attachment": messageAttachment{Type: "image", Name: a.Name, MIME: a.MIME, UploadID: a.ID, SHA256: a.Hash}}
}

func (m *codexMedia) attachments(q rpc) ([]codexUpload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]codexUpload, 0, len(q.Attachments)+len(q.AttachmentIDs))
	if cap(items) > 8 {
		return nil, codexProblem("INVALID_ARGUMENT", "A Codex message supports up to eight staged images")
	}
	for _, attachment := range q.Attachments {
		if attachment.Data != "" || (attachment.Type != "" && attachment.Type != "image") {
			return nil, codexProblem("INVALID_ARGUMENT", "Stage image attachments with media.upload before sending")
		}
		item, err := m.metadata(firstNonEmpty(attachment.UploadID, attachment.ID))
		if err != nil {
			return nil, err
		}
		if attachment.SHA256 != "" && !strings.EqualFold(item.Hash, attachment.SHA256) {
			return nil, codexProblem("CONFLICT", "The attachment checksum changed")
		}
		items = append(items, item)
	}
	for _, id := range q.AttachmentIDs {
		item, err := m.metadata(id)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (m *codexMedia) claim(operation string, refs []codexUpload) ([]codexInput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	input := make([]codexInput, 0, len(refs))
	for _, ref := range refs {
		item, err := m.metadata(ref.ID)
		if err != nil {
			return nil, err
		}
		if item.Consumed || (item.Claim != "" && item.Claim != operation) {
			return nil, codexProblem("CONFLICT", "The attachment already belongs to an operation")
		}
		path := filepath.Join(m.dir, item.ID+".image")
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() != item.Size {
			return nil, codexProblem("NOT_FOUND", "The staged Codex image is unavailable")
		}
		input = append(input, codexInput{Type: "localImage", Path: path})
	}
	for _, ref := range refs {
		ref.Claim = operation
		if err := m.save(ref); err != nil {
			return nil, err
		}
	}
	return input, nil
}

func (m *codexMedia) settle(operation string, refs []string, consumed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range refs {
		a, err := m.metadata(id)
		if err != nil || a.Claim != operation {
			continue
		}
		a.Claim, a.Consumed = "", consumed
		if err := m.save(a); err == nil && consumed {
			_ = os.Remove(filepath.Join(m.dir, a.ID+".image"))
		}
	}
}

func (m *codexMedia) detach(peer EnginePeer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, transfer := range m.uploads {
		if transfer.peerID == peer.PeerID && transfer.peer == peer.transport {
			delete(m.uploads, id)
			_ = os.Remove(filepath.Join(m.dir, id+".part"))
		}
	}
}
