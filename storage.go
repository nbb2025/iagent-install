package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/gofrs/flock"
)

// Only device identity, account binding and the selected model live here.
// Conversation history belongs to Pi's SessionManager in the sessions directory.
type store struct {
	identity  *ecdh.PrivateKey
	dir, path string
	mu        sync.Mutex
	lock      *flock.Flock
	meta      map[string]string
}

func openStore(dir string) (*store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, "device.lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("这个目录已有本地客户端运行")
	}
	success := false
	defer func() {
		if !success {
			lock.Unlock()
		}
	}()
	file := filepath.Join(dir, "device.key")
	raw, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		key, e := ecdh.X25519().GenerateKey(rand.Reader)
		if e != nil {
			return nil, e
		}
		raw = key.Bytes()
		err = savePrivateFile(file, raw)
	}
	if err != nil {
		return nil, err
	}
	key, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	meta := map[string]string{}
	data, err := os.ReadFile(filepath.Join(dir, "device.json"))
	if err == nil {
		if err = json.Unmarshal(data, &meta); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	success = true
	return &store{identity: key, dir: dir, path: filepath.Join(dir, "sessions"), meta: meta, lock: lock}, nil
}
func (s *store) get(k string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta[k]
}
func (s *store) put(k, v string) error {
	return s.putAll(map[string]string{k: v})
}
func (s *store) putAll(values map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]string{}
	for k, v := range s.meta {
		next[k] = v
	}
	for k, v := range values {
		next[k] = v
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = savePrivateFile(filepath.Join(s.dir, "device.json"), data); err != nil {
		return err
	}
	s.meta = next
	return nil
}
func savePrivateFile(path string, data []byte) error {
	return saveFile(path, data, 0600)
}

func saveFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".iagent-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
