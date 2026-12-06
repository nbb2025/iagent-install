package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"
)

const desktopKind = "pi-desktop"

func companionVersion() string {
	if agentVersion != "" {
		return strings.TrimPrefix(agentVersion, "v")
	}
	return "0.0.0-dev"
}

func bridgeEnrollmentRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch arg {
		case "-bridge", "--bridge", "-pi-desktop", "--pi-desktop",
			"-bridge=true", "--bridge=true", "-pi-desktop=true", "--pi-desktop=true":
			return true
		}
	}
	return false
}

type bridgeOutput struct {
	mu  sync.Mutex
	out io.Writer
}

func (o *bridgeOutput) emit(value any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = json.NewEncoder(o.out).Encode(value)
	if flusher, ok := o.out.(interface{ Flush() error }); ok {
		_ = flusher.Flush()
	}
}

func (o *bridgeOutput) report(generation string, err error) error {
	problem := bridgeError(err)
	o.emit(struct {
		Type       string `json:"type"`
		Generation string `json:"generation,omitempty"`
		Code       string `json:"code"`
		Message    string `json:"message"`
	}{"error", generation, problem.Code, problem.Message})
	return problem
}

func runBridgeCLI(mode string, args []string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return bridgeCLI(ctx, mode, args, os.Stdin, os.Stdout)
}

func bridgeCLI(ctx context.Context, mode string, args []string, input io.Reader, output io.Writer) error {
	out := &bridgeOutput{out: output}
	if mode == "version" && len(args) == 0 {
		_, err := fmt.Fprintln(output, companionVersion())
		return err
	}
	if mode != "enroll" && mode != "bridge" {
		return out.report("", newBridgeError("UNSUPPORTED", "Usage: iagent-bridge enroll | bridge | version"))
	}
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	data := flags.String("data", "", "PI-Desktop device data directory")
	var server string
	if mode == "enroll" {
		flags.StringVar(&server, "server", "", "Control plane origin")
		flags.Bool("pi-desktop", false, "Enroll with JSON over stdin")
		flags.Bool("bridge", false, "Enroll with JSON over stdin")
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || strings.TrimSpace(*data) == "" {
		return out.report("", newBridgeError("INVALID_ARGUMENT", "The companion requires --data and accepts enrollment credentials only over stdin"))
	}
	reader := bufio.NewReaderSize(input, bridgeLineMax)
	if mode == "enroll" {
		return bridgeEnroll(ctx, *data, server, reader, out)
	}
	return runDesktopBridge(ctx, *data, input, reader, out)
}

func bridgeOrigin(raw string) (string, error) {
	origin, err := url.Parse(raw)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.ForceQuery || origin.RawQuery != "" ||
		strings.Contains(raw, "#") || (origin.EscapedPath() != "" && origin.EscapedPath() != "/") {
		return "", newBridgeError("INVALID_ARGUMENT", "Invalid control plane origin")
	}
	host := origin.Hostname()
	if origin.Scheme != "https" && (origin.Scheme != "http" || (host != "localhost" && !net.ParseIP(host).IsLoopback())) {
		return "", newBridgeError("INVALID_ARGUMENT", "The control plane requires HTTPS")
	}
	return strings.TrimSuffix(raw, "/"), nil
}

func bridgeStoreError(err error) error {
	if errors.Is(err, errDeviceStoreBusy) {
		return newBridgeError("BUSY", "Another process is using the PI-Desktop device data")
	}
	return bridgeError(err)
}

func bridgeEnroll(ctx context.Context, dir, server string, input *bufio.Reader, out *bridgeOutput) error {
	storage, err := bridgeStore(dir)
	if err != nil {
		return out.report("", bridgeStoreError(err))
	}
	defer storage.lock.Close()
	device, version := storage.deviceID(), companionVersion()
	out.emit(map[string]string{"type": "identity", "deviceId": device, "bridgeVersion": version})

	var request struct {
		Key    string          `json:"key"`
		Owner  json.RawMessage `json:"owner"`
		Server string          `json:"server"`
		APIURL string          `json:"apiUrl"`
	}
	if err := readBridgeLine(input, &request); err != nil {
		return out.report("", newBridgeError("INVALID_ARGUMENT", "Expected a JSON enrollment request on stdin"))
	}
	var owner int64
	if json.Unmarshal(request.Owner, &owner) != nil {
		var raw string
		if json.Unmarshal(request.Owner, &raw) == nil {
			owner, _ = strconv.ParseInt(raw, 10, 64)
		}
	}
	key := request.Key
	if owner <= 0 || len(key) != 80 || !strings.HasPrefix(key, "iac_") || key[47] != '.' ||
		!bridgeIdentifier(key) || strings.ContainsAny(key, " \t") {
		return out.report("", newBridgeError("INVALID_ARGUMENT", "Invalid device key or owner"))
	}
	if existing := storage.deviceOwner(); existing != 0 && existing != owner {
		return out.report("", newBridgeError("FORBIDDEN", "This companion belongs to another owner"))
	}
	site, err := bridgeOrigin(firstNonEmpty(request.Server, request.APIURL, server, officialOrigin))
	if err != nil {
		return out.report("", err)
	}
	client, err := workbenchClient("")
	if err != nil {
		return out.report("", err)
	}
	defer client.CloseIdleConnections()
	result, status, err := redeemDeviceKey(ctx, client, storage.identity, owner, site, key, true)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || (status == http.StatusOK && owner != result.Owner):
		return out.report("", newBridgeError("FORBIDDEN", "The control plane refused the device binding"))
	case status == http.StatusNotFound:
		return out.report("", newBridgeError("NOT_FOUND", "The control plane could not find the device key"))
	case status == http.StatusConflict:
		return out.report("", newBridgeError("CONFLICT", "The device is already bound"))
	case status == http.StatusBadRequest:
		return out.report("", newBridgeError("INVALID_ARGUMENT", "The control plane rejected the enrollment request"))
	case status == http.StatusTooManyRequests:
		return out.report("", newBridgeError("BUSY", "The control plane is handling too many enrollment requests"))
	case err != nil || status != http.StatusOK:
		return out.report("", newBridgeError("DESKTOP_UNAVAILABLE", "The control plane could not complete enrollment"))
	}
	api, err := bridgeOrigin(firstNonEmpty(result.Settings.API, site))
	if err != nil {
		return out.report("", newBridgeError("DESKTOP_UNAVAILABLE", "The control plane returned an invalid account origin"))
	}
	if err := storage.putAll(map[string]string{"owner": strconv.FormatInt(owner, 10), "deviceKind": desktopKind,
		"bridgeServer": site, "bridgeAPI": api, "bridgeSTUN": result.Settings.STUN}); err != nil {
		return out.report("", newBridgeError("DESKTOP_UNAVAILABLE", "Could not save the PI-Desktop binding"))
	}
	out.emit(map[string]any{"type": "enrolled", "deviceId": device, "owner": owner, "bridgeVersion": version})
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func runDesktopBridge(parent context.Context, dir string, input io.Reader, reader *bufio.Reader, out *bridgeOutput) error {
	var bootstrap bridgeBootstrap
	if err := readBridgeLine(reader, &bootstrap); err != nil {
		if errors.Is(err, io.EOF) || parent.Err() != nil {
			return nil
		}
		return out.report("", newBridgeError("INVALID_ARGUMENT", "Expected a JSON IPC bootstrap on stdin"))
	}
	if err := bootstrap.validate(); err != nil {
		return out.report(bootstrap.Generation, err)
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if closer, ok := input.(io.ReadCloser); ok {
		defer closer.Close()
	}
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		cancel()
	}()

	storage, err := bridgeStore(dir)
	if err != nil {
		return out.report(bootstrap.Generation, bridgeStoreError(err))
	}
	defer storage.lock.Close()
	if storage.deviceOwner() != bootstrap.OwnerID || storage.deviceID() != bootstrap.DeviceID {
		return out.report(bootstrap.Generation, newBridgeError("FORBIDDEN", "Bootstrap identity does not match the enrolled device"))
	}
	server, err := bridgeOrigin(firstNonEmpty(bootstrap.Server, storage.get("bridgeServer"), officialOrigin))
	if err != nil {
		return out.report(bootstrap.Generation, err)
	}
	ipc, capabilities, err := connectBridgeIPC(ctx, bootstrap, bridgeHandshakeTimeout)
	if ctx.Err() != nil {
		if ipc != nil {
			_ = ipc.conn.Close()
		}
		return nil
	}
	if err != nil {
		return out.report(bootstrap.Generation, err)
	}
	defer ipc.conn.Close()

	service, stop := context.WithCancel(ctx)
	defer stop()
	closeIPC := context.AfterFunc(ctx, func() { _ = ipc.conn.Close() })
	defer closeIPC()
	accountOrigin := firstNonEmpty(storage.get("bridgeAPI"), server)
	api := newUpstream(accountOrigin)
	defer api.client.CloseIdleConnections()
	client, err := workbenchClient("")
	if err != nil {
		return out.report(bootstrap.Generation, err)
	}
	defer client.CloseIdleConnections()
	host, _ := os.Hostname()
	host = strings.Map(func(char rune) rune {
		if unicode.IsControl(char) {
			return -1
		}
		return char
	}, host)
	name := "PI-Desktop"
	if chars := []rune(host); len(chars) != 0 {
		name += " · " + string(chars[:min(len(chars), 150)])
	}
	a := &agent{ctx: service, store: storage, api: api, webClient: client, multiRelay: true,
		id: bootstrap.DeviceID, name: name, web: server, stun: firstNonEmpty(storage.get("bridgeSTUN"), "stun:stun.cloudflare.com:3478"),
		owner: bootstrap.OwnerID, peers: make(map[string]*peer)}
	backend := newBridgeBackend(a, ipc, capabilities)

	relay := ""
	status := func(state, detail string) {
		a.mu.Lock()
		peers := len(a.peers)
		a.mu.Unlock()
		out.emit(map[string]any{"type": "status", "generation": bootstrap.Generation,
			"state": state, "relay": relay, "peers": peers, "detail": detail})
	}
	status("connecting", "")
	revoke := func() {
		out.emit(map[string]string{"type": "revoked", "generation": bootstrap.Generation,
			"deviceId": a.id, "reason": "Device binding was revoked"})
		cancel()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		firstReady := true
		a.runUplinkWith(uplinkPort{
			peer: backend.port(),
			ready: func(id string) {
				relay = id
				if firstReady {
					firstReady = false
					out.emit(map[string]any{"type": "ready", "generation": bootstrap.Generation,
						"deviceId": a.id, "relay": relay, "bridgeVersion": companionVersion(), "capabilities": backend.capabilities})
				}
				status("ready", "")
			},
			reconnecting: func() { status("reconnecting", "Relay connection interrupted") },
			revoked:      revoke,
		})
	}()
	err = ipc.serve(ctx, backend.event, stop)
	stop()
	_ = ipc.conn.Close()
	<-done
	a.revokePeers()
	a.peerWorkers.Wait()
	status("stopped", "")
	if err != nil && ctx.Err() == nil {
		return out.report(bootstrap.Generation, err)
	}
	return nil
}
