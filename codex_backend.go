//go:build !pi_desktop_bridge

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

var codexCapabilities = []string{
	"sessions.list", "sessions.fork", "history.v2", "turn.send", "turn.queue", "turn.steer", "turn.stop",
	"approval.tool", "approval.ask", "approval.human-command", "workspace.roots", "files.read", "git.review",
	"media.upload", "actions.v1", "attention.v1", "push.v1", "model.iagent-catalog",
}

const (
	codexModeNative = "engine-config"
	codexModeIagent = "iagent"
)

type codexThreadOwner string

const (
	codexNativeOwner codexThreadOwner = "native"
	codexIagentOwner codexThreadOwner = "iagent"
)

func codexProblem(code, message string) *engineProblem {
	return &engineProblem{Code: code, Message: message}
}

func codexID(value string) bool {
	return bridgeIdentifier(value) && !strings.ContainsAny(value, "\t ")
}

func codexNativeProblem(err error) error {
	var native *codexNativeError
	if !errors.As(err, &native) {
		return err
	}
	msg := strings.ToLower(native.Message)
	switch {
	case native.Code == -32600 && strings.Contains(msg, "already has an active writer"):
		return &engineProblem{Code: "CONFLICT", Message: "Another Codex client holds the thread writer",
			Reason: "thread_writer", CanRead: true, CanFork: true}
	case native.Code == -32601:
		return codexProblem("UNSUPPORTED", "The installed Codex app server does not implement this operation")
	case strings.Contains(msg, "no rollout") || strings.Contains(msg, "not found") || strings.Contains(msg, "not materialized"):
		return codexProblem("NOT_FOUND", "The Codex thread or item could not be found")
	case strings.Contains(msg, "expected turn") || strings.Contains(msg, "not active") || strings.Contains(msg, "turn mismatch"):
		return codexProblem("STALE", "The active Codex turn changed")
	case strings.Contains(msg, "active turn") || strings.Contains(msg, "in progress") || strings.Contains(msg, "is closing; retry thread/resume"):
		return codexProblem("BUSY", "The Codex thread has active work")
	case strings.Contains(msg, "permission") || strings.Contains(msg, "sandbox"):
		return codexProblem("FORBIDDEN", "Codex refused the workspace permission policy")
	case native.Code == -32600 || native.Code == -32602:
		return codexProblem("INVALID_ARGUMENT", "Codex rejected the request")
	default:
		return codexProblem("ENGINE_UNAVAILABLE", "The Codex app server could not complete the request")
	}
}

type codexWorkspace struct {
	project project
	info    os.FileInfo
}

func codexProjectID(path string) string { return "codex-" + digest([]byte(pathKey(path)))[:24] }

func validateCodexRoot(workspace, dataDir, codexHome, userHome string) (codexWorkspace, error) {
	path, err := canonical(workspace)
	if err != nil {
		return codexWorkspace{}, codexProblem("INVALID_ARGUMENT", "Select an existing workspace directory")
	}
	forbidden := codexProblem("FORBIDDEN", "Select a project directory outside private device and system locations")
	workspace = filepath.Clean(workspace)
	if physical, err := resolveDataDir(userHome); err == nil {
		userHome = physical
	}
	if filepath.Dir(path) == path || inside(path, userHome) || deviceDirsOverlap(path, dataDir) || deviceDirsOverlap(workspace, dataDir) {
		return codexWorkspace{}, forbidden
	}
	if deviceDirsOverlap(path, codexHome) || deviceDirsOverlap(workspace, codexHome) {
		// Codex worktrees are grouped beneath worktrees/<id>/<checkout>.
		worktrees := filepath.Join(codexHome, "worktrees")
		checkout := func(p string) bool {
			rel, err := filepath.Rel(worktrees, p)
			return err == nil && filepath.IsLocal(rel) && filepath.Dir(rel) != "."
		}
		if !checkout(path) || (inside(codexHome, workspace) && !checkout(workspace)) {
			return codexWorkspace{}, forbidden
		}
	}
	protected := []string{"/bin", "/sbin", "/usr", "/System", "/Library", "/Applications", "/etc", "/var", "/private/etc", "/private/var",
		"/dev", "/proc", "/sys", "/run", "/boot", "/opt/homebrew"}
	if path == "/tmp" || path == "/private/tmp" {
		return codexWorkspace{}, forbidden
	}
	if runtime.GOOS == "windows" {
		volume := filepath.VolumeName(path) + string(filepath.Separator)
		protected = []string{os.Getenv("SystemRoot"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramData")}
		for _, name := range []string{"Windows", "Program Files", "Program Files (x86)", "ProgramData", "System Volume Information", "$Recycle.Bin", "Recovery"} {
			protected = append(protected, filepath.Join(volume, name))
		}
	}
	for _, name := range []string{".ssh", ".gnupg", ".aws", ".kube", ".config", "Library", "AppData"} {
		private := filepath.Join(userHome, name)
		if !inside(private, codexHome) || !inside(codexHome, path) {
			protected = append(protected, private)
		}
	}
	if defaultHome := filepath.Join(userHome, ".codex"); pathKey(defaultHome) != pathKey(codexHome) {
		protected = append(protected, defaultHome)
	}
	for _, blocked := range protected {
		if blocked != "" && (deviceDirsOverlap(blocked, path) || deviceDirsOverlap(blocked, workspace)) {
			return codexWorkspace{}, forbidden
		}
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return codexWorkspace{}, codexProblem("INVALID_ARGUMENT", "Select an existing workspace directory")
	}
	return codexWorkspace{project: project{ID: codexProjectID(path), Name: filepath.Base(path), Path: path}, info: info}, nil
}

func (w codexWorkspace) verify() error {
	root, err := canonical(w.project.Path)
	if err != nil || pathKey(root) != pathKey(w.project.Path) {
		return codexProblem("FORBIDDEN", "The granted workspace moved")
	}
	info, err := os.Stat(root)
	if err != nil || !os.SameFile(w.info, info) {
		return codexProblem("FORBIDDEN", "The granted workspace was replaced")
	}
	return nil
}

func (w codexWorkspace) resolve(path string) (string, error) {
	if err := w.verify(); err != nil {
		return "", err
	}
	actual, err := canonical(path)
	if err != nil || !inside(w.project.Path, actual) {
		return "", codexProblem("FORBIDDEN", "The thread is outside the granted workspace")
	}
	return actual, nil
}

type codexWorkspaces struct {
	mu             sync.RWMutex
	storage        *store
	home, userHome string
	grants         []string
	roots          map[string]codexWorkspace
}

func codexWorkspaceGrants(s *store) []string {
	paths := []string{}
	if value := s.get(codexWorkspaceGrantsKey); value != "" {
		// readDeviceMetadata already validated the array.
		_ = json.Unmarshal([]byte(value), &paths)
		if paths == nil {
			return []string{}
		}
	} else if path := s.get("codexWorkspace"); path != "" {
		paths = append(paths, path)
	}
	return paths
}

func addCodexGrant(paths []string, path string) []string {
	if !slices.ContainsFunc(paths, func(granted string) bool { return pathKey(granted) == pathKey(path) }) {
		paths = append(paths, path)
	}
	return paths
}

func newCodexWorkspaces(s *store, home string) (*codexWorkspaces, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	grants := codexWorkspaceGrants(s)
	if s.get(codexWorkspaceGrantsKey) == "" {
		if err := s.put(codexWorkspaceGrantsKey, string(codexJSON(grants))); err != nil {
			return nil, err
		}
	}
	w := &codexWorkspaces{storage: s, home: home, userHome: userHome, grants: grants, roots: make(map[string]codexWorkspace)}
	w.discover(append(slices.Clone(grants), codexConfigProjects(home)...))
	return w, nil
}

// Caller holds w.mu. Keep the original file identity when a location is rediscovered.
func (w *codexWorkspaces) existing(root codexWorkspace) codexWorkspace {
	if prior, ok := w.roots[root.project.ID]; ok {
		return prior
	}
	for _, prior := range w.roots {
		if os.SameFile(prior.info, root.info) {
			return prior
		}
	}
	return root
}

func (w *codexWorkspaces) discover(paths []string) {
	seen := make(map[string]bool)
	for _, path := range paths {
		if !filepath.IsAbs(path) || seen[pathKey(path)] {
			continue
		}
		seen[pathKey(path)] = true
		root, err := validateCodexRoot(path, w.storage.dir, w.home, w.userHome)
		if err == nil {
			w.mu.Lock()
			if prior, pinned := w.roots[codexProjectID(path)]; !pinned || prior.project.ID == root.project.ID {
				root = w.existing(root)
				w.roots[root.project.ID] = root
			}
			w.mu.Unlock()
		}
	}
}

func (w *codexWorkspaces) grant(path string) (codexWorkspace, error) {
	root, err := validateCodexRoot(path, w.storage.dir, w.home, w.userHome)
	if err != nil {
		return codexWorkspace{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	root = w.existing(root)
	if err := root.verify(); err != nil {
		return codexWorkspace{}, err
	}
	grants := addCodexGrant(w.grants, root.project.Path)
	if err := w.storage.put(codexWorkspaceGrantsKey, string(codexJSON(grants))); err != nil {
		return codexWorkspace{}, err
	}
	w.grants, w.roots[root.project.ID] = grants, root
	return root, nil
}

func (w *codexWorkspaces) snapshot() []codexWorkspace {
	w.mu.RLock()
	roots := make([]codexWorkspace, 0, len(w.roots))
	for _, root := range w.roots {
		roots = append(roots, root)
	}
	w.mu.RUnlock()
	roots = slices.DeleteFunc(roots, func(root codexWorkspace) bool { return root.verify() != nil })
	slices.SortFunc(roots, func(a, b codexWorkspace) int {
		return strings.Compare(pathKey(a.project.Path), pathKey(b.project.Path))
	})
	names := make(map[string]int, len(roots))
	for _, root := range roots {
		names[pathKey(root.project.Name)]++
	}
	for i, root := range roots {
		if names[pathKey(root.project.Name)] > 1 {
			roots[i].project.Name = filepath.Base(filepath.Dir(root.project.Path)) + "/" + root.project.Name
		}
	}
	return roots
}

func (w *codexWorkspaces) resolveThread(cwd string) (codexWorkspace, string, error) {
	actual, err := canonical(cwd)
	if err != nil {
		return codexWorkspace{}, "", codexProblem("FORBIDDEN", "The Codex thread has no available workspace")
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	var closest codexWorkspace
	alias := pathKey(cwd) != pathKey(actual)
	for _, root := range w.roots {
		if alias {
			if rel, err := filepath.Rel(root.project.Path, cwd); err == nil && (rel == "." || filepath.IsLocal(rel)) {
				if err := root.verify(); err != nil {
					return codexWorkspace{}, "", err
				}
			}
		}
		if len(root.project.Path) > len(closest.project.Path) && inside(root.project.Path, actual) {
			closest = root
		}
	}
	if closest.project.ID == "" {
		return codexWorkspace{}, "", codexProblem("FORBIDDEN", "The Codex thread is outside the authorized workspaces")
	}
	if err := closest.verify(); err != nil {
		return codexWorkspace{}, "", err
	}
	return closest, actual, nil
}

func (w *codexWorkspaces) checkTarget(q rpc) (codexWorkspace, error) {
	if q.params["cwd"] != nil || q.params["rootPath"] != nil {
		return codexWorkspace{}, codexProblem("FORBIDDEN", "Use an authorized Codex workspace ID")
	}
	id := firstNonEmpty(q.Project, q.RootID)
	if id == "" {
		return codexWorkspace{}, nil
	}
	w.mu.RLock()
	root, ok := w.roots[id]
	w.mu.RUnlock()
	if !ok || (q.RootID != "" && q.RootID != id) {
		return codexWorkspace{}, codexProblem("FORBIDDEN", "This device has no grant for the requested workspace")
	}
	return root, root.verify()
}

func codexConfigProjects(home string) []string {
	file, err := os.Open(filepath.Join(home, "config.toml"))
	if err != nil {
		return nil
	}
	defer file.Close()
	var config struct{ Projects map[string]any }
	if _, err := toml.NewDecoder(io.LimitReader(file, 4<<20)).Decode(&config); err != nil {
		return nil
	}
	paths := make([]string, 0, len(config.Projects))
	for path := range config.Projects {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

type codexThreadState struct {
	writer     *codexRPC
	writerRoot string
	route      *codexResponseRoute
	warmUntil  time.Time
	active     string
	phase      string
	local      uint64

	historyRead sync.Mutex
	history     codexHistoryState
	approvals   map[string]*codexApproval
	model       string
	turnModels  map[string]string
	rerouted    map[string]bool
}

// Caller holds the backend mutex when updating thread or turn models.
func (s *codexThreadState) rememberThreadModel(model string) {
	s.model = firstNonEmpty(model, s.model)
}

func (s *codexThreadState) rememberTurnModel(turn codexTurn, reported, fallback string) bool {
	if !codexID(turn.ID) || s.rerouted[turn.ID] {
		return false
	}
	model := firstNonEmpty(turn.model(), reported, s.turnModels[turn.ID], fallback)
	if model == s.turnModels[turn.ID] {
		return false
	}
	s.turnModels[turn.ID] = model
	return true
}

type codexBackend struct {
	ctx        context.Context
	supervisor *codexSupervisor
	storage    *store
	workspaces *codexWorkspaces
	api        *upstream
	proxy      *codexResponsesProxy
	ledger     *codexActionLedger
	media      *codexMedia
	push       *codingPushClient
	owner      int64
	version    string

	iagentMu      sync.Mutex
	iagent        *codexSupervisor
	iagentHome    string
	iagentGate    chan struct{}
	iagentStarted chan struct{}

	mu            sync.Mutex
	threads       map[string]*codexThreadState
	threadOwner   map[string]codexThreadOwner
	iagentThreads map[string]codexIagentThread
	revision      uint64
	actionChange  chan struct{}
	historyReads  historyReads
	events        chan EngineEvent
	done          chan struct{}
	files         bridgeBackend // Reuse the os.Root workspace file validation.
}

var _ EnginePort = (*codexBackend)(nil)

func newCodexBackend(ctx context.Context, s *codexSupervisor, storage *store, workspaces *codexWorkspaces, origin, version string, push *codingPushClient, api *upstream) (*codexBackend, error) {
	owner := storage.deviceOwner()
	binding := origin + "\n" + storage.get("owner") + "\n" + storage.deviceID()
	ledger, err := openCodexLedger(storage.dir, binding)
	if err != nil {
		return nil, err
	}
	media, err := openCodexMedia(storage.dir, binding)
	if err != nil {
		return nil, err
	}
	b := &codexBackend{ctx: ctx, supervisor: s, storage: storage, workspaces: workspaces, api: api, ledger: ledger, media: media, push: push,
		owner: owner, version: version, actionChange: make(chan struct{}), threads: make(map[string]*codexThreadState),
		iagentHome: filepath.Join(storage.dir, "iagent-codex-home"), iagentGate: make(chan struct{}, 1), iagentStarted: make(chan struct{}),
		threadOwner: make(map[string]codexThreadOwner), iagentThreads: make(map[string]codexIagentThread),
		events: make(chan EngineEvent, 256), done: make(chan struct{})}
	if data, err := os.ReadFile(b.iagentThreadFile()); err == nil {
		if err := json.Unmarshal(data, &b.iagentThreads); err != nil || b.iagentThreads == nil {
			return nil, errors.New("invalid iAgent thread metadata")
		}
		for chat := range b.iagentThreads {
			b.threadOwner[chat] = codexIagentOwner
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	proxy, err := startCodexResponsesProxy(ctx, api)
	if err != nil {
		return nil, err
	}
	b.proxy = proxy
	if err := b.restoreIagent(); err != nil {
		proxy.close()
		return nil, err
	}
	go b.runEvents()
	return b, nil
}

func (b *codexBackend) Descriptor() EngineDescriptor {
	return EngineDescriptor{DeviceKind: codexKind, Engine: codexKind, ModelMode: codexModeNative, EngineVersion: b.version,
		HistoryVersion: 2, StructuredErrors: true, Capabilities: codexCapabilities}
}

func (b *codexBackend) restoreIagent() error {
	info, err := os.Lstat(b.iagentHome)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return codexProblem("FORBIDDEN", "The isolated Codex home must be a private directory")
	}
	entries, err := os.ReadDir(b.iagentHome)
	if err != nil || len(entries) == 0 {
		return err
	}
	_, err = b.startIagent()
	return err
}

func (b *codexBackend) startIagent() (*codexSupervisor, error) {
	b.iagentMu.Lock()
	defer b.iagentMu.Unlock()
	if b.iagent != nil {
		return b.iagent, nil
	}
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	if err := codexPrivateDir(b.iagentHome); err != nil {
		return nil, codexProblem("FORBIDDEN", "Could not open the private iAgent Codex home")
	}
	home, err := canonical(b.iagentHome)
	if err != nil || deviceDirsOverlap(home, b.supervisor.home) || pathKey(home) != pathKey(b.iagentHome) {
		return nil, codexProblem("FORBIDDEN", "The iAgent Codex home must be isolated from the local Codex home")
	}
	s, err := launchCodexSupervisor(b.ctx, b.supervisor.binary, home, false, true, b.iagentGate)
	if err != nil {
		return nil, err
	}
	b.iagent = s
	close(b.iagentStarted)
	return s, nil
}

func (b *codexBackend) iagentSupervisor() *codexSupervisor {
	b.iagentMu.Lock()
	defer b.iagentMu.Unlock()
	return b.iagent
}

type codexIagentModel struct {
	Group         int64  `json:"group"`
	GroupName     string `json:"groupName"`
	Model         string `json:"model"`
	ThinkingLevel string `json:"thinkingLevel"`
	Provider      string `json:"provider"`
}

type codexIagentThread struct {
	codexIagentModel
	Turns map[string]codexIagentModel `json:"turns,omitempty"`
}

type codexIagentRun struct {
	codexIagentModel
	binding codexRouteBinding
	route   *codexResponseRoute
}

func (b *codexBackend) iagentThreadFile() string {
	return filepath.Join(b.storage.dir, "iagent-threads.json")
}

func (b *codexBackend) iagentThread(chat string) codexIagentThread {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.iagentThreads[chat]
}

// Isolated mutations and turn events hold the iAgent supervisor's gate.
func (b *codexBackend) saveIagentThread(chat string, record codexIagentThread) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	threads := maps.Clone(b.iagentThreads)
	threads[chat] = record
	if err := saveFileReplacing(b.iagentThreadFile(), codexJSON(threads), 0600, codexAtomicReplace); err != nil {
		return err
	}
	b.iagentThreads = threads
	return codexSyncDir(b.storage.dir)
}

func (b *codexBackend) rememberIagentTurn(chat, turn string) {
	record := b.iagentThread(chat)
	if record.Group == 0 || record.Turns[turn].Group != 0 {
		return
	}
	turns := make(map[string]codexIagentModel, len(record.Turns)+1)
	maps.Copy(turns, record.Turns)
	turns[turn] = record.codexIagentModel
	record.Turns = turns
	if err := b.saveIagentThread(chat, record); err != nil {
		log.Printf("Codex iAgent turn attribution could not be persisted")
	}
}

func (b *codexBackend) codexModels(ctx context.Context, token string) ([]model, error) {
	models, err := b.api.models(ctx, token, true)
	if err != nil {
		var status upstreamHTTPError
		if errors.As(err, &status) && (status.status == 401 || status.status == 403) {
			return nil, codexProblem("AUTH_REQUIRED", "Sign in to iAgent to use its model catalog")
		}
		return nil, codexProblem("ENGINE_UNAVAILABLE", "Could not load the iAgent model catalog")
	}
	return slices.DeleteFunc(models, func(m model) bool { return strings.EqualFold(m.Platform, "antigravity") }), nil
}

func newCodexIagentThread(q rpc) bool {
	return q.ModelMode == codexModeIagent || (q.ModelMode == "" && q.Model != "" && q.Group > 0)
}

func (b *codexBackend) resolveIagentModel(ctx context.Context, token, id string, group int64, effort string) (codexIagentModel, error) {
	switch effort {
	case "", "omit", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return codexIagentModel{}, codexProblem("INVALID_ARGUMENT", "Select a valid Codex reasoning effort")
	}
	if group <= 0 || id == "" {
		return codexIagentModel{}, codexProblem("INVALID_ARGUMENT", "Select an iAgent model and group")
	}
	models, err := b.codexModels(ctx, token)
	if err != nil {
		return codexIagentModel{}, err
	}
	for _, m := range models {
		if m.Group == group && m.ID == id {
			return codexIagentModel{Group: group, GroupName: m.GroupName, Model: m.ID, ThinkingLevel: effort, Provider: codexModeIagent}, nil
		}
	}
	return codexIagentModel{}, codexProblem("INVALID_ARGUMENT", "The model is unavailable in the selected iAgent group")
}

func (b *codexBackend) prepareIagentRun(ctx context.Context, peer EnginePeer, q rpc, previous codexIagentModel) (*codexIagentRun, error) {
	owner, token, ok := peer.accountToken()
	if !ok {
		return nil, codexProblem("AUTH_REQUIRED", "Sign in to iAgent to use its models")
	}
	group := previous.Group
	if q.Group != 0 {
		group = q.Group
	}
	selected, err := b.resolveIagentModel(ctx, token, firstNonEmpty(q.Model, previous.Model), group, firstNonEmpty(q.ThinkingLevel, previous.ThinkingLevel))
	if err != nil {
		return nil, err
	}
	if _, err := b.api.chatKeyGrant(ctx, token, owner, group); err != nil {
		return nil, codexProblem("FORBIDDEN", "Could not obtain an iAgent chat key for the selected group. Check your iAgent login and group access.")
	}
	return &codexIagentRun{codexIagentModel: selected, binding: codexRouteBinding{owner: owner, group: group, token: token, model: selected.Model}}, nil
}

func codexEffort(effort string) string {
	if effort == "omit" {
		return ""
	}
	return effort
}

type codexModelChoice struct {
	ModelMode     string  `json:"modelMode"`
	ID            string  `json:"id,omitempty"`
	Group         int64   `json:"group_id,omitempty"`
	ThinkingLevel *string `json:"thinkingLevel,omitempty"`
}

func (b *codexBackend) chooseModel(ctx context.Context, peer EnginePeer, q rpc) (codexModelChoice, error) {
	choice := codexModelChoice{ModelMode: codexModeNative}
	if q.ModelMode != "" && q.ModelMode != codexModeNative && q.ModelMode != codexModeIagent {
		return choice, codexProblem("INVALID_ARGUMENT", "Select a valid Codex model mode")
	}
	if q.ModelMode != codexModeNative && (q.Model != "" || q.Group != 0) {
		_, token, ok := peer.accountToken()
		if !ok {
			return choice, codexProblem("AUTH_REQUIRED", "Sign in to iAgent to use its models")
		}
		selected, err := b.resolveIagentModel(ctx, token, q.Model, q.Group, q.ThinkingLevel)
		if err != nil {
			return choice, err
		}
		choice = codexModelChoice{ModelMode: codexModeIagent, ID: selected.Model, Group: selected.Group, ThinkingLevel: &selected.ThinkingLevel}
	}
	if err := b.storage.put("codexChoice", string(codexJSON(choice))); err != nil {
		return choice, err
	}
	b.emit(EngineEvent{Name: "state.changed"})
	return choice, nil
}

func (b *codexBackend) require(peer EnginePeer, capability string) error {
	if peer.OwnerID != b.owner || b.owner <= 0 {
		return codexProblem("FORBIDDEN", "This peer does not own the Codex device")
	}
	return peer.require(capability)
}

func (b *codexBackend) Events() <-chan EngineEvent { return b.events }
func (b *codexBackend) Detach(peer EnginePeer)     { b.media.detach(peer) }

// Caller holds b.mu.
func (b *codexBackend) thread(chat string) *codexThreadState {
	s := b.threads[chat]
	if s == nil {
		s = &codexThreadState{phase: "idle", approvals: make(map[string]*codexApproval), turnModels: make(map[string]string), rerouted: make(map[string]bool)}
		b.threads[chat] = s
	}
	return s
}

type codexSession struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Project       string `json:"project"`
	Model         string `json:"model,omitempty"`
	ModelMode     string `json:"modelMode"`
	Group         int64  `json:"group,omitempty"`
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
	ProviderID    string `json:"providerId,omitempty"`
	Updated       int64  `json:"updated"`
	Archived      bool   `json:"archived,omitempty"`
}

func codexProjectView(pr project) map[string]any {
	return map[string]any{"id": pr.ID, "rootId": pr.ID, "name": pr.Name}
}

var codexOps = map[string]string{
	"state": "", "projects": "workspace.roots", "projects.open": "workspace.roots", "workspace-roots": "workspace.roots",
	"sessions.list": "sessions.list", "sessions.fork": "sessions.fork", "session.activity": "attention.v1",
	"models": "model.iagent-catalog", "models.sync": "model.iagent-catalog", "choose": "model.iagent-catalog",
	"send": "turn.send", "session.queue": "turn.queue", "session.queueState": "turn.queue", "session.steer": "turn.steer", "chat.stop": "turn.stop",
	"command.decide": "", "ask_user": "approval.ask", "operation.status": "actions.v1",
	"files.list": "files.read", "files.read": "files.read", "git.status": "git.review", "git.diff": "git.review", "git.branches": "git.review",
	"media.upload.begin": "media.upload", "media.upload.chunk": "media.upload", "media.upload.finish": "media.upload", "media.upload.abort": "media.upload",
}

func (b *codexBackend) Call(ctx context.Context, peer EnginePeer, q rpc) (any, error) {
	capability, ok := codexOps[q.Op]
	if !ok {
		return nil, codexProblem("UNSUPPORTED", "Operation unavailable on the Codex engine")
	}
	if err := b.require(peer, capability); err != nil {
		return nil, err
	}
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, codexRequestTimeout)
	defer cancel()
	switch q.Op {
	case "operation.status":
		return b.operationStatus(ctx, q.OperationID)
	case "session.activity":
		return b.activity(), nil
	case "send", "session.queue", "session.steer", "chat.stop", "sessions.fork", "command.decide", "ask_user":
		return b.mutate(ctx, peer, q)
	case "choose":
		return b.chooseModel(ctx, peer, q)
	case "models", "models.sync":
		_, token, ok := peer.accountToken()
		if !ok {
			return nil, codexProblem("AUTH_REQUIRED", "Sign in to iAgent to use its model catalog")
		}
		models, err := b.codexModels(ctx, token)
		if err != nil || q.Op == "models" {
			return models, err
		}
		revision := catalogRevision(codexJSON(models))
		if q.Version == revision {
			return map[string]any{"revision": revision, "unchanged": true}, nil
		}
		return map[string]any{"revision": revision, "models": models}, nil
	}
	child, childErr := b.supervisor.child()
	var listing codexThreadListing
	var discovery *codexRPC
	if childErr == nil {
		discovery = child.rpc
	}
	archived, _ := q.params["archived"].(bool)
	switch q.Op {
	case "state", "sessions.list", "projects", "workspace-roots":
		if childErr == nil {
			active, previous := b.refreshWorkspaces(ctx, child.rpc)
			discovery = nil
			listing = active
			if archived {
				listing = previous
			}
		}
	}
	workspace, err := b.checkTarget(ctx, discovery, q)
	if err != nil {
		return nil, err
	}
	switch q.Op {
	case "projects.open":
		unlock, err := b.supervisor.mutation(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
		opened, err := b.workspaces.grant(q.Path)
		if err != nil {
			return nil, err
		}
		b.emit(EngineEvent{Name: "state.changed"})
		for _, root := range b.workspaces.snapshot() {
			if root.project.ID == opened.project.ID {
				return codexProjectView(root.project), nil
			}
		}
		return nil, codexProblem("FORBIDDEN", "The opened Codex workspace is unavailable")
	case "projects", "workspace-roots":
		return b.workspaceViews(q.Op == "workspace-roots", workspace.project.ID), nil
	case "files.list", "files.read", "git.status", "git.diff", "git.branches":
		pr := workspace.project
		if pr.ID == "" {
			return nil, codexProblem("INVALID_ARGUMENT", "Select an authorized Codex workspace")
		}
		root, err := projectRoot(pr)
		if err != nil {
			return nil, codexProblem("FORBIDDEN", "The granted workspace is unavailable")
		}
		defer root.Close()
		if info, err := root.Stat("."); err != nil || !os.SameFile(workspace.info, info) {
			return nil, codexProblem("FORBIDDEN", "The granted workspace was replaced")
		}
		if strings.HasPrefix(q.Op, "git.") {
			value, err := bridgeGit(ctx, root, pr, q)
			var problem *bridgeProblem
			if errors.As(err, &problem) && problem.Code == "FORBIDDEN" {
				if _, _, metadataErr := bridgeGitDirs(root, "."); metadataErr != nil {
					return nil, codexProblem("UNSUPPORTED", "Git metadata must be inside the Codex workspace to review changes")
				}
			}
			return value, err
		}
		return b.files.files(ctx, root, pr, q)
	case "media.upload.begin", "media.upload.chunk", "media.upload.finish", "media.upload.abort":
		return b.media.transfer(peer, q)
	}
	if q.Op == "session.queueState" {
		child, err := b.childForThread(ctx, q.Chat)
		if err != nil {
			return nil, err
		}
		thread, err := b.readThread(ctx, child.rpc, q.Chat)
		if err != nil {
			return nil, err
		}
		if err := codexThreadTarget(thread, workspace); err != nil {
			return nil, err
		}
		entries, err := b.nativeQueue(ctx, child.rpc, q.Chat)
		if err != nil {
			return nil, codexNativeProblem(err)
		}
		return map[string]any{"items": entries}, nil
	}
	if childErr != nil {
		return nil, childErr
	}
	if listing.err != nil {
		return nil, codexNativeProblem(listing.err)
	}
	items := b.sessions(listing.threads, codexNativeOwner, archived, q.Op, workspace.project.ID)
	if isolated := b.iagentSupervisor(); isolated != nil {
		child, err := isolated.child()
		if err != nil {
			return nil, err
		}
		listing := listCodexThreads(ctx, child.rpc, archived, "", 0)
		if listing.err != nil {
			return nil, codexNativeProblem(listing.err)
		}
		items = append(items, b.sessions(listing.threads, codexIagentOwner, archived, q.Op, workspace.project.ID)...)
	}
	slices.SortFunc(items, compareCodexSessions)
	if q.Op == "sessions.list" {
		if q.Cursor != "" || q.Limit != 0 {
			return codexSessionPage(items, q)
		}
		return items, nil
	}
	return map[string]any{"chats": items, "activity": b.activity(), "projects": b.workspaceViews(false, ""), "choice": b.storage.get("codexChoice"),
		"workspaceVersion": 2, "gitReview": slices.Contains(peer.Capabilities, "git.review"), "gitBranches": slices.Contains(peer.Capabilities, "git.review"),
		"chatAttachments": slices.Contains(peer.Capabilities, "media.upload"), "sessionTools": true}, nil
}

func (b *codexBackend) workspaceViews(roots bool, id string) []map[string]any {
	views := make([]map[string]any, 0)
	for _, workspace := range b.workspaces.snapshot() {
		pr := workspace.project
		if roots && id != "" && id != pr.ID {
			continue
		}
		view := codexProjectView(pr)
		if roots {
			view["project"], view["revision"] = pr.ID, pr.ID
		}
		views = append(views, view)
	}
	return views
}

func compareCodexSessions(a, c codexSession) int {
	if a.Updated != c.Updated {
		return cmp.Compare(c.Updated, a.Updated)
	}
	return strings.Compare(a.ID, c.ID)
}

func codexSessionPage(items []codexSession, q rpc) (map[string]any, error) {
	type cursor struct {
		Updated int64
		ID      string
	}
	if q.Cursor != "" {
		var from cursor
		data, err := b64.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(data, &from) != nil || !codexID(from.ID) {
			return nil, codexProblem("INVALID_ARGUMENT", "Invalid Codex sessions cursor")
		}
		start, found := slices.BinarySearchFunc(items, codexSession{ID: from.ID, Updated: from.Updated}, compareCodexSessions)
		if found {
			start++
		}
		items = items[start:]
	}
	limit := 100
	if q.Limit > 0 {
		limit = min(q.Limit, limit)
	}
	var next string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = b64.EncodeToString(codexJSON(cursor{Updated: last.Updated, ID: last.ID}))
	}
	return map[string]any{"items": items, "nextCursor": next}, nil
}

func (b *codexBackend) sessions(threads []codexThread, owner codexThreadOwner, archived bool, op, projectID string) []codexSession {
	items := make([]codexSession, 0)
	for _, thread := range threads {
		if !codexID(thread.ID) {
			continue
		}
		root, _, err := b.workspaces.resolveThread(thread.Cwd)
		if err != nil || (op == "sessions.list" && projectID != "" && root.project.ID != projectID) {
			continue
		}
		if !b.recordThreadOwner(thread.ID, owner) {
			continue
		}
		item := codexSession{ID: thread.ID, Title: firstNonEmpty(thread.Name, thread.Preview, "New conversation"), Project: root.project.ID,
			Model: thread.Model, ModelMode: codexModeNative, ProviderID: thread.ModelProvider, Updated: thread.UpdatedAt * 1000, Archived: archived}
		if owner == codexIagentOwner {
			meta := b.iagentThread(thread.ID)
			item.ModelMode, item.ProviderID = codexModeIagent, codexModeIagent
			item.Group, item.ThinkingLevel, item.Model = meta.Group, meta.ThinkingLevel, firstNonEmpty(meta.Model, thread.Model)
		}
		items = append(items, item)
	}
	return items
}

type codexThreadListing struct {
	threads    []codexThread
	nextCursor string
	err        error
}

func listCodexThreads(ctx context.Context, c *codexRPC, archived bool, cursor string, limit int) codexThreadListing {
	pageSize := 100
	if limit > 0 {
		pageSize = min(limit, 100)
	}
	singlePage := limit != 0 || cursor != ""
	var result codexThreadListing
	for {
		params := map[string]any{"limit": pageSize, "archived": archived, "modelProviders": []string{},
			"sourceKinds": []string{"cli", "vscode", "exec", "appServer", "unknown"}}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []codexThread
			NextCursor string
		}
		if err := c.call(ctx, "thread/list", params, &page); err != nil {
			result.err = err
			return result
		}
		result.threads = append(result.threads, page.Data...)
		result.nextCursor = page.NextCursor
		if page.NextCursor == "" || singlePage {
			return result
		}
		if page.NextCursor == cursor {
			result.err = errors.New("Codex session cursor did not advance")
			return result
		}
		cursor = page.NextCursor
	}
}

func (b *codexBackend) refreshWorkspaces(ctx context.Context, c *codexRPC) (active, archived codexThreadListing) {
	w := b.workspaces
	w.mu.RLock()
	paths := slices.Clone(w.grants)
	w.mu.RUnlock()
	paths = append(paths, codexConfigProjects(w.home)...)
	active = listCodexThreads(ctx, c, false, "", 0)
	archived = listCodexThreads(ctx, c, true, "", 0)
	for _, page := range []codexThreadListing{active, archived} {
		for _, thread := range page.threads {
			paths = append(paths, thread.Cwd)
		}
	}
	projectCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	params := map[string]any{"limit": 100}
	for {
		var page struct {
			Data       []struct{ Roots []struct{ Path string } }
			NextCursor string
		}
		if err := c.call(projectCtx, "project/list", params, &page); err != nil {
			break // Optional on earlier app servers.
		}
		for _, pr := range page.Data {
			for _, root := range pr.Roots {
				paths = append(paths, root.Path)
			}
		}
		if page.NextCursor == "" || page.NextCursor == params["cursor"] {
			break
		}
		params["cursor"] = page.NextCursor
	}
	w.discover(paths)
	return active, archived
}

func (b *codexBackend) checkTarget(ctx context.Context, c *codexRPC, q rpc) (codexWorkspace, error) {
	root, err := b.workspaces.checkTarget(q)
	if err != nil && c != nil && root.project.ID == "" && q.params["cwd"] == nil && q.params["rootPath"] == nil &&
		(q.Project == "" || q.RootID == "" || q.Project == q.RootID) {
		b.refreshWorkspaces(ctx, c)
		return b.workspaces.checkTarget(q)
	}
	return root, err
}

func (b *codexBackend) readThread(ctx context.Context, c *codexRPC, chat string) (codexThread, error) {
	if !codexID(chat) {
		return codexThread{}, codexProblem("INVALID_ARGUMENT", "Invalid Codex thread ID")
	}
	var reply struct{ Thread codexThread }
	if err := c.call(ctx, "thread/read", map[string]any{"threadId": chat, "includeTurns": false}, &reply); err != nil {
		return codexThread{}, codexNativeProblem(err)
	}
	if reply.Thread.ID != chat {
		return codexThread{}, errors.New("Codex returned the wrong thread")
	}
	root, cwd, err := b.workspaces.resolveThread(reply.Thread.Cwd)
	if err != nil && ctx.Err() == nil {
		w := b.workspaces
		if _, validateErr := validateCodexRoot(reply.Thread.Cwd, w.storage.dir, w.home, w.userHome); validateErr == nil {
			if native, nativeErr := b.supervisor.child(); nativeErr == nil {
				b.refreshWorkspaces(ctx, native.rpc)
				root, cwd, err = w.resolveThread(reply.Thread.Cwd)
			}
		}
	}
	if err != nil {
		return codexThread{}, err
	}
	reply.Thread.Cwd, reply.Thread.workspace = cwd, root
	return reply.Thread, nil
}

func (b *codexBackend) recordThreadOwner(chat string, owner codexThreadOwner) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if existing := b.threadOwner[chat]; existing != "" && existing != owner {
		return false
	}
	b.threadOwner[chat] = owner
	return true
}

func (b *codexBackend) lookupThreadOwner(ctx context.Context, chat string) (codexThreadOwner, error) {
	if !codexID(chat) {
		return "", codexProblem("INVALID_ARGUMENT", "Invalid Codex thread ID")
	}
	b.mu.Lock()
	owner := b.threadOwner[chat]
	b.mu.Unlock()
	if owner != "" {
		return owner, nil
	}

	var failure error
	for _, candidate := range []struct {
		owner codexThreadOwner
		s     *codexSupervisor
	}{{codexNativeOwner, b.supervisor}, {codexIagentOwner, b.iagentSupervisor()}} {
		if candidate.s == nil {
			continue
		}
		child, err := candidate.s.child()
		if err == nil {
			_, err = b.readThread(ctx, child.rpc, chat)
			if err == nil && b.recordThreadOwner(chat, candidate.owner) {
				return candidate.owner, nil
			}
		}
		var problem *engineProblem
		if err != nil && !(errors.As(err, &problem) && problem.Code == "NOT_FOUND") && failure == nil {
			failure = err
		}
	}
	return codexNativeOwner, failure
}

func (b *codexBackend) supervisorFor(owner codexThreadOwner) (*codexSupervisor, error) {
	if owner == codexIagentOwner {
		if s := b.iagentSupervisor(); s != nil {
			return s, nil
		}
		return nil, codexProblem("NOT_FOUND", "The isolated Codex thread could not be found")
	}
	return b.supervisor, nil
}

func (b *codexBackend) childForThread(ctx context.Context, chat string) (*codexChild, error) {
	owner, err := b.lookupThreadOwner(ctx, chat)
	if err != nil {
		return nil, err
	}
	supervisor, err := b.supervisorFor(owner)
	if err != nil {
		return nil, err
	}
	return supervisor.child()
}

func codexThreadTarget(thread codexThread, expected codexWorkspace) error {
	if expected.project.ID != "" && thread.workspace.project.ID != expected.project.ID {
		return codexProblem("FORBIDDEN", "The Codex thread belongs to a different workspace")
	}
	return nil
}

type codexApprovalPolicy struct {
	Granular struct {
		Sandbox     bool `json:"sandbox_approval"`
		Rules       bool `json:"rules"`
		Skill       bool `json:"skill_approval"`
		Permissions bool `json:"request_permissions"`
		Elicit      bool `json:"mcp_elicitations"`
	} `json:"granular"`
}

func codexHostApproval() codexApprovalPolicy {
	var policy codexApprovalPolicy
	policy.Granular.Rules = true
	return policy
}

func (b *codexBackend) hostPolicy(cwd, rootPath string) map[string]any {
	return map[string]any{
		"cwd": cwd, "runtimeWorkspaceRoots": []string{rootPath}, "sandbox": "workspace-write",
		"approvalsReviewer": "user", "approvalPolicy": codexHostApproval(),
		"config": map[string]any{"features.default_mode_request_user_input": true, "sandbox_workspace_write": map[string]any{
			"network_access": false, "exclude_tmpdir_env_var": true, "exclude_slash_tmp": true, "writable_roots": []string{},
		}},
	}
}

type codexWriterReply struct {
	Thread                 codexThread
	Model, ModelProvider   string
	Cwd, ApprovalsReviewer string
	RuntimeWorkspaceRoots  []string
	ApprovalPolicy         json.RawMessage
	Sandbox                struct {
		Type                                                string
		NetworkAccess, ExcludeTmpdirEnvVar, ExcludeSlashTmp bool
		WritableRoots                                       []string
	}
}

func (b *codexBackend) writerPolicy(reply codexWriterReply, cwd, rootPath string) bool {
	var approval codexApprovalPolicy
	sandbox := reply.Sandbox
	replyCwd, cwdErr := canonical(reply.Cwd)
	threadCwd, threadErr := canonical(reply.Thread.Cwd)
	if !codexID(reply.Thread.ID) || cwdErr != nil || threadErr != nil || pathKey(replyCwd) != pathKey(cwd) || pathKey(threadCwd) != pathKey(cwd) ||
		reply.ApprovalsReviewer != "user" || json.Unmarshal(reply.ApprovalPolicy, &approval) != nil || approval != codexHostApproval() ||
		sandbox.Type != "workspaceWrite" || sandbox.NetworkAccess || !sandbox.ExcludeTmpdirEnvVar || !sandbox.ExcludeSlashTmp ||
		len(reply.RuntimeWorkspaceRoots) != 1 || pathKey(reply.RuntimeWorkspaceRoots[0]) != pathKey(rootPath) {
		return false
	}
	for _, writable := range sandbox.WritableRoots {
		if path, err := canonical(writable); err != nil || !inside(rootPath, path) {
			return false
		}
	}
	return true
}

func (b *codexBackend) writer(ctx context.Context, supervisor *codexSupervisor, c *codexRPC, workspace codexWorkspace, method, cwd, chat, last string, run *codexIagentRun) (codexThread, error) {
	if supervisor.isolated != (run != nil) {
		return codexThread{}, codexProblem("FORBIDDEN", "The model mode does not match the Codex supervisor")
	}
	if _, err := workspace.resolve(cwd); err != nil {
		return codexThread{}, err
	}
	rootPath := workspace.project.Path
	params := b.hostPolicy(cwd, rootPath)
	if chat != "" {
		params["threadId"], params["excludeTurns"] = chat, true
	}
	switch method {
	case "thread/start":
		params["historyMode"] = "paginated"
	case "thread/fork":
		params["lastTurnId"], params["deferGoalContinuation"] = last, true
	}
	owner := codexNativeOwner
	var unclaimed *codexResponseRoute
	if run != nil {
		owner = codexIagentOwner
		var route *codexResponseRoute
		if method == "thread/resume" {
			b.mu.Lock()
			route = b.thread(chat).route
			b.mu.Unlock()
		}
		run.route = b.proxy.bind(route, run.binding)
		if route == nil {
			unclaimed = run.route
			defer func() {
				if unclaimed != nil {
					b.proxy.remove(unclaimed)
				}
			}()
		}
		config := params["config"].(map[string]any)
		config["model_providers"] = map[string]any{codexModeIagent: b.proxy.provider(run.route)}
		if effort := codexEffort(run.ThinkingLevel); effort != "" {
			config["model_reasoning_effort"] = effort
		}
		params["model"], params["modelProvider"] = run.Model, codexModeIagent
	}
	var reply codexWriterReply
	for {
		err := c.call(ctx, method, params, &reply)
		if err == nil {
			break
		}
		if method != "thread/resume" || !codexClosing(err) {
			return codexThread{}, err
		}
		// Native explicitly rejected the resume while the prior writer closes.
		// No input has been dispatched and this is safe to attempt again.
		select {
		case <-ctx.Done():
			return codexThread{}, err
		case <-time.After(40 * time.Millisecond):
		}
	}
	reply.Thread.Model = firstNonEmpty(reply.Model, reply.Thread.Model)
	reply.Thread.ModelProvider = firstNonEmpty(reply.ModelProvider, reply.Thread.ModelProvider)
	if workspace.verify() != nil || !b.writerPolicy(reply, cwd, rootPath) || (method == "thread/resume" && chat != reply.Thread.ID) ||
		(run != nil && (reply.Thread.ModelProvider != codexModeIagent || reply.Thread.Model != run.Model)) || !b.recordThreadOwner(reply.Thread.ID, owner) {
		if codexID(reply.Thread.ID) {
			_ = c.call(ctx, "thread/unsubscribe", map[string]string{"threadId": reply.Thread.ID}, nil)
		}
		return codexThread{}, codexProblem("FORBIDDEN", "Codex did not apply the host's workspace permission ceiling")
	}
	supervisor.setWriter(c, reply.Thread.ID, 0, true)
	reply.Thread.workspace = workspace
	b.mu.Lock()
	s := b.thread(reply.Thread.ID)
	s.writer, s.writerRoot = c, workspace.project.ID
	s.rememberThreadModel(reply.Thread.Model)
	if run != nil {
		s.route, s.warmUntil = run.route, time.Now().Add(time.Minute)
		unclaimed = nil
	}
	b.mu.Unlock()
	return reply.Thread, nil
}

func codexClosing(err error) bool {
	var native *codexNativeError
	return errors.As(err, &native) && native.Code == -32600 && strings.Contains(native.Message, "is closing; retry thread/resume")
}

type codexQueueEntry struct {
	ID                  string `json:"id"`
	ClientUserMessageID string `json:"clientUserMessageId"`
}

func (b *codexBackend) nativeQueue(ctx context.Context, c *codexRPC, chat string) ([]codexQueueEntry, error) {
	var result []codexQueueEntry
	var cursor string
	for {
		params := map[string]any{"threadId": chat, "limit": 64}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []codexQueueEntry
			NextCursor string
		}
		if err := c.call(ctx, "thread/queue/list", params, &page); err != nil {
			return nil, err
		}
		result = append(result, page.Data...)
		if page.NextCursor == "" {
			return result, nil
		}
		if page.NextCursor == cursor {
			return nil, errors.New("Codex queue cursor did not advance")
		}
		cursor = page.NextCursor
	}
}

func codexQueueMatch(entries []codexQueueEntry, id string) (codexQueueEntry, bool) {
	for _, entry := range entries {
		if entry.ClientUserMessageID == id {
			return entry, true
		}
	}
	return codexQueueEntry{}, false
}

func (b *codexBackend) activeTurn(ctx context.Context, c *codexRPC, thread codexThread) (string, error) {
	if thread.Status.Type != "active" {
		return "", nil
	}
	var page struct{ Data []codexTurn }
	err := c.call(ctx, "thread/turns/list", map[string]any{"threadId": thread.ID, "sortDirection": "desc", "limit": 1, "itemsView": "notLoaded"}, &page)
	if err != nil && thread.HistoryMode == "legacy" {
		var result struct{ Thread codexThread }
		err = c.call(ctx, "thread/read", map[string]any{"threadId": thread.ID, "includeTurns": true}, &result)
		page.Data = result.Thread.Turns
	}
	for _, turn := range page.Data {
		if turn.Status == "inProgress" && codexID(turn.ID) {
			return turn.ID, nil
		}
	}
	if err != nil {
		return "", codexNativeProblem(err)
	}
	return "", codexProblem("BUSY", "The active Codex turn has not appeared in history yet")
}

func (b *codexBackend) operationStatus(ctx context.Context, id string) (codexAction, error) {
	if !codexID(id) {
		return codexAction{}, codexProblem("INVALID_ARGUMENT", "Invalid operation ID")
	}
	action := b.ledger.get(id)
	if (action.Status == codexUnknown || action.Status == codexAccepted) && codexInputOperation(action.Op) && action.Chat != "" {
		owner, err := b.lookupThreadOwner(ctx, action.Chat)
		if err != nil {
			return action, nil
		}
		supervisor, err := b.supervisorFor(owner)
		if err != nil {
			return action, nil
		}
		if unlock, err := supervisor.mutation(ctx); err == nil {
			defer unlock()
			if child, err := supervisor.child(); err == nil {
				return b.reconcile(ctx, child.rpc, b.ledger.get(id)), nil
			}
		}
	}
	return action, nil
}

func codexInputOperation(op string) bool {
	return op == "send" || op == "session.queue" || op == "session.steer"
}

func (b *codexBackend) reconcile(ctx context.Context, c *codexRPC, action codexAction) codexAction {
	if action.Status == codexResolved || action.Status == codexFailed || action.Chat == "" {
		return action
	}
	thread, err := b.readThread(ctx, c, action.Chat)
	if err != nil {
		return action
	}
	turns, err := codexReadTurns(ctx, c, thread)
	if err == nil {
		for _, turn := range turns {
			for _, item := range turn.Items {
				if item.Type == "userMessage" && item.ClientID == action.OperationID {
					// Native queue acceptance becomes a durable resolution once
					// the client ID can be read from persisted turn history.
					updated, saveErr := b.setAction(action.OperationID, codexResolved, "", turn.ID, "", nil)
					if saveErr == nil {
						if turn.Status != "inProgress" {
							b.media.settle(action.OperationID, action.Media, true)
						}
						return updated
					}
					return action
				}
			}
		}
	}
	if entries, err := b.nativeQueue(ctx, c, action.Chat); err == nil {
		if match, ok := codexQueueMatch(entries, action.OperationID); ok {
			if updated, err := b.setAction(action.OperationID, codexAccepted, "", "", match.ID, nil); err == nil {
				return updated
			}
		}
	}
	if thread.Status.Type == "active" && action.Status != codexAccepted && codexInputReceipt(action) {
		if updated, err := b.setAction(action.OperationID, codexAccepted, "", "", "", nil); err == nil {
			return updated
		}
	}
	return action
}

func codexInputReceipt(action codexAction) bool {
	return codexInputOperation(action.Op) &&
		(codexID(action.QueueID) || ((action.Op == "send" || action.Status == codexAccepted) && codexID(action.TurnID)))
}

func (b *codexBackend) setAction(id string, state codexActionState, chat, turn, queue string, problem *engineProblem) (codexAction, error) {
	a, err := b.ledger.update(id, func(a *codexAction) {
		a.Status, a.Problem = state, problem
		if chat != "" {
			a.Chat = chat
		}
		if turn != "" {
			a.TurnID = turn
		}
		if queue != "" {
			a.QueueID = queue
		}
	})
	if err == nil {
		b.mu.Lock()
		close(b.actionChange)
		b.actionChange = make(chan struct{})
		b.mu.Unlock()
	}
	return a, err
}

func (b *codexBackend) waitForStop(ctx context.Context, action codexAction) codexAction {
	for action.Status == codexAccepted {
		b.mu.Lock()
		wake := b.actionChange
		b.mu.Unlock()
		if action = b.ledger.get(action.OperationID); action.Status != codexAccepted {
			break
		}
		select {
		case <-ctx.Done():
			return b.ledger.get(action.OperationID)
		case <-wake:
		}
	}
	return action
}

func (b *codexBackend) mutate(ctx context.Context, p EnginePeer, q rpc) (any, error) {
	if !codexID(q.OperationID) || (q.Chat != "" && !codexID(q.Chat)) {
		return nil, codexProblem("INVALID_ARGUMENT", "A valid operationId and thread ID are required")
	}
	last := firstNonEmpty(q.LastTurnID, q.Turn)
	if q.Op == "chat.stop" && q.ExpectedTurnID == "" {
		q.ExpectedTurnID = q.Turn
	}
	if (q.Op == "send" || q.Op == "sessions.fork") && q.ModelMode != "" && q.ModelMode != codexModeNative && q.ModelMode != codexModeIagent {
		return nil, codexProblem("INVALID_ARGUMENT", "Select a valid Codex model mode")
	}
	switch q.Op {
	case "send":
		expected, provided := q.params["expectedTurnId"]
		if q.ExpectedTurnID != "" || (q.params != nil && (!provided || expected != nil)) {
			return nil, codexProblem("INVALID_ARGUMENT", "Sending requires expectedTurnId to be null")
		}
	case "session.queue", "session.steer", "chat.stop", "command.decide", "ask_user":
		if !codexID(q.Chat) || !codexID(q.ExpectedTurnID) {
			return nil, codexProblem("INVALID_ARGUMENT", "This operation requires the expected active turn ID")
		}
	case "sessions.fork":
		if !codexID(q.Chat) || !codexID(last) {
			return nil, codexProblem("INVALID_ARGUMENT", "A fork requires the source thread and last turn ID")
		}
	}
	refs, err := b.media.attachments(q)
	if err != nil {
		return nil, err
	}
	if codexInputOperation(q.Op) && ((strings.TrimSpace(q.Text) == "" && len(refs) == 0) || len(q.Text) > 1<<20) {
		return nil, codexProblem("INVALID_ARGUMENT", "Provide a prompt or staged image")
	}
	mediaIDs := make([]string, 0, len(refs))
	attachmentHashes := make([]string, 0, len(refs))
	for _, ref := range refs {
		mediaIDs = append(mediaIDs, ref.ID)
		attachmentHashes = append(attachmentHashes, ref.Hash)
	}
	payload := struct {
		Op, Chat, Project, Root, ExpectedTurn, Last, Text, Decision, Action string
		Allow                                                               bool
		Hashes                                                              []string
		Answers                                                             [][]string
		AnswersByID                                                         map[string][]string
		ModelMode                                                           string `json:",omitempty"`
		Model                                                               string `json:",omitempty"`
		Group                                                               int64  `json:",omitempty"`
		ThinkingLevel                                                       string `json:",omitempty"`
	}{q.Op, q.Chat, q.Project, q.RootID, q.ExpectedTurnID, last, q.Text, q.Decision, q.Action, q.Allow,
		attachmentHashes, q.Answers, q.AnswersByID, q.ModelMode, q.Model, q.Group, q.ThinkingLevel}
	fingerprint, err := b.ledger.fingerprint(payload, q.Op == "ask_user" || (q.Op == "command.decide" && q.Text != "") || q.Answers != nil || q.AnswersByID != nil)
	if err != nil {
		return nil, err
	}

	owner := codexNativeOwner
	if q.Chat != "" {
		owner, err = b.lookupThreadOwner(ctx, q.Chat)
		if err != nil {
			return nil, err
		}
	} else if newCodexIagentThread(q) {
		owner = codexIagentOwner
	}
	gate := b.supervisor.gate
	if owner == codexIagentOwner {
		gate = b.iagentGate
	}
	unlock, err := codexMutation(ctx, gate)
	if err != nil {
		return nil, err
	}
	action, fresh, err := b.ledger.begin(codexAction{OperationID: q.OperationID, Op: q.Op, Fingerprint: fingerprint,
		Chat: q.Chat, TurnID: q.ExpectedTurnID, Decision: q.Decision, Media: mediaIDs})
	if err != nil {
		unlock()
		return nil, err
	}
	// Once admitted, allow the bounded native exchange to finish even if the browser disappears.
	if fresh {
		dispatch, cancel := context.WithTimeout(b.ctx, codexRequestTimeout)
		action, err = b.dispatchAction(dispatch, p, q, action, refs, last, owner)
		cancel()
	}
	unlock()
	if err != nil {
		return nil, err
	}
	if action.Status == codexFailed && action.Problem != nil {
		return nil, action.Problem
	}
	if q.Op == "chat.stop" {
		action = b.waitForStop(ctx, action)
	}
	return action, nil
}

func (b *codexBackend) failAction(action codexAction, err error) (codexAction, error) {
	problem, ok := engineError(codexNativeProblem(err)).(*engineProblem)
	if !ok {
		problem = codexProblem("ENGINE_UNAVAILABLE", "The Codex request could not be completed")
	}
	a, saveErr := b.setAction(action.OperationID, codexFailed, "", "", "", problem)
	b.media.settle(action.OperationID, action.Media, false)
	return a, saveErr
}

func (b *codexBackend) unknownAction(action codexAction) (codexAction, error) {
	return b.setAction(action.OperationID, codexUnknown, "", "", "", nil)
}

func (b *codexBackend) markDispatch(id string) error {
	_, err := b.setAction(id, codexDispatching, "", "", "", nil)
	return err
}

func (b *codexBackend) dispatchAction(ctx context.Context, p EnginePeer, q rpc, action codexAction, refs []codexUpload, last string, owner codexThreadOwner) (codexAction, error) {
	isolated := owner == codexIagentOwner
	if q.Chat != "" && (q.Op == "send" || q.Op == "sessions.fork") &&
		((isolated && q.ModelMode == codexModeNative) || (!isolated && q.ModelMode == codexModeIagent)) {
		return b.failAction(action, codexProblem("CONFLICT", "Start a new conversation to switch between local Codex config and iAgent models"))
	}
	var (
		run        *codexIagentRun
		supervisor *codexSupervisor
		err        error
	)
	if isolated && action.Chat == "" {
		run, err = b.prepareIagentRun(ctx, p, q, codexIagentModel{})
		if err != nil {
			return b.failAction(action, err)
		}
		supervisor, err = b.startIagent()
	} else {
		supervisor, err = b.supervisorFor(owner)
	}
	if err != nil {
		return b.failAction(action, err)
	}
	child, err := supervisor.child()
	if err != nil {
		return b.failAction(action, err)
	}
	c := child.rpc
	discovery := c
	if isolated {
		discovery = nil
		if native, err := b.supervisor.child(); err == nil {
			discovery = native.rpc
		}
	}
	target, err := b.checkTarget(ctx, discovery, q)
	if err != nil {
		return b.failAction(action, err)
	}
	var thread codexThread
	var owned bool
	var route *codexResponseRoute
	if action.Chat != "" {
		thread, err = b.readThread(ctx, c, action.Chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if err := codexThreadTarget(thread, target); err != nil {
			return b.failAction(action, err)
		}
		target = thread.workspace
		if q.Op == "command.decide" || q.Op == "ask_user" {
			return b.answerApproval(ctx, c, p, q, action, target)
		}
		if q.Op != "sessions.fork" {
			if supervisor.foreignWriter(thread.ID, 0) {
				return b.failAction(action, &codexNativeError{Code: -32600, Message: "thread already has an active writer"})
			}
			if q.Op == "send" && thread.Status.Type == "active" {
				return b.failAction(action, codexProblem("BUSY", "Send is available when the Codex thread is idle"))
			}
			active, err := b.activeTurn(ctx, c, thread)
			if err != nil {
				return b.failAction(action, err)
			}
			if q.Op != "send" && active != q.ExpectedTurnID {
				return b.failAction(action, codexProblem("STALE", "The active Codex turn changed"))
			}
			b.mu.Lock()
			state := b.thread(thread.ID)
			var writerRoot string
			owned, writerRoot, route = state.writer == c, state.writerRoot, state.route
			b.mu.Unlock()
			if owned && writerRoot != target.project.ID {
				b.releaseIdle(ctx, supervisor, c, thread.ID)
				b.mu.Lock()
				owned = state.writer == c
				b.mu.Unlock()
				if owned {
					return b.failAction(action, codexProblem("FORBIDDEN", "The active Codex writer belongs to a different workspace"))
				}
			}
		}
		if isolated && (q.Op == "send" || !owned) {
			run, err = b.prepareIagentRun(ctx, p, q, b.iagentThread(thread.ID).codexIagentModel)
			if err != nil {
				return b.failAction(action, err)
			}
			run.route = route
		}
	} else if target.project.ID == "" {
		roots := b.workspaces.snapshot()
		if len(roots) == 0 && discovery != nil {
			b.refreshWorkspaces(ctx, discovery)
			roots = b.workspaces.snapshot()
		}
		if len(roots) == 0 {
			return b.failAction(action, codexProblem("NOT_FOUND", "No Codex projects are available. Open a project directory first."))
		}
		target = roots[0]
	}
	var input []codexInput
	if codexInputOperation(q.Op) {
		if q.Text != "" {
			input = append(input, codexTextInput(q.Text))
		}
		images, err := b.media.claim(action.OperationID, refs)
		if err != nil {
			return b.failAction(action, err)
		}
		input = append(input, images...)
	}
	if err := b.markDispatch(action.OperationID); err != nil {
		return codexAction{}, err
	}
	if q.Op == "sessions.fork" {
		return b.forkAction(ctx, supervisor, c, target, thread, last, action, run)
	}
	if thread.ID == "" {
		thread, err = b.writer(ctx, supervisor, c, target, "thread/start", target.project.Path, "", "", run)
		if err != nil {
			return b.nativeMutationError(action, err)
		}
		action, err = b.setAction(action.OperationID, codexDispatching, thread.ID, "", "", nil)
		if err != nil {
			b.releaseIdle(ctx, supervisor, c, thread.ID)
			return codexAction{}, err
		}
	} else if !owned {
		thread, err = b.writer(ctx, supervisor, c, target, "thread/resume", thread.Cwd, thread.ID, "", run)
		if err != nil {
			return b.nativeMutationError(action, err)
		}
	}
	result, err := b.sendAction(ctx, c, q, action, input, target, run)
	if result.Status == codexFailed {
		b.releaseIdle(ctx, supervisor, c, thread.ID)
	}
	return result, err
}

func (b *codexBackend) forkAction(ctx context.Context, supervisor *codexSupervisor, c *codexRPC, workspace codexWorkspace, source codexThread, last string, action codexAction, run *codexIagentRun) (codexAction, error) {
	var record codexIagentThread
	if run != nil {
		turns, err := codexReadTurns(ctx, c, source)
		if err != nil {
			return b.failAction(action, err)
		}
		original := b.iagentThread(source.ID)
		record = codexIagentThread{codexIagentModel: run.codexIagentModel, Turns: make(map[string]codexIagentModel)}
		for _, turn := range turns {
			if model, ok := original.Turns[turn.ID]; ok {
				record.Turns[turn.ID] = model
			}
			if turn.ID == last {
				break
			}
		}
	}
	fork, err := b.writer(ctx, supervisor, c, workspace, "thread/fork", source.Cwd, source.ID, last, run)
	if err != nil {
		return b.nativeMutationError(action, err)
	}
	if run != nil {
		if err := b.saveIagentThread(fork.ID, record); err != nil {
			b.releaseIdle(ctx, supervisor, c, fork.ID)
			return b.failAction(action, err)
		}
	} else {
		b.releaseIdle(ctx, supervisor, c, fork.ID)
	}
	a, err := b.setAction(action.OperationID, codexResolved, fork.ID, "", "", nil)
	b.emit(EngineEvent{Name: "state.changed"})
	return a, err
}

func (b *codexBackend) nativeMutationError(action codexAction, err error) (codexAction, error) {
	var native *codexNativeError
	var problem *engineProblem
	if errors.As(err, &native) || errors.As(err, &problem) {
		return b.failAction(action, err)
	}
	return b.unknownAction(action)
}

func (b *codexBackend) sendAction(ctx context.Context, c *codexRPC, q rpc, action codexAction, input []codexInput, workspace codexWorkspace, run *codexIagentRun) (codexAction, error) {
	chat := action.Chat
	params := map[string]any{"threadId": chat, "input": input, "clientUserMessageId": action.OperationID}
	switch q.Op {
	case "chat.stop":
		if err := c.call(ctx, "turn/interrupt", map[string]string{"threadId": chat, "turnId": q.ExpectedTurnID}, nil); err != nil {
			return b.nativeMutationError(action, err)
		}
		return b.setAction(action.OperationID, codexAccepted, "", q.ExpectedTurnID, "", nil)
	case "session.steer":
		params["expectedTurnId"] = q.ExpectedTurnID
		var reply struct{ TurnID string }
		if err := c.call(ctx, "turn/steer", params, &reply); err != nil {
			return b.nativeMutationError(action, err)
		}
		return b.setAction(action.OperationID, codexAccepted, "", firstNonEmpty(reply.TurnID, q.ExpectedTurnID), "", nil)
	}
	if q.Op == "send" {
		thread, err := b.readThread(ctx, c, chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if err := codexThreadTarget(thread, workspace); err != nil {
			return b.failAction(action, err)
		}
		if thread.Status.Type == "active" {
			return b.failAction(action, codexProblem("BUSY", "Send is available when the Codex thread is idle"))
		}
		queued, err := b.nativeQueue(ctx, c, chat)
		if err != nil {
			return b.failAction(action, err)
		}
		if len(queued) != 0 {
			return b.failAction(action, codexProblem("BUSY", "The Codex thread has queued work"))
		}
		if run != nil {
			record := b.iagentThread(chat)
			if record.codexIagentModel != run.codexIagentModel {
				record.codexIagentModel = run.codexIagentModel
				if err := b.saveIagentThread(chat, record); err != nil {
					return b.failAction(action, err)
				}
			}
			b.proxy.bind(run.route, run.binding)
			params["model"] = run.Model
			if effort := codexEffort(run.ThinkingLevel); effort != "" {
				params["effort"] = effort
			}
		}
		var started struct {
			Turn  codexTurn
			Model string
		}
		if err := c.call(ctx, "turn/start", params, &started); err != nil {
			return b.nativeMutationError(action, err)
		}
		if !codexID(started.Turn.ID) {
			return b.unknownAction(action)
		}
		b.mu.Lock()
		state := b.thread(chat)
		state.rememberTurnModel(started.Turn, started.Model, firstNonEmpty(thread.Model, state.model))
		b.mu.Unlock()
		if run != nil {
			b.rememberIagentTurn(chat, started.Turn.ID)
		}
		return b.setAction(action.OperationID, codexAccepted, chat, started.Turn.ID, "", nil)
	}
	var addition struct{ QueuedSubmission codexQueueEntry }
	if err := c.call(ctx, "thread/queue/add", params, &addition); err != nil {
		return b.nativeMutationError(action, err)
	}
	entry := addition.QueuedSubmission
	if !codexID(entry.ID) || entry.ClientUserMessageID != action.OperationID {
		return b.unknownAction(action)
	}
	return b.setAction(action.OperationID, codexAccepted, "", "", entry.ID, nil)
}

func (b *codexBackend) releaseIdle(ctx context.Context, supervisor *codexSupervisor, c *codexRPC, chat string) {
	b.mu.Lock()
	s := b.thread(chat)
	held := s.writer == c && len(s.approvals) == 0
	b.mu.Unlock()
	if !held {
		return
	}
	thread, err := b.readThread(ctx, c, chat)
	if err != nil || thread.Status.Type == "active" {
		return
	}
	queued, err := b.nativeQueue(ctx, c, chat)
	if err != nil || len(queued) != 0 {
		return
	}
	var result struct{ Status string }
	if err := c.call(ctx, "thread/unsubscribe", map[string]string{"threadId": chat}, &result); err != nil {
		return
	}
	if result.Status == "unsubscribed" || result.Status == "notSubscribed" || result.Status == "notLoaded" {
		supervisor.setWriter(c, chat, 0, false)
		b.mu.Lock()
		if s.writer == c {
			s.writer, s.writerRoot = nil, ""
		}
		b.mu.Unlock()
	}
}

func (b *codexBackend) emit(event EngineEvent) {
	select {
	case b.events <- event:
	case <-b.ctx.Done():
	default:
		// A snapshot repairs any dropped event without forwarding partial history.
		select {
		case <-b.events:
		default:
		}
		select {
		case b.events <- EngineEvent{Name: "invalidate"}:
		default:
		}
	}
}

func (b *codexBackend) persist(a codexAction, state codexActionState, turn string) {
	if _, err := b.setAction(a.OperationID, state, "", turn, "", nil); err != nil {
		log.Printf("Codex action status could not be persisted")
		return
	}
	if state == codexResolved {
		b.media.settle(a.OperationID, a.Media, true)
	}
}
