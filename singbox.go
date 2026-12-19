package main

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultSNI = "www.analog.com"

func (p *Panel) clashPort() int {
	if p.clashPortVal == 0 {
		if v := os.Getenv("ZULPO_CLASH_PORT"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				p.clashPortVal = n
				return n
			}
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			p.clashPortVal = ln.Addr().(*net.TCPAddr).Port
			ln.Close()
		} else {
			p.clashPortVal = 19090
		}
	}
	return p.clashPortVal
}

var protocols = map[string]bool{
	"vless-reality": true, "vless-ws": true, "trojan-ws": true, "vless-grpc": true,
	"anytls": true, "any-reality": true, "hysteria2": true, "shadowsocks": true,
	"vless-tcp": true, "socks5": true,
}

func realityKeys() (priv, pub string) {
	k, _ := ecdh.X25519().GenerateKey(rand.Reader)
	return b64url(k.Bytes()), b64url(k.PublicKey().Bytes())
}

func (p *Panel) certPaths() (string, string) {
	return filepath.Join(p.dataDir, "cert.pem"), filepath.Join(p.dataDir, "key.pem")
}

func (p *Panel) ensureCert() error {
	certPath, keyPath := p.certPaths()
	if _, err := os.Stat(certPath); err == nil {
		if _, err := os.Stat(keyPath); err == nil {
			return nil
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: defaultSNI},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{defaultSNI, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	certOut, err := os.Create(certPath)
	if err != nil {
		return err
	}
	pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	certOut.Close()
	keyOut, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	pem.Encode(keyOut, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return keyOut.Close()
}

const defaultAnyTLSPadding = "stop=8\n0=30-30\n1=100-400\n2=400-500,c,500-1000,c,500-1000,c,500-1000,c,500-1000\n3=9-9,500-1000\n4=500-1000\n5=500-1000\n6=500-1000\n7=500-1000"

// deriveRealityPublic derives the X25519 public key from a base64url private key.
func deriveRealityPublic(priv string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(priv))
	if err != nil || len(b) != 32 {
		return "", fmt.Errorf("privateKey 不合法（需 32 字节 base64url）")
	}
	k, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return "", fmt.Errorf("privateKey 不合法: %v", err)
	}
	return b64url(k.PublicKey().Bytes()), nil
}

// hopPorts parses hy2HopPorts ("20000-20010" / "20001,20002" / mixed).
// Invalid or oversized specs yield nil here; create/edit validates strictly.
func hopPorts(n *Node) []int {
	if n.Protocol != "hysteria2" || strings.TrimSpace(n.Hy2HopPorts) == "" {
		return nil
	}
	ports, err := parsePortPool(n.Hy2HopPorts)
	if err != nil || len(ports) > 64 {
		return nil
	}
	var out []int
	for _, p := range ports {
		if p != n.Port {
			out = append(out, p)
		}
	}
	return out
}

func validateHopPorts(n *Node) error {
	if strings.TrimSpace(n.Hy2HopPorts) == "" {
		return nil
	}
	ports, err := parsePortPool(n.Hy2HopPorts)
	if err != nil {
		return fmt.Errorf("端口跳跃范围不合法: %v", err)
	}
	if len(ports) > 64 {
		return fmt.Errorf("端口跳跃最多 64 个端口")
	}
	return nil
}

// fillNodeSecrets fills only missing secrets/defaults; user-supplied
// uuid/password/keys/etc. are kept as-is.
func fillNodeSecrets(n *Node) {
	if n.SNI == "" {
		n.SNI = defaultSNI
	}
	if n.WSHost == "" {
		n.WSHost = n.SNI
	}
	if n.Fingerprint == "" {
		n.Fingerprint = "chrome"
	}
	switch n.Protocol {
	case "vless-reality", "any-reality":
		if n.UUID == "" {
			n.UUID = newUUID()
		}
		if n.PrivateKey == "" && n.PublicKey == "" {
			n.PrivateKey, n.PublicKey = realityKeys()
		} else if n.PublicKey == "" {
			if pub, err := deriveRealityPublic(n.PrivateKey); err == nil {
				n.PublicKey = pub
			}
		}
		if n.ShortID == "" {
			n.ShortID = randHex(4)
		}
		if n.RealityDest == "" {
			n.RealityDest = n.SNI
		}
		if n.Protocol == "vless-reality" && n.Flow == "" {
			n.Flow = "xtls-rprx-vision"
		}
		if n.Protocol == "any-reality" && n.Password == "" {
			n.Password = randPassword(16)
		}
	case "vless-ws", "vless-grpc", "vless-tcp":
		if n.UUID == "" {
			n.UUID = newUUID()
		}
		if n.WSPath == "" {
			n.WSPath = "/" + randHex(4)
		}
		if n.GRPCService == "" {
			n.GRPCService = randHex(4)
		}
	case "trojan-ws":
		if n.Password == "" {
			n.Password = randPassword(16)
		}
		if n.WSPath == "" {
			n.WSPath = "/" + randHex(4)
		}
	case "anytls":
		if n.Password == "" {
			n.Password = randPassword(16)
		}
	case "hysteria2":
		if n.Password == "" {
			n.Password = randPassword(16)
		}
		if n.Obfs && n.ObfsPassword == "" {
			n.ObfsPassword = randPassword(16)
		}
	case "shadowsocks":
		if n.Method == "" {
			n.Method = "2022-blake3-aes-128-gcm"
		}
		if n.Password == "" {
			k := make([]byte, 16)
			rand.Read(k)
			n.Password = base64.StdEncoding.EncodeToString(k)
		}
		if n.ShadowTLS && n.ShadowTLSPass == "" {
			n.ShadowTLSPass = randPassword(16)
		}
		if n.ShadowTLSVersion == 0 {
			n.ShadowTLSVersion = 3
		}
	case "socks5":
		if n.Username == "" {
			n.Username = "user" + randHex(2)
		}
		if n.Password == "" {
			n.Password = randPassword(16)
		}
	}
	if (n.Protocol == "anytls" || n.Protocol == "any-reality") && strings.TrimSpace(n.AnyTLSPadding) == "" {
		n.AnyTLSPadding = defaultAnyTLSPadding
	}
	if n.ALPN == "" {
		switch n.Protocol {
		case "vless-grpc":
			n.ALPN = "h2"
		case "hysteria2":
			n.ALPN = "h3"
		}
	}
}

// validateNodeFields checks user-supplied full fields before apply.
func validateNodeFields(n *Node) error {
	if n.UUID != "" {
		u := strings.ReplaceAll(n.UUID, "-", "")
		if len(u) != 32 {
			return fmt.Errorf("uuid 不合法")
		}
		for _, c := range u {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return fmt.Errorf("uuid 不合法")
			}
		}
	}
	if n.PrivateKey == "" && n.PublicKey != "" {
		return fmt.Errorf("只提供 publicKey 无法生成 Reality 配置，请同时提供 privateKey 或都不填自动生成")
	}
	if n.PrivateKey != "" {
		if _, err := deriveRealityPublic(n.PrivateKey); err != nil {
			return err
		}
	}
	if n.ShortID != "" {
		if len(n.ShortID) > 16 || len(n.ShortID)%2 != 0 {
			return fmt.Errorf("shortId 需为偶数位十六进制（最多 16 位）")
		}
		for _, c := range n.ShortID {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return fmt.Errorf("shortId 需为十六进制")
			}
		}
	}
	if n.Flow != "" && n.Flow != "xtls-rprx-vision" {
		return fmt.Errorf("flow 只支持 xtls-rprx-vision 或留空")
	}
	if n.Hy2UpMbps < 0 || n.Hy2DownMbps < 0 || n.Hy2UpMbps > 100000 || n.Hy2DownMbps > 100000 {
		return fmt.Errorf("hysteria2 上下行 Mbps 不合法")
	}
	if n.ShadowTLSVersion != 0 && (n.ShadowTLSVersion < 1 || n.ShadowTLSVersion > 3) {
		return fmt.Errorf("shadowtlsVersion 只支持 1/2/3")
	}
	return validateHopPorts(n)
}

func alpnList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func paddingScheme(s string) []string {
	s = strings.ReplaceAll(s, ";", "\n")
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		out = paddingScheme(defaultAnyTLSPadding)
	}
	return out
}

// realityDestHostPort splits "host" / "host:port" (default 443).
func realityDestHostPort(dest, sni string) (string, int) {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		dest = sni
	}
	if h, p, err := net.SplitHostPort(dest); err == nil {
		if port, err := strconv.Atoi(p); err == nil && port > 0 && port <= 65535 {
			return h, port
		}
		return h, 443
	}
	return strings.Trim(dest, "[]"), 443
}

func (p *Panel) listenAddr() string {
	if p.store.IPv6Enabled {
		return "::"
	}
	return "0.0.0.0"
}

func (p *Panel) tlsInbound(n *Node, reality bool) map[string]interface{} {
	certPath, keyPath := p.certPaths()
	var t map[string]interface{}
	if reality {
		destHost, destPort := realityDestHostPort(n.RealityDest, n.SNI)
		t = map[string]interface{}{
			"enabled": true, "server_name": n.SNI,
			"reality": map[string]interface{}{
				"enabled":     true,
				"handshake":   map[string]interface{}{"server": destHost, "server_port": destPort},
				"private_key": n.PrivateKey, "short_id": []string{n.ShortID},
			},
		}
	} else {
		t = map[string]interface{}{
			"enabled": true, "server_name": n.SNI,
			"certificate_path": certPath, "key_path": keyPath,
		}
	}
	if alpn := alpnList(n.ALPN); len(alpn) > 0 {
		t["alpn"] = alpn
	}
	return t
}

func wsTransport(n *Node) map[string]interface{} {
	tr := map[string]interface{}{"type": "ws", "path": n.WSPath, "max_early_data": 2048, "early_data_header_name": "Sec-WebSocket-Protocol"}
	host := n.WSHost
	if host == "" {
		host = n.SNI
	}
	if host != "" {
		tr["headers"] = map[string]interface{}{"Host": host}
	}
	return tr
}

// inboundJSON returns main inbound(s) for a node; shadowtls adds inner ss.
func (p *Panel) inboundJSON(n *Node) []map[string]interface{} {
	tag := "in-" + n.ID
	base := map[string]interface{}{"tag": tag, "listen": p.listenAddr(), "listen_port": n.Port}
	switch n.Protocol {
	case "vless-reality":
		base["type"] = "vless"
		base["users"] = []map[string]interface{}{{"uuid": n.UUID, "flow": n.Flow}}
		base["tls"] = p.tlsInbound(n, true)
	case "vless-ws":
		base["type"] = "vless"
		base["users"] = []map[string]interface{}{{"uuid": n.UUID, "flow": n.Flow}}
		base["tls"] = p.tlsInbound(n, false)
		base["transport"] = wsTransport(n)
	case "trojan-ws":
		base["type"] = "trojan"
		base["users"] = []map[string]interface{}{{"password": n.Password}}
		base["tls"] = p.tlsInbound(n, false)
		base["transport"] = wsTransport(n)
	case "vless-grpc":
		base["type"] = "vless"
		base["users"] = []map[string]interface{}{{"uuid": n.UUID, "flow": n.Flow}}
		base["tls"] = p.tlsInbound(n, false)
		base["transport"] = map[string]interface{}{"type": "grpc", "service_name": n.GRPCService}
	case "vless-tcp":
		base["type"] = "vless"
		base["users"] = []map[string]interface{}{{"uuid": n.UUID, "flow": n.Flow}}
	case "anytls":
		base["type"] = "anytls"
		base["users"] = []map[string]interface{}{{"password": n.Password}}
		base["tls"] = p.tlsInbound(n, false)
		base["padding_scheme"] = paddingScheme(n.AnyTLSPadding)
	case "any-reality":
		base["type"] = "anytls"
		base["users"] = []map[string]interface{}{{"password": n.Password}}
		base["tls"] = p.tlsInbound(n, true)
		base["padding_scheme"] = paddingScheme(n.AnyTLSPadding)
	case "hysteria2":
		base["type"] = "hysteria2"
		base["users"] = []map[string]interface{}{{"password": n.Password}}
		base["tls"] = p.tlsInbound(n, false)
		if n.Hy2UpMbps > 0 {
			base["up_mbps"] = n.Hy2UpMbps
		}
		if n.Hy2DownMbps > 0 {
			base["down_mbps"] = n.Hy2DownMbps
		}
		if n.Obfs {
			base["obfs"] = map[string]interface{}{"type": "salamander", "password": n.ObfsPassword}
		}
		// port hopping: extra identical inbounds on each hop port
		inbounds := []map[string]interface{}{base}
		for _, hp := range hopPorts(n) {
			extra := map[string]interface{}{}
			for k, v := range base {
				extra[k] = v
			}
			extra["tag"] = fmt.Sprintf("%s-hop-%d", tag, hp)
			extra["listen_port"] = hp
			inbounds = append(inbounds, extra)
		}
		return inbounds
	case "shadowsocks":
		if n.ShadowTLS {
			innerTag := tag + "-inner"
			ver := n.ShadowTLSVersion
			if ver < 1 || ver > 3 {
				ver = 3
			}
			base["type"] = "shadowtls"
			base["version"] = ver
			switch ver {
			case 3:
				base["users"] = []map[string]interface{}{{"password": n.ShadowTLSPass}}
			case 2:
				base["password"] = n.ShadowTLSPass
			}
			base["handshake"] = map[string]interface{}{"server": n.SNI, "server_port": 443}
			base["detour"] = innerTag
			inner := map[string]interface{}{
				"type": "shadowsocks", "tag": innerTag, "listen": "127.0.0.1", "listen_port": 0,
				"method": n.Method, "password": n.Password,
			}
			return []map[string]interface{}{base, inner}
		}
		base["type"] = "shadowsocks"
		base["method"] = n.Method
		base["password"] = n.Password
	case "socks5":
		base["type"] = "socks"
		base["users"] = []map[string]interface{}{{"username": n.Username, "password": n.Password}}
	}
	return []map[string]interface{}{base}
}

func (p *Panel) buildConfig() map[string]interface{} {
	s := p.store
	var dnsServer map[string]interface{}
	switch s.DNS {
	case "cloudflare":
		dnsServer = map[string]interface{}{"type": "https", "tag": "dns", "server": "1.1.1.1", "server_port": 443, "path": "/dns-query"}
	case "google":
		dnsServer = map[string]interface{}{"type": "https", "tag": "dns", "server": "8.8.8.8", "server_port": 443, "path": "/dns-query"}
	default:
		dnsServer = map[string]interface{}{"type": "local", "tag": "dns", "prefer_go": true}
	}
	strategy := s.dnsStrategy()
	inbounds := []map[string]interface{}{}
	rules := []map[string]interface{}{}
	for _, n := range s.Nodes {
		if !n.Enabled {
			continue
		}
		inbounds = append(inbounds, p.inboundJSON(n)...)
		exitTag := "direct"
		if e := s.exitByID(n.ExitID); e != nil && e.ID != "direct" {
			exitTag = "exit-" + e.ID
		}
		tags := []string{"in-" + n.ID}
		for _, hp := range hopPorts(n) {
			tags = append(tags, fmt.Sprintf("in-%s-hop-%d", n.ID, hp))
		}
		rules = append(rules, map[string]interface{}{"inbound": tags, "action": "route", "outbound": exitTag})
	}
	outbounds := []map[string]interface{}{
		{"type": "direct", "tag": "direct"},
		{"type": "block", "tag": "exit-block"},
	}
	for _, e := range s.Exits {
		if e.Outbound == nil {
			continue
		}
		ob := map[string]interface{}{}
		for k, v := range e.Outbound {
			ob[k] = v
		}
		ob["tag"] = "exit-" + e.ID
		outbounds = append(outbounds, ob)
	}
	dnsCfg := map[string]interface{}{
		"servers": []map[string]interface{}{dnsServer},
		"final":   "dns", "strategy": strategy,
	}
	// sing-box DNS cache: on = cache_capacity, off = disable_cache
	if s.dnsCacheEnabled() {
		dnsCfg["cache_capacity"] = 4096
	} else {
		dnsCfg["disable_cache"] = true
	}
	return map[string]interface{}{
		"log":       map[string]interface{}{"level": "warn", "timestamp": true},
		"dns":       dnsCfg,
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route": map[string]interface{}{
			"rules": rules, "final": "direct",
			"default_domain_resolver": map[string]interface{}{"server": "dns", "strategy": strategy},
		},
		"experimental": map[string]interface{}{
			"clash_api": map[string]interface{}{
				"external_controller": fmt.Sprintf("127.0.0.1:%d", p.clashPort()),
				"secret":              s.ClashSecret,
			},
			// NOTE: official sing-box builds lack with_v2ray_api, so
			// per-node traffic comes from clash_api /connections sampling.
		},
	}
}

func (p *Panel) configPath() string { return filepath.Join(p.dataDir, "config.json") }

func (p *Panel) writeConfigAndCheck(bin string) error {
	cfg := p.buildConfig()
	data, _ := json.MarshalIndent(cfg, "", "  ")
	tmp := p.configPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if bin != "" {
		out, err := exec.Command(bin, "check", "-c", tmp).CombinedOutput()
		if err != nil {
			os.Remove(tmp)
			return fmt.Errorf("核心配置检查失败: %s", strings.TrimSpace(string(out)))
		}
	}
	return os.Rename(tmp, p.configPath())
}

// ---- core process ----

type coreProc struct {
	mu   sync.Mutex
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *Panel) coreVersion() string {
	out, err := exec.Command(p.coreBin, "version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) >= 3 {
		return fields[2]
	}
	return strings.TrimSpace(string(out))
}

func (p *Panel) coreRunning() bool {
	p.core.mu.Lock()
	defer p.core.mu.Unlock()
	return p.core.cmd != nil && p.core.cmd.Process != nil &&
		p.core.cmd.ProcessState == nil
}

func (p *Panel) startCore() error {
	p.core.mu.Lock()
	defer p.core.mu.Unlock()
	if p.core.cmd != nil && p.core.cmd.ProcessState == nil {
		return nil
	}
	cmd := exec.Command(p.coreBin, "run", "-c", p.configPath())
	cmd.Stdout = &logWriter{p: p, prefix: "core"}
	cmd.Stderr = &logWriter{p: p, prefix: "core"}
	if err := cmd.Start(); err != nil {
		return err
	}
	p.core.cmd = cmd
	done := make(chan struct{})
	p.core.done = done
	go func() {
		cmd.Wait()
		close(done)
	}()
	return nil
}

func (p *Panel) stopCore() {
	p.core.mu.Lock()
	defer p.core.mu.Unlock()
	if p.core.cmd != nil && p.core.cmd.Process != nil && p.core.cmd.ProcessState == nil {
		p.core.cmd.Process.Kill()
		if p.core.done != nil {
			select {
			case <-p.core.done:
			case <-time.After(5 * time.Second):
			}
		}
	}
	p.core.cmd = nil
	p.core.done = nil
}

// applyConfig regenerates config, checks, restarts core. Caller holds p.mu.
// If the user manually stopped the core, only the config is written/checked.
func (p *Panel) applyConfig() error {
	if err := p.ensureCert(); err != nil {
		return err
	}
	if err := p.writeConfigAndCheck(p.coreBin); err != nil {
		p.log("配置应用失败: " + err.Error())
		return err
	}
	if p.coreManuallyStopped {
		p.stopCore()
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		p.stopCore()
		if err := p.startCore(); err != nil {
			p.log("核心启动失败: " + err.Error())
			time.Sleep(time.Second)
			continue
		}
		time.Sleep(400 * time.Millisecond)
		if p.coreRunning() {
			return nil
		}
		p.log(fmt.Sprintf("核心启动后退出，第 %d 次重试", attempt+1))
		time.Sleep(time.Second)
	}
	return fmt.Errorf("核心启动后退出，请看日志")
}

// ---- logging: keep latest 200 lines ----

const maxLogLines = 200

type logWriter struct {
	p      *Panel
	prefix string
	buf    []byte
}

func (w *logWriter) Write(b []byte) (int, error) {
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
		if line != "" {
			w.p.appendLog(line)
		}
	}
	return len(b), nil
}

func (p *Panel) logPath() string { return filepath.Join(p.dataDir, "panel.log") }

func (p *Panel) log(msg string) {
	p.appendLog(time.Now().Format("2006-01-02 15:04:05") + " [panel] " + msg)
}

func (p *Panel) appendLog(line string) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	f, err := os.OpenFile(p.logPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	f.WriteString(line + "\n")
	f.Close()
	// trim to latest 200 lines
	data, err := os.ReadFile(p.logPath())
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > maxLogLines {
		lines = lines[len(lines)-maxLogLines:]
		os.WriteFile(p.logPath(), []byte(strings.Join(lines, "\n")+"\n"), 0644)
	}
}

func (p *Panel) readLogs() []string {
	data, err := os.ReadFile(p.logPath())
	if err != nil {
		return []string{}
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{}
	}
	if len(lines) > maxLogLines {
		lines = lines[len(lines)-maxLogLines:]
	}
	return lines
}

// ---- public IP ----

func (p *Panel) publicIPs() (string, string) {
	if v := os.Getenv("ZULPO_SERVER_IP"); v != "" {
		if isIPv6(v) {
			return "", v
		}
		return v, ""
	}
	if time.Since(p.ipChecked) < 10*time.Minute && (p.ip4 != "" || p.ip6 != "") {
		return p.ip4, p.ip6
	}
	p.ipChecked = time.Now()
	fetch := func(u string) string {
		client := &http.Client{Timeout: 4 * time.Second}
		resp, err := client.Get(u)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
		ip := strings.TrimSpace(string(b))
		if net.ParseIP(ip) != nil {
			return ip
		}
		return ""
	}
	if ip := fetch("https://api.ipify.org"); ip != "" {
		p.ip4 = ip
	}
	if ip := fetch("https://api64.ipify.org"); ip != "" && isIPv6(ip) {
		p.ip6 = ip
	}
	if p.ip4 == "" && p.ip6 == "" {
		// fallback: local outbound addr
		if conn, err := net.Dial("udp", "8.8.8.8:80"); err == nil {
			p.ip4 = conn.LocalAddr().(*net.UDPAddr).IP.String()
			conn.Close()
		}
	}
	return p.ip4, p.ip6
}

func (p *Panel) linkHost() string {
	ip4, ip6 := p.publicIPs()
	if ip4 != "" {
		return ip4
	}
	if ip6 != "" {
		return ip6
	}
	return "127.0.0.1"
}

// ---- share links ----

func (p *Panel) nodeLink(n *Node) string {
	host := hostForLink(p.linkHost())
	name := urlEncode(n.Name)
	fp := n.Fingerprint
	if fp == "" {
		fp = "chrome"
	}
	wsHost := n.WSHost
	if wsHost == "" {
		wsHost = n.SNI
	}
	alpnParam := ""
	if n.ALPN != "" {
		alpnParam = "&alpn=" + urlEncode(n.ALPN)
	}
	spxParam := ""
	if n.SpiderX != "" {
		spxParam = "&spx=" + urlEncode(n.SpiderX)
	}
	switch n.Protocol {
	case "vless-reality":
		flowParam := ""
		if n.Flow != "" {
			flowParam = "&flow=" + n.Flow
		}
		return fmt.Sprintf("vless://%s@%s:%d?encryption=none%s&security=reality&sni=%s&fp=%s&pbk=%s&sid=%s&type=tcp&headerType=none%s%s#%s",
			n.UUID, host, n.Port, flowParam, n.SNI, fp, n.PublicKey, n.ShortID, alpnParam, spxParam, name)
	case "vless-ws":
		return fmt.Sprintf("vless://%s@%s:%d?encryption=none&security=tls&sni=%s&fp=%s&insecure=1&allowInsecure=1&type=ws&host=%s&path=%s%s#%s",
			n.UUID, host, n.Port, n.SNI, fp, wsHost, urlEncode(n.WSPath+"?ed=2048"), alpnParam, name)
	case "trojan-ws":
		return fmt.Sprintf("trojan://%s@%s:%d?security=tls&sni=%s&fp=%s&insecure=1&allowInsecure=1&type=ws&host=%s&path=%s%s#%s",
			urlEncode(n.Password), host, n.Port, n.SNI, fp, wsHost, urlEncode(n.WSPath+"?ed=2048"), alpnParam, name)
	case "vless-grpc":
		return fmt.Sprintf("vless://%s@%s:%d?encryption=none&security=tls&sni=%s&fp=%s&insecure=1&allowInsecure=1&type=grpc&serviceName=%s%s#%s",
			n.UUID, host, n.Port, n.SNI, fp, n.GRPCService, alpnParam, name)
	case "vless-tcp":
		return fmt.Sprintf("vless://%s@%s:%d?encryption=none&security=none&type=tcp#%s", n.UUID, host, n.Port, name)
	case "anytls":
		return fmt.Sprintf("anytls://%s@%s:%d?security=tls&sni=%s&fp=%s&insecure=1&allowInsecure=1&type=tcp%s#%s",
			urlEncode(n.Password), host, n.Port, n.SNI, fp, alpnParam, name)
	case "any-reality":
		return fmt.Sprintf("anytls://%s@%s:%d?security=reality&sni=%s&fp=%s&pbk=%s&sid=%s&type=tcp&headerType=none%s%s#%s",
			urlEncode(n.Password), host, n.Port, n.SNI, fp, n.PublicKey, n.ShortID, alpnParam, spxParam, name)
	case "hysteria2":
		link := fmt.Sprintf("hysteria2://%s@%s:%d?sni=%s&insecure=1", urlEncode(n.Password), host, n.Port, n.SNI)
		if n.Obfs {
			link += "&obfs=salamander&obfs-password=" + urlEncode(n.ObfsPassword)
		}
		if strings.TrimSpace(n.Hy2HopPorts) != "" {
			link += "&mport=" + urlEncode(strings.TrimSpace(n.Hy2HopPorts))
		}
		if n.Hy2UpMbps > 0 {
			link += fmt.Sprintf("&upmbps=%d", n.Hy2UpMbps)
		}
		if n.Hy2DownMbps > 0 {
			link += fmt.Sprintf("&downmbps=%d", n.Hy2DownMbps)
		}
		return link + "#" + name
	case "shadowsocks":
		userinfo := base64.RawURLEncoding.EncodeToString([]byte(n.Method + ":" + n.Password))
		link := fmt.Sprintf("ss://%s@%s:%d", userinfo, host, n.Port)
		if n.ShadowTLS {
			ver := n.ShadowTLSVersion
			if ver < 1 || ver > 3 {
				ver = 3
			}
			plugin := fmt.Sprintf("shadow-tls;host=%s;password=%s;version=%d", n.SNI, n.ShadowTLSPass, ver)
			link += "?plugin=" + urlEncode(plugin)
		}
		return link + "#" + name
	case "socks5":
		return fmt.Sprintf("socks5://%s:%s@%s:%d#%s", urlEncode(n.Username), urlEncode(n.Password), host, n.Port, name)
	}
	return ""
}

// ---- connection counts via clash API, fallback /proc ----

type connCounts struct{ tcp, udp int }

type clashConn struct {
	ID         string
	Network    string
	InboundTag string
	NodeID     string
	Upload     uint64
	Download   uint64
}

// nodeIDFromInboundTag maps "in-<id>", "in-<id>-hop-<port>", "in-<id>-inner"
// back to the node id.
func nodeIDFromInboundTag(tag string) string {
	id := strings.TrimPrefix(tag, "in-")
	if i := strings.Index(id, "-hop-"); i >= 0 {
		id = id[:i]
	}
	id = strings.TrimSuffix(id, "-inner")
	return id
}

// fetchClashConnections reads clash_api /connections. Each connection carries
// upload/download bytes; the inbound tag is in metadata.type as
// "<inboundType>/<inboundTag>" (there is no metadata.inbound field).
// ok=false means the API was unreachable (core stopped / not up yet).
func (p *Panel) fetchClashConnections() ([]clashConn, bool) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/connections", p.clashPort()), nil)
	req.Header.Set("Authorization", "Bearer "+p.store.ClashSecret)
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, false
	}
	var body struct {
		Connections []struct {
			ID       string `json:"id"`
			Upload   uint64 `json:"upload"`
			Download uint64 `json:"download"`
			Metadata struct {
				Network string `json:"network"`
				Inbound string `json:"inbound"`
				Type    string `json:"type"`
			} `json:"metadata"`
		} `json:"connections"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil {
		return nil, false
	}
	conns := make([]clashConn, 0, len(body.Connections))
	for _, c := range body.Connections {
		tag := c.Metadata.Inbound
		if tag == "" {
			if i := strings.Index(c.Metadata.Type, "/"); i >= 0 {
				tag = c.Metadata.Type[i+1:]
			}
		}
		conns = append(conns, clashConn{
			ID: c.ID, Network: c.Metadata.Network, InboundTag: tag,
			NodeID: nodeIDFromInboundTag(tag), Upload: c.Upload, Download: c.Download,
		})
	}
	return conns, true
}

func (p *Panel) connectionCounts() (map[string]connCounts, connCounts) {
	perNode := map[string]connCounts{}
	total := connCounts{}
	if conns, ok := p.fetchClashConnections(); ok {
		for _, c := range conns {
			cc := perNode[c.NodeID]
			if c.Network == "udp" {
				cc.udp++
				total.udp++
			} else {
				cc.tcp++
				total.tcp++
			}
			perNode[c.NodeID] = cc
		}
		return perNode, total
	}
	// fallback /proc/net
	portToNode := map[int]string{}
	for _, n := range p.store.Nodes {
		portToNode[n.Port] = n.ID
	}
	count := func(path string, udp bool) {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 4 {
				continue
			}
			local := fields[1]
			remote := fields[2]
			state := fields[3]
			parts := strings.Split(local, ":")
			portHex := parts[len(parts)-1]
			port, err := strconv.ParseInt(portHex, 16, 32)
			if err != nil {
				continue
			}
			id, ok := portToNode[int(port)]
			if !ok {
				continue
			}
			if udp {
				// skip unconnected listening socket (remote port 0)
				rp := strings.Split(remote, ":")
				if rp[len(rp)-1] == "0000" {
					continue
				}
			} else if state != "01" { // ESTABLISHED
				continue
			}
			cc := perNode[id]
			if udp {
				cc.udp++
				total.udp++
			} else {
				cc.tcp++
				total.tcp++
			}
			perNode[id] = cc
		}
	}
	count("/proc/net/tcp", false)
	count("/proc/net/tcp6", false)
	count("/proc/net/udp", true)
	count("/proc/net/udp6", true)
	return perNode, total
}

var _ = tls.VersionTLS12
var _ = url.URL{}
