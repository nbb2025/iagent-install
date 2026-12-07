package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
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

const codexKind = "codex"
const codexWorkspaceGrantsKey = "codexWorkspaces"

var errDeviceStoreBusy = errors.New("这个目录已有本地客户端运行")

func openStore(dir string) (*store, error) {
	if err := rejectCodexDataDir(dir); err != nil {
		return nil, err
	}
	return openDeviceStore(dir, func(meta map[string]string) error {
		if meta["deviceKind"] == codexKind || meta["deviceKind"] == desktopKind {
			return errors.New("use a separate standalone Agent data directory")
		}
		return nil
	})
}

func openDeviceStore(dir string, check func(map[string]string) error) (*store, error) {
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
		return nil, errDeviceStoreBusy
	}
	success := false
	defer func() {
		if !success {
			lock.Unlock()
		}
	}()
	meta, err := readDeviceMetadata(dir)
	if err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(meta); err != nil {
			return nil, err
		}
	}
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

	success = true
	return &store{identity: key, dir: dir, path: filepath.Join(dir, "sessions"), meta: meta, lock: lock}, nil
}
func readDeviceMetadata(dir string) (map[string]string, error) {
	meta := map[string]string{}
	data, err := os.ReadFile(filepath.Join(dir, "device.json"))
	if err == nil {
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(data, &fields); err != nil {
			return nil, err
		}
		for key, raw := range fields {
			if key == codexWorkspaceGrantsKey {
				var paths []string
				if err := json.Unmarshal(raw, &paths); err != nil {
					return nil, err
				}
				meta[key] = string(raw)
				continue
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, err
			}
			meta[key] = value
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return meta, nil
}

func bridgeStore(dir string) (*store, error) {
	if err := rejectCodexDataDir(dir); err != nil {
		return nil, newBridgeError("FORBIDDEN", "Use a separate PI-Desktop data directory")
	}
	resolved, err := resolveDataDir(dir)
	if err != nil {
		return nil, newBridgeError("INVALID_ARGUMENT", "Invalid companion data directory")
	}
	if config, err := os.UserConfigDir(); err == nil {
		standalone := filepath.Join(config, "iAgent Browser")
		if physical, err := resolveDataDir(standalone); err == nil {
			standalone = physical
		}
		if inside(standalone, resolved) {
			return nil, newBridgeError("FORBIDDEN", "Use a separate PI-Desktop data directory")
		}
	}
	check := func(meta map[string]string) error {
		if meta["deviceKind"] == codexKind || (meta["owner"] != "" && meta["deviceKind"] != desktopKind) || meta["connection"] != "" {
			return newBridgeError("FORBIDDEN", "Use a separate PI-Desktop data directory")
		}
		return nil
	}
	// Check a custom standalone directory before acquiring its device lock.
	meta, err := readDeviceMetadata(resolved)
	if err == nil {
		err = check(meta)
	}
	if err != nil {
		return nil, err
	}
	return openDeviceStore(resolved, check)
}

func deviceDirsOverlap(a, b string) bool { return inside(a, b) || inside(b, a) }

func deviceDirHasKind(dir, kind string) bool {
	for path := dir; ; path = filepath.Dir(path) {
		if meta, err := readDeviceMetadata(path); err == nil && meta["deviceKind"] == kind {
			return true
		}
		if filepath.Dir(path) == path {
			return false
		}
	}
}

func rejectCodexDataDir(dir string) error {
	path, err := resolveDataDir(dir)
	if err != nil {
		return err
	}
	if config, err := os.UserConfigDir(); err == nil {
		codexDir, err := resolveDataDir(filepath.Join(config, "iAgent Codex"))
		if err == nil && deviceDirsOverlap(codexDir, path) {
			return errors.New("use a separate Codex device data directory")
		}
	}
	if deviceDirHasKind(path, codexKind) {
		return errors.New("use a separate Codex device data directory")
	}
	return nil
}

// Resolve existing ancestors as well as an existing data directory.
func resolveDataDir(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for path := absolute; ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			relative, err := filepath.Rel(path, absolute)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, relative), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return "", err
		}
	}
}

func (s *store) deviceID() string {
	return b64.EncodeToString(s.identity.PublicKey().Bytes())
}

func (s *store) deviceOwner() int64 {
	owner, _ := strconv.ParseInt(s.get("owner"), 10, 64)
	return owner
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
	fields := make(map[string]any, len(next))
	if next[codexWorkspaceGrantsKey] != "" {
		delete(next, "codexWorkspace")
	}
	for key, value := range next {
		if key == codexWorkspaceGrantsKey {
			fields[key] = json.RawMessage(value)
		} else {
			fields[key] = value
		}
	}
	data, err := json.Marshal(fields)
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
	return saveFileReplacing(path, data, mode, os.Rename)
}

func saveFileReplacing(path string, data []byte, mode os.FileMode, replace func(string, string) error) error {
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
	return replace(f.Name(), path)
}
