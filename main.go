package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const accountTimeout = 22 * time.Second

func lanIPs() []net.IP {
	var ips []net.IP
	interfaces, _ := net.Interfaces()
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			ip, _, _ := net.ParseCIDR(a.String())
			if ip.To4() != nil && ip.IsPrivate() {
				ips = append(ips, ip.To4())
			}
		}
	}
	return ips
}
func devCertificate(dir string, ips []net.IP) (tls.Certificate, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return tls.Certificate{}, err
	}
	path := filepath.Join(dir, "lan-preview.pem")
	if data, e := os.ReadFile(path); e == nil {
		existing, e := tls.X509KeyPair(data, data)
		if e == nil && existing.Leaf != nil && time.Until(existing.Leaf.NotAfter) > 24*time.Hour {
			valid := true
			for _, ip := range ips {
				if existing.Leaf.VerifyHostname(ip.String()) != nil {
					valid = false
					break
				}
			}
			if valid {
				return existing, nil
			}
		}
	} else if !os.IsNotExist(e) {
		return tls.Certificate{}, e
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	cert := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "iAgent Browser LAN preview"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(30 * 24 * time.Hour), DNSNames: []string{"localhost"}, IPAddresses: append(ips, net.ParseIP("127.0.0.1")), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	bundle := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	if err = savePrivateFile(path, bundle); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(bundle, bundle)
}
func serve(ctx context.Context, addr string, handler http.Handler, certificate *tls.Certificate, fail chan<- error) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if certificate != nil {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*certificate}, MinVersion: tls.VersionTLS12})
	}
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: 8 * time.Second, IdleTimeout: 90 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go func() {
		if e := srv.Serve(ln); e != nil && !errors.Is(e, http.ErrServerClosed) {
			fail <- e
		}
	}()
	return nil
}
func run() error {
	if len(os.Args) < 2 {
		return errors.New("用法: iagent-browser dev | web | relay | enroll | agent | allow | uninstall")
	}
	mode := os.Args[1]
	switch mode {
	case "relay":
		return runRelayCLI(os.Args[2:])
	case "uninstall":
		return runUninstallCLI(os.Args[2:])
	case "setup", "installed-start":
		return runInstallCLI(mode, os.Args[2:])
	case "dev", "web", "agent", "enroll", "allow", "bound-port":
	default:
		return errors.New("可用命令: dev、web、relay、enroll、agent、allow、uninstall")
	}
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	configDir, _ := os.UserConfigDir()
	host, _ := os.Hostname()
	listen := flags.String("listen", "127.0.0.1:17880", "Web 服务监听地址")
	httpsAddr := flags.String("https-listen", ":18443", "dev 局域网 HTTPS 监听地址，空值关闭")
	port := flags.Int("local-port", 17890, "本地客户端回环端口")
	entry := flags.String("runtime", "runtime/pi.mjs", "本机 iAgent 入口")
	data := flags.String("data", filepath.Join(configDir, "iAgent Browser"), "本机消息目录")
	projectBase := flags.String("workspace-root", os.Getenv("IAGENT_WORKSPACE_ROOT"), "设备默认授权的项目目录")
	webData := flags.String("web-data", filepath.Join(configDir, "iAgent Browser", "web"), "工作台设备登记目录")
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	downloads := flags.String("downloads", filepath.Join(filepath.Dir(executable), "downloads"), "Agent 安装包目录")
	trust := flags.String("ca", "", "绑定时使用的工作台证书")
	name := flags.String("name", host, "设备名称")
	web := flags.String("web", "", "浏览器工作台的 origin")
	browserOrigin := flags.String("browser-origin", "", "另一个允许连接本机 Agent 的浏览器 origin")
	apiOrigin := flags.String("api", officialOrigin, "iAgent API origin")
	stun := flags.String("stun", "stun:stun.cloudflare.com:3478", "公网 STUN 地址")
	certFile := flags.String("cert", "", "HTTPS 证书文件")
	keyFile := flags.String("key", "", "HTTPS 私钥文件")
	if err := flags.Parse(os.Args[2:]); err != nil {
		return err
	}
	if mode == "bound-port" {
		raw, e := os.ReadFile(filepath.Join(*data, "device.json"))
		if e != nil {
			return e
		}
		var metadata map[string]string
		var settings agentSettings
		if json.Unmarshal(raw, &metadata) != nil || metadata["owner"] == "" || json.Unmarshal([]byte(metadata["connection"]), &settings) != nil || settings.Web != *web || settings.Port <= 0 {
			return errors.New("未绑定到此工作台")
		}
		fmt.Println(settings.Port)
		return nil
	}
	if mode == "allow" {
		if flags.NArg() != 1 {
			return errors.New("用法: iagent-browser allow 项目目录")
		}
		w := &workspaces{dir: filepath.Join(*data, "workspaces")}
		if err := os.MkdirAll(w.dir, 0700); err != nil {
			return err
		}
		w.private, err = canonical(*data)
		if err != nil {
			return err
		}
		path, err := filepath.Abs(flags.Arg(0))
		if err != nil {
			return err
		}
		pr, err := w.grant(path)
		if err == nil {
			fmt.Println(pr.Path)
		}
		return err
	}
	if *web == "" {
		*web = "http://" + *listen
	}
	*web = strings.TrimRight(*web, "/")
	origins := []string{*web}
	if *browserOrigin != "" {
		origins = append(origins, strings.TrimRight(*browserOrigin, "/"))
	}
	for _, s := range append([]string{*apiOrigin}, origins...) {
		u, e := url.Parse(s)
		if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("无效的服务 origin %s", s)
		}
	}
	if (mode == "enroll" || mode == "agent") && strings.HasPrefix(*web, "http://") {
		u, _ := url.Parse(*web)
		if u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback() {
			return errors.New("远程 Web 服务请使用 HTTPS")
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	fail := make(chan error, 3)
	api := newUpstream(*apiOrigin)
	var cert *tls.Certificate
	if *certFile != "" || *keyFile != "" {
		c, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			return err
		}
		cert = &c
	}
	if mode == "web" || mode == "dev" {
		registry, err := openRegistry(*webData)
		if err != nil {
			return err
		}
		h := &hub{api: api, devices: map[string]*onlineDevice{}, registry: registry, downloads: *downloads, installSite: *web,
			port: *port, stun: *stun, agentConfig: agentSettings{Port: *port, API: api.base, STUN: *stun, Origins: origins}}
		var mainCert *tls.Certificate
		if mode == "web" {
			mainCert = cert
		}
		if mode == "dev" && *httpsAddr != "" {
			ips := lanIPs()
			if cert == nil {
				c, err := devCertificate(*data, ips)
				if err != nil {
					return err
				}
				cert = &c
			}
			_, p, _ := net.SplitHostPort(*httpsAddr)
			for _, ip := range ips {
				address := "https://" + net.JoinHostPort(ip.String(), p)
				h.agentConfig.Origins = append(h.agentConfig.Origins, address)
				log.Printf("局域网工作台 %s", address)
			}
			u, _ := url.Parse(*web)
			if len(ips) > 0 && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()) {
				h.installSite = h.agentConfig.Origins[1]
				leaf, err := x509.ParseCertificate(cert.Certificate[0])
				if err != nil {
					return err
				}
				pin := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
				h.installPin = "sha256//" + base64.StdEncoding.EncodeToString(pin[:])
				h.publicCert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})
			}
			if err := serve(ctx, *httpsAddr, h.handler(), cert, fail); err != nil {
				return err
			}
		}
		if err := serve(ctx, *listen, h.handler(), mainCert, fail); err != nil {
			return err
		}
		log.Printf("工作台 %s", *web)
	} else if mode == "agent" {
		return runAgent(ctx, cancel, fail, *data, *web, *name, *entry, *projectBase, *port, api, *stun)
	} else {
		machine, err := acquireAgentLock(agentInstanceAddress)
		if isLockInUse(err) {
			return errAgentRunning
		}
		if err != nil {
			return err
		}
		defer machine.Close()
		s, err := openStore(*data)
		if err != nil {
			return err
		}
		defer s.lock.Unlock()
		var pem []byte
		if *trust != "" {
			pem, err = os.ReadFile(*trust)
			if err != nil {
				return err
			}
		}
		return enroll(ctx, s, *web, string(pem), os.Stdin)
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-fail:
		return err
	}
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
