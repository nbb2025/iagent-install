package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The registry holds account bindings and display/presence metadata.
// Pending installation keys live in memory. A retry can finish the same enrollment.
type installationKey struct {
	owner   int64
	expires time.Time
	device  string
	private *ecdh.PrivateKey
}
type enrollmentRegistry struct {
	mu      sync.Mutex
	path    string
	devices map[string]deviceRecord
	keys    map[[32]byte]*installationKey
}

func openRegistry(dir string) (*enrollmentRegistry, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	r := &enrollmentRegistry{path: filepath.Join(dir, "devices.json"), devices: map[string]deviceRecord{}, keys: map[[32]byte]*installationKey{}}
	raw, err := os.ReadFile(r.path)
	if err == nil {
		err = json.Unmarshal(raw, &r.devices)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if r.devices == nil {
		return nil, errors.New("设备登记文件无效")
	}
	metadata, err := os.ReadFile(r.metadataPath())
	if err == nil {
		var details map[string]deviceRecord
		if err := json.Unmarshal(metadata, &details); err != nil {
			return nil, err
		}
		for id, record := range details {
			if bound, ok := r.devices[id]; ok && bound.Owner == record.Owner {
				r.devices[id] = record
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return r, nil
}

func (r *enrollmentRegistry) issue(uid int64) (string, time.Time, error) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", time.Time{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for k, t := range r.keys {
		if !now.Before(t.expires) {
			delete(r.keys, k)
		}
	}
	key := "iab_" + b64.EncodeToString(private.PublicKey().Bytes())
	expires := now.Add(15 * time.Minute)
	r.keys[sha256.Sum256([]byte(key))] = &installationKey{owner: uid, expires: expires, private: private}
	return key, expires, nil
}

func (r *enrollmentRegistry) redeem(key, device, proof string, localOwner int64) (int64, error) {
	pub, err := b64.DecodeString(device)
	if err != nil || len(pub) != 32 || b64.EncodeToString(pub) != device {
		return 0, errors.New("设备身份无效")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.keys[sha256.Sum256([]byte(key))]
	if t == nil || !time.Now().Before(t.expires) || (t.device != "" && t.device != device) {
		return 0, errors.New("安装 key 已失效，请在工作台重新添加设备")
	}
	channel, err := keysFor(t.private, device, "enrollment", true)
	if err != nil {
		return 0, errors.New("设备身份无效")
	}
	box, err := b64.DecodeString(proof)
	if err != nil {
		return 0, errors.New("设备签名无效")
	}
	plain, err := channel.open(box)
	if err != nil || string(plain) != key {
		return 0, errors.New("设备身份验证失败")
	}
	owner := r.devices[device].Owner
	if (owner != 0 && owner != t.owner) || (localOwner != 0 && localOwner != t.owner) {
		return 0, errors.New("这台设备已绑定其他账号")
	}
	if owner == 0 {
		if err := r.saveDevice(device, deviceRecord{Owner: t.owner}); err != nil {
			return 0, errors.New("保存设备登记失败")
		}
	}
	t.device = device
	return t.owner, nil
}

type agentSettings struct {
	Web         string   `json:"web"`
	API         string   `json:"api"`
	Origins     []string `json:"origins"`
	Port        int      `json:"port"`
	STUN        string   `json:"stun"`
	Certificate string   `json:"certificate,omitempty"`
	MultiRelay  bool     `json:"multiRelay,omitempty"`
}

//go:embed install/install.sh
var installer string

//go:embed install/install.ps1
var installerWindows string

func powershellArg(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func shellArg(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func pinnedDownload(pin string, quote func(string) string) string {
	if pin != "" {
		return " -k --pinnedpubkey " + quote(pin)
	}
	return ""
}

func powershellBootstrap(url, pin, args string) string {
	// The assignment captures the script body. Print feedback before it and keep curl's meter quiet.
	return "Write-Host 'Downloading the iAgent setup script…'; $s = curl.exe -fsS" + pinnedDownload(pin, powershellArg) + " " + powershellArg(url) +
		"; if ($LASTEXITCODE -eq 0 -and $s) { & ([scriptblock]::Create(($s -join [Environment]::NewLine)))" +
		args + " } else { throw 'Could not download the iAgent script.' }"
}

func (h *hub) issueKey(w http.ResponseWriter, r *http.Request) {
	u, err := h.api.who(r.Context(), bearer(r))
	if err != nil {
		jsonReply(w, 401, map[string]string{"error": "请先登录 iAgent"})
		return
	}
	key, expires, err := h.registry.issue(u.ID)
	if err != nil {
		jsonReply(w, 500, map[string]string{"error": "生成安装 key 失败"})
		return
	}
	site := h.installSite
	options := pinnedDownload(h.installPin, shellArg)
	command := `(printf '%s\n' '正在下载安装脚本…' >&2; iagent_setup=$(mktemp) || exit; trap 'rm -f "$iagent_setup"' EXIT; curl -fsS` + options + " " + shellArg(site+"/install.sh") + ` -o "$iagent_setup" && IAGENT_BIND_KEY=` + shellArg(key) + ` sh "$iagent_setup" ` + shellArg(site)
	if h.installPin != "" {
		command += " " + shellArg(h.installPin)
	}
	command += ")"
	winArgs := " -Site " + powershellArg(site) + " -BindKey " + powershellArg(key)
	if h.installPin != "" {
		winArgs += " -Pin " + powershellArg(h.installPin)
	}
	windows := powershellBootstrap(site+"/install.ps1", h.installPin, winArgs)
	receipt := sha256.Sum256([]byte(key))
	jsonReply(w, 201, map[string]any{"command": command, "windowsCommand": windows, "expiresAt": expires.UTC(), "receipt": hex.EncodeToString(receipt[:])})
}

func (h *hub) enrollmentStatus(w http.ResponseWriter, r *http.Request) {
	u, err := h.api.who(r.Context(), bearer(r))
	if err != nil {
		jsonReply(w, 401, map[string]string{"error": "请先登录 iAgent"})
		return
	}
	var query struct{ Receipt string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&query) != nil || len(query.Receipt) != sha256.Size*2 {
		jsonReply(w, 400, map[string]string{"error": "安装进度编号无效"})
		return
	}
	var digest [sha256.Size]byte
	if _, err := hex.Decode(digest[:], []byte(query.Receipt)); err != nil {
		jsonReply(w, 400, map[string]string{"error": "安装进度编号无效"})
		return
	}
	h.registry.mu.Lock()
	ticket := h.registry.keys[digest]
	valid := ticket != nil && ticket.owner == u.ID && time.Now().Before(ticket.expires)
	var device string
	if valid {
		device = ticket.device
	}
	h.registry.mu.Unlock()
	if !valid {
		jsonReply(w, 200, map[string]string{"state": "expired"})
		return
	}
	if device == "" {
		jsonReply(w, 200, map[string]string{"state": "waiting"})
		return
	}
	h.mu.Lock()
	online := h.devices[device]
	h.mu.Unlock()
	if online != nil && online.owner == u.ID {
		jsonReply(w, 200, map[string]any{"state": "online", "device": online.deviceInfo})
	} else {
		jsonReply(w, 200, map[string]string{"state": "bound"})
	}
}

func (h *hub) redeemKey(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Device string
		Proof  string
		Owner  int64
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&input) != nil {
		jsonReply(w, 400, map[string]string{"error": "设备信息无效"})
		return
	}
	uid, err := h.registry.redeem(bearer(r), input.Device, input.Proof, input.Owner)
	if err != nil {
		jsonReply(w, 403, map[string]string{"error": err.Error()})
		return
	}
	jsonReply(w, 200, map[string]any{"owner": uid, "settings": h.agentConfig})
}

func workbenchClient(cert string) (*http.Client, error) {
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if cert != "" {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(cert)) {
			return nil, errors.New("工作台证书无效")
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		client.Transport = tr
	}
	return client, nil
}

type localBinding struct {
	owner    int64
	settings agentSettings
	identity *ecdh.PrivateKey
}

func (b *localBinding) device() string {
	return b64.EncodeToString(b.identity.PublicKey().Bytes())
}

func bindingFromMetadata(identity *ecdh.PrivateKey, metadata map[string]string) (*localBinding, error) {
	if metadata["owner"] == "" {
		return nil, nil
	}
	owner, err := strconv.ParseInt(metadata["owner"], 10, 64)
	if err != nil || owner <= 0 {
		return nil, errors.New("本机绑定记录无效")
	}
	b := &localBinding{owner: owner, identity: identity}
	if cfg := metadata["connection"]; cfg != "" {
		if err := json.Unmarshal([]byte(cfg), &b.settings); err != nil {
			return nil, err
		}
		if b.settings.Port <= 0 || b.settings.Port > 65535 || b.settings.Web == "" {
			return nil, errors.New("本机连接配置无效")
		}
	}
	return b, nil
}

func readLocalBinding(data string) (*localBinding, error) {
	raw, err := os.ReadFile(filepath.Join(data, "device.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var metadata map[string]string
	if err = json.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	if metadata["owner"] == "" {
		return nil, nil
	}
	raw, err = os.ReadFile(filepath.Join(data, "device.key"))
	if err != nil {
		return nil, err
	}
	identity, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	return bindingFromMetadata(identity, metadata)
}

func enroll(ctx context.Context, s *store, site, cert string, keyReader io.Reader) error {
	existing, err := bindingFromMetadata(s.identity, s.meta)
	if err != nil {
		return err
	}
	var owner int64
	if existing != nil {
		owner = existing.owner
	}
	binding, err := redeemBinding(ctx, s.identity, owner, site, cert, keyReader)
	if err != nil {
		return err
	}
	if err = writeBinding(s, binding); err != nil {
		return err
	}
	fmt.Println(binding.settings.Port)
	return nil
}

func writeBinding(s *store, binding *localBinding) error {
	settings, _ := json.Marshal(binding.settings)
	return s.putAll(map[string]string{"owner": fmt.Sprint(binding.owner), "connection": string(settings)})
}

func redeemBinding(ctx context.Context, identity *ecdh.PrivateKey, existing int64, site, cert string, keyReader io.Reader) (*localBinding, error) {

	raw, err := io.ReadAll(io.LimitReader(keyReader, 128))
	key := strings.TrimSpace(string(raw))
	controlPlane := strings.HasPrefix(key, "iac_") && len(key) == 80 && key[47] == '.'
	if err != nil || (!controlPlane && (len(key) != 47 || !strings.HasPrefix(key, "iab_"))) {
		return nil, errors.New("请从工作台复制完整的设备安装命令")
	}
	client, err := workbenchClient(cert)
	if err != nil {
		return nil, err
	}
	result, status, err := redeemDeviceKey(ctx, client, identity, existing, site, key, controlPlane)
	if err != nil {
		return nil, err
	}
	if status != 200 || result.Owner <= 0 {
		if result.Error != "" {
			return nil, errors.New(result.Error)
		}
		return nil, errors.New("工作台未接受本次绑定")
	}
	if existing != 0 && existing != result.Owner {
		return nil, errors.New("这台设备已绑定其他账号")
	}
	if controlPlane != result.Settings.MultiRelay {
		return nil, errors.New("工作台返回的连接模式无效")
	}
	result.Settings.Web = site
	result.Settings.Certificate = cert
	if result.Settings.Port <= 0 || result.Settings.Port > 65535 {
		return nil, errors.New("工作台返回的端口无效")
	}
	return &localBinding{owner: result.Owner, settings: result.Settings, identity: identity}, nil
}

func readCodingKey(input io.Reader) (string, error) {
	// Read only the first line so an interactive stdin does not require EOF.
	reader := bufio.NewReader(io.LimitReader(input, 128))
	line, err := reader.ReadString('\n')
	key := strings.TrimSpace(line)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if len(key) != 80 || !strings.HasPrefix(key, "iac_") || key[47] != '.' || !bridgeIdentifier(key) || strings.ContainsAny(key, " \t") {
		return "", errors.New("invalid coding device key")
	}
	return key, nil
}

type deviceKeyResponse struct {
	Owner    int64
	Settings agentSettings
	Error    string
}

func redeemDeviceKey(ctx context.Context, client *http.Client, identity *ecdh.PrivateKey, owner int64, site, key string, controlPlane bool) (deviceKeyResponse, int, error) {
	var result deviceKeyResponse
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	path := "/api/device-keys/redeem"
	if controlPlane {
		path = controlCodingPath + "device-key/redeem"
	}
	channel, err := keysFor(identity, key[4:47], "enrollment", false)
	if err != nil {
		return result, 0, errors.New("安装 key 无效")
	}
	body, _ := json.Marshal(map[string]any{"device": b64.EncodeToString(identity.PublicKey().Bytes()), "owner": owner, "proof": b64.EncodeToString(channel.seal([]byte(key)))})
	req, err := http.NewRequestWithContext(ctx, "POST", site+path, bytes.NewReader(body))
	if err != nil {
		return result, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return result, 0, fmt.Errorf("无法连接工作台: %w", err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&result); err != nil {
		return result, resp.StatusCode, errors.New("工作台返回的绑定信息无效")
	}
	return result, resp.StatusCode, nil
}
