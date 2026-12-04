package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type deviceRecord struct {
	Installation *deviceInstallation `json:"installation,omitempty"`
	Owner        int64               `json:"owner"`
	Hostname     string              `json:"hostname,omitempty"`
	Alias        string              `json:"alias,omitempty"`
	LastSeen     int64               `json:"lastSeen,omitempty"`
	RemoteRevoke bool                `json:"remoteRevoke,omitempty"`
}

// Older deployments stored only the numeric account ID for each device key.
func (r *deviceRecord) UnmarshalJSON(data []byte) error {
	type record deviceRecord
	if len(data) != 0 && data[0] == '{' {
		if err := json.Unmarshal(data, (*record)(r)); err != nil {
			return err
		}
	} else if err := json.Unmarshal(data, &r.Owner); err != nil {
		return err
	}
	if r.Owner <= 0 {
		return errors.New("设备登记文件无效")
	}
	return nil
}

func (r deviceRecord) display(id string) deviceInfo {
	name := r.Alias
	if name == "" {
		name = r.Hostname
	}
	if name == "" {
		name = "设备 " + id[:min(len(id), 6)]
	}
	return deviceInfo{ID: id, Name: name}
}

type listedDevice struct {
	deviceInfo
	Installation     *deviceInstallation `json:"installation,omitempty"`
	AvailableRelease string              `json:"availableRelease,omitempty"`
	Online           bool                `json:"online"`
	LastSeen         int64               `json:"lastSeen,omitempty"`
	RemoteRevoke     bool                `json:"remoteRevoke"`
}

func (r *enrollmentRegistry) metadataPath() string {
	return filepath.Join(filepath.Dir(r.path), "device-info.json")
}

func (r *enrollmentRegistry) saveMetadata() error {
	raw, err := json.Marshal(r.devices)
	if err != nil {
		return err
	}
	return savePrivateFile(r.metadataPath(), raw)
}

// devices.json remains the authoritative, rollback-compatible owner map.
// Display metadata can never establish a binding, including after an interrupted write.
// Caller holds registry.mu.
func (r *enrollmentRegistry) saveDevice(id string, record deviceRecord) error {
	old, exists := r.devices[id]
	if record.Owner == 0 {
		delete(r.devices, id)
	} else {
		r.devices[id] = record
	}
	err := r.saveMetadata()
	metadataSaved := err == nil
	if err == nil && old.Owner != record.Owner {
		owners := make(map[string]int64, len(r.devices))
		for key, d := range r.devices {
			owners[key] = d.Owner
		}
		raw, encodeErr := json.Marshal(owners)
		err = encodeErr
		if err == nil {
			err = savePrivateFile(r.path, raw)
		}
	}
	if err != nil {
		if exists {
			r.devices[id] = old
		} else {
			delete(r.devices, id)
		}
		if metadataSaved {
			if undoErr := r.saveMetadata(); undoErr != nil {
				log.Print("未能恢复设备显示信息")
			}
		}
	}
	return err
}

func (h *hub) list(w http.ResponseWriter, r *http.Request) {
	u, err := h.api.who(r.Context(), bearer(r))
	if err != nil {
		jsonReply(w, 401, map[string]string{"error": "请重新登录 iAgent"})
		return
	}
	hashes := releaseManifest(h.downloads)
	list := []listedDevice{}
	h.mu.Lock()
	h.registry.mu.Lock()
	for id, d := range h.registry.devices {
		if d.Owner == u.ID {
			list = append(list, listedDevice{deviceInfo: d.display(id), Online: h.devices[id] != nil, LastSeen: d.LastSeen,
				RemoteRevoke: d.RemoteRevoke, Installation: d.Installation, AvailableRelease: d.Installation.available(hashes)})
		}
	}
	h.registry.mu.Unlock()
	h.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if list[i].Online != list[j].Online {
			return list[i].Online
		}
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].ID < list[j].ID
	})
	jsonReply(w, 200, list)
}

func (h *hub) changeDevice(w http.ResponseWriter, r *http.Request) {
	u, err := h.api.who(r.Context(), bearer(r))
	if err != nil {
		jsonReply(w, 401, map[string]string{"error": "请重新登录 iAgent"})
		return
	}
	var input struct{ ID, Name string }
	if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input); err != nil || input.ID == "" {
		jsonReply(w, 400, map[string]string{"error": "设备信息无效"})
		return
	}
	rename := r.URL.Path == "/api/devices/rename"
	name := strings.TrimSpace(input.Name)
	if rename && (name == "" || utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, unicode.IsControl) != -1) {
		jsonReply(w, 400, map[string]string{"error": "请输入 1 至 64 个字符的设备名称"})
		return
	}
	h.mu.Lock()
	h.registry.mu.Lock()
	d := h.registry.devices[input.ID]
	if d.Owner != u.ID {
		h.registry.mu.Unlock()
		h.mu.Unlock()
		jsonReply(w, 404, map[string]string{"error": "设备未绑定到此账号"})
		return
	}
	live := h.devices[input.ID]
	if rename {
		d.Alias = name
		err = h.registry.saveDevice(input.ID, d)
	} else {
		err = h.registry.saveDevice(input.ID, deviceRecord{})
		if err == nil {
			delete(h.devices, input.ID)
			// Consumed installation commands cannot resurrect a removed binding.
			for key, t := range h.registry.keys {
				if t.device == input.ID {
					delete(h.registry.keys, key)
				}
			}
		}
	}
	h.registry.mu.Unlock()
	h.mu.Unlock()
	if err != nil {
		jsonReply(w, 500, map[string]string{"error": "设备登记保存失败"})
		return
	}
	if !rename && live != nil {
		_ = live.link.send(packet{Kind: "revoked"})
		live.link.close()
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}
