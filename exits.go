package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type exitInput struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Server       string `json:"server"`
	ServerPort   int    `json:"serverPort"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	UUID         string `json:"uuid"`
	Method       string `json:"method"`
	SNI          string `json:"sni"`
	WSPath       string `json:"wsPath"`
	WSHost       string `json:"wsHost"`
	GRPCService  string `json:"grpcService"`
	Flow         string `json:"flow"`
	Security     string `json:"security"` // tls / reality / none
	PublicKey    string `json:"publicKey"`
	ShortID      string `json:"shortId"`
	Fingerprint  string `json:"fingerprint"`
	ALPN         string `json:"alpn"`
	Obfs         string `json:"obfs"`
	ObfsPassword string `json:"obfsPassword"`
	Insecure     *bool  `json:"insecure"`
	Link         string `json:"link"`
}

// applyToExit copies refill fields from input into the stored exit.
func (in exitInput) applyToExit(e *Exit) {
	e.Username, e.UUID, e.Method, e.SNI = in.Username, in.UUID, in.Method, in.SNI
	e.Password, e.WSPath, e.WSHost, e.GRPCService = in.Password, in.WSPath, in.WSHost, in.GRPCService
	e.Flow, e.Security, e.PublicKey, e.ShortID = in.Flow, in.Security, in.PublicKey, in.ShortID
	e.Fingerprint, e.ALPN, e.Obfs, e.ObfsPassword = in.Fingerprint, in.ALPN, in.Obfs, in.ObfsPassword
}

func buildOutbound(in exitInput) (map[string]interface{}, error) {
	if in.Server == "" || in.ServerPort < 1 || in.ServerPort > 65535 {
		return nil, fmt.Errorf("出口地址或端口不合法")
	}
	ob := map[string]interface{}{"server": in.Server, "server_port": in.ServerPort}
	sni := in.SNI
	if sni == "" {
		sni = in.Server
	}
	fp := in.Fingerprint
	if fp == "" {
		fp = "chrome"
	}
	insecure := true
	if in.Insecure != nil {
		insecure = *in.Insecure
	}
	tlsOb := func() map[string]interface{} {
		t := map[string]interface{}{"enabled": true, "server_name": sni, "insecure": insecure,
			"utls": map[string]interface{}{"enabled": true, "fingerprint": fp}}
		if in.Security == "reality" {
			t["reality"] = map[string]interface{}{"enabled": true, "public_key": in.PublicKey, "short_id": in.ShortID}
			t["insecure"] = false
		}
		if alpn := alpnList(in.ALPN); len(alpn) > 0 {
			t["alpn"] = alpn
		}
		return t
	}
	transport := func() {
		if in.GRPCService != "" {
			ob["transport"] = map[string]interface{}{"type": "grpc", "service_name": in.GRPCService}
		} else if in.WSPath != "" {
			tr := map[string]interface{}{"type": "ws", "path": in.WSPath}
			host := in.WSHost
			if host == "" {
				host = sni
			}
			tr["headers"] = map[string]interface{}{"Host": host}
			ob["transport"] = tr
		}
	}
	switch in.Type {
	case "socks5":
		ob["type"] = "socks"
		ob["version"] = "5"
		if in.Username != "" {
			ob["username"] = in.Username
			ob["password"] = in.Password
		}
	case "http", "https":
		// https = HTTP proxy over TLS
		ob["type"] = "http"
		if in.Username != "" {
			ob["username"] = in.Username
			ob["password"] = in.Password
		}
		if in.Type == "https" {
			ob["tls"] = map[string]interface{}{"enabled": true, "server_name": sni, "insecure": insecure}
		}
	case "shadowsocks":
		ob["type"] = "shadowsocks"
		ob["method"] = in.Method
		if ob["method"] == "" {
			ob["method"] = "2022-blake3-aes-128-gcm"
		}
		ob["password"] = in.Password
	case "vless":
		ob["type"] = "vless"
		ob["uuid"] = in.UUID
		if in.Flow != "" {
			ob["flow"] = in.Flow
		}
		if in.Security != "none" {
			ob["tls"] = tlsOb()
		}
		transport()
	case "trojan":
		ob["type"] = "trojan"
		ob["password"] = in.Password
		ob["tls"] = tlsOb()
		transport()
	case "hysteria2":
		ob["type"] = "hysteria2"
		ob["password"] = in.Password
		t := map[string]interface{}{"enabled": true, "server_name": sni, "insecure": insecure, "alpn": []string{"h3"}}
		if alpn := alpnList(in.ALPN); len(alpn) > 0 {
			t["alpn"] = alpn
		}
		ob["tls"] = t
		if in.Obfs == "salamander" {
			ob["obfs"] = map[string]interface{}{"type": "salamander", "password": in.ObfsPassword}
		}
	case "anytls":
		ob["type"] = "anytls"
		ob["password"] = in.Password
		ob["tls"] = tlsOb()
	default:
		return nil, fmt.Errorf("不支持的出口类型: %s", in.Type)
	}
	return ob, nil
}

func parseExitLink(link string) (*Exit, error) {
	link = strings.TrimSpace(link)
	u, err := url.Parse(link)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("链接无法识别")
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	q := u.Query()
	name, _ := url.PathUnescape(u.Fragment)
	e := &Exit{Name: name, Server: host, ServerPort: port}
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	if sni == "" {
		sni = host
	}
	e.SNI = sni
	e.Security = q.Get("security")
	e.Flow = q.Get("flow")
	e.PublicKey = q.Get("pbk")
	e.ShortID = q.Get("sid")
	e.Fingerprint = q.Get("fp")
	e.ALPN = q.Get("alpn")
	insecure := q.Get("insecure") == "1" || q.Get("allowInsecure") == "1"
	tlsOb := func() map[string]interface{} {
		t := map[string]interface{}{"enabled": true, "server_name": sni, "insecure": insecure,
			"utls": map[string]interface{}{"enabled": true, "fingerprint": "chrome"}}
		if q.Get("security") == "reality" {
			t["reality"] = map[string]interface{}{"enabled": true, "public_key": q.Get("pbk"), "short_id": q.Get("sid")}
			t["insecure"] = false
		}
		return t
	}
	transport := func(ob map[string]interface{}) {
		switch q.Get("type") {
		case "ws":
			path := q.Get("path")
			if path == "" {
				path = "/"
			}
			if i := strings.Index(path, "?ed="); i >= 0 {
				path = path[:i]
			}
			e.WSPath = path
			e.WSHost = q.Get("host")
			tr := map[string]interface{}{"type": "ws", "path": path}
			if h := q.Get("host"); h != "" {
				tr["headers"] = map[string]interface{}{"Host": h}
			}
			ob["transport"] = tr
		case "grpc":
			e.GRPCService = q.Get("serviceName")
			ob["transport"] = map[string]interface{}{"type": "grpc", "service_name": q.Get("serviceName")}
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks":
		e.Type = "socks5"
		if u.User != nil {
			e.Username = u.User.Username()
			e.Password, _ = u.User.Password()
		}
		e.Outbound, err = buildOutbound(exitInput{Type: "socks5", Server: host, ServerPort: port, Username: e.Username, Password: e.Password})
	case "http", "https":
		e.Type = strings.ToLower(u.Scheme) // http / https (TLS)
		in := exitInput{Type: e.Type, Server: host, ServerPort: port, SNI: sni, Insecure: &insecure}
		if u.User != nil {
			in.Username = u.User.Username()
			in.Password, _ = u.User.Password()
			e.Username = in.Username
			e.Password = in.Password
		}
		e.Outbound, err = buildOutbound(in)
	case "ss":
		e.Type = "shadowsocks"
		userinfo := u.User.String()
		if dec, derr := base64.RawURLEncoding.DecodeString(userinfo); derr == nil {
			userinfo = string(dec)
		} else if dec, derr := base64.StdEncoding.DecodeString(userinfo); derr == nil {
			userinfo = string(dec)
		}
		parts := strings.SplitN(userinfo, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("ss 链接无法识别")
		}
		e.Method = parts[0]
		e.Password = parts[1]
		e.Outbound, err = buildOutbound(exitInput{Type: "shadowsocks", Server: host, ServerPort: port, Method: parts[0], Password: parts[1]})
		if err == nil {
			if plugin := q.Get("plugin"); strings.Contains(plugin, "shadow-tls") {
				// shadowtls outbound detour handled by extra outbound not supported here; reject clearly
				return nil, fmt.Errorf("带 ShadowTLS 的 ss 出口请手动添加")
			}
		}
	case "vless":
		e.Type = "vless"
		e.UUID = u.User.Username()
		if e.Security == "" {
			e.Security = "none"
		}
		ob := map[string]interface{}{"type": "vless", "server": host, "server_port": port, "uuid": e.UUID}
		if flow := q.Get("flow"); flow != "" {
			ob["flow"] = flow
		}
		if q.Get("security") == "tls" || q.Get("security") == "reality" {
			ob["tls"] = tlsOb()
		}
		transport(ob)
		e.Outbound = ob
	case "trojan":
		e.Type = "trojan"
		pw, _ := url.PathUnescape(u.User.Username())
		e.Password = pw
		if e.Security == "" {
			e.Security = "tls"
		}
		ob := map[string]interface{}{"type": "trojan", "server": host, "server_port": port, "password": pw, "tls": tlsOb()}
		transport(ob)
		e.Outbound = ob
	case "hysteria2", "hy2":
		e.Type = "hysteria2"
		pw, _ := url.PathUnescape(u.User.Username())
		e.Password = pw
		ob := map[string]interface{}{"type": "hysteria2", "server": host, "server_port": port, "password": pw,
			"tls": map[string]interface{}{"enabled": true, "server_name": sni, "insecure": insecure, "alpn": []string{"h3"}}}
		if q.Get("obfs") == "salamander" {
			e.Obfs = "salamander"
			e.ObfsPassword = q.Get("obfs-password")
			ob["obfs"] = map[string]interface{}{"type": "salamander", "password": q.Get("obfs-password")}
		}
		e.Outbound = ob
	case "anytls":
		e.Type = "anytls"
		pw, _ := url.PathUnescape(u.User.Username())
		e.Password = pw
		if e.Security == "" {
			e.Security = "tls"
		}
		ob := map[string]interface{}{"type": "anytls", "server": host, "server_port": port, "password": pw, "tls": tlsOb()}
		e.Outbound = ob
	default:
		return nil, fmt.Errorf("不支持的链接类型: %s", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	if e.Name == "" {
		e.Name = e.Type + "-" + host
	}
	return e, nil
}

// testExit runs a temporary sing-box client with socks inbound -> exit outbound,
// then fetches exit IP through it.
func (p *Panel) testExit(e *Exit) (string, int64, error) {
	// free port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", 0, err
	}
	socksPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	var outbound map[string]interface{}
	if e.ID == "direct" {
		outbound = map[string]interface{}{"type": "direct", "tag": "out"}
	} else if e.ID == "block" {
		outbound = map[string]interface{}{"type": "block", "tag": "out"}
	} else {
		outbound = map[string]interface{}{}
		for k, v := range e.Outbound {
			outbound[k] = v
		}
		outbound["tag"] = "out"
	}
	cfg := map[string]interface{}{
		"log":       map[string]interface{}{"level": "error"},
		"inbounds":  []map[string]interface{}{{"type": "socks", "tag": "in", "listen": "127.0.0.1", "listen_port": socksPort}},
		"outbounds": []map[string]interface{}{outbound},
		"route":     map[string]interface{}{"final": "out"},
	}
	data, _ := json.Marshal(cfg)
	tmpCfg := filepath.Join(p.dataDir, "exit-test-"+randHex(4)+".json")
	if err := os.WriteFile(tmpCfg, data, 0600); err != nil {
		return "", 0, err
	}
	defer os.Remove(tmpCfg)
	cmd := exec.Command(p.coreBin, "run", "-c", tmpCfg)
	if err := cmd.Start(); err != nil {
		return "", 0, err
	}
	defer cmd.Process.Kill()
	// wait socks up
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 300*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			return "", 0, fmt.Errorf("测试核心启动超时")
		}
		time.Sleep(100 * time.Millisecond)
	}
	start := time.Now()
	testHost, testPort := "api.ipify.org", 80
	if v := os.Getenv("ZULPO_EXIT_TEST_ADDR"); v != "" {
		if h, p, err := net.SplitHostPort(v); err == nil {
			testHost = h
			testPort, _ = strconv.Atoi(p)
		}
	}
	ip, err := httpGetViaSocks(socksPort, testHost, testPort, "/")
	latency := time.Since(start).Milliseconds()
	if err != nil {
		if e.ID == "block" {
			// real attempt through a block outbound was refused, as expected
			return "", latency, fmt.Errorf("阻断出口已阻断外网（测试连接被拒绝）")
		}
		// try second service
		ip, err = httpGetViaSocks(socksPort, "ifconfig.me", 80, "/ip")
		latency = time.Since(start).Milliseconds()
		if err != nil {
			return "", latency, fmt.Errorf("出口不通: %v", err)
		}
	}
	if e.ID == "block" {
		return "", latency, fmt.Errorf("阻断出口异常：测试连接竟然通了（出口 IP %s）", strings.TrimSpace(ip))
	}
	return strings.TrimSpace(ip), latency, nil
}

func httpGetViaSocks(socksPort int, host string, port int, path string) (string, error) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 5*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	// socks5 handshake no auth
	conn.Write([]byte{0x05, 0x01, 0x00})
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return "", err
	}
	// connect domain
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}
	req = append(req, []byte(host)...)
	req = append(req, byte(port>>8), byte(port))
	conn.Write(req)
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return "", err
	}
	if head[1] != 0x00 {
		return "", fmt.Errorf("socks 连接失败 code=%d", head[1])
	}
	switch head[3] {
	case 0x01:
		io.ReadFull(conn, make([]byte, 6))
	case 0x03:
		lb := make([]byte, 1)
		io.ReadFull(conn, lb)
		io.ReadFull(conn, make([]byte, int(lb[0])+2))
	case 0x04:
		io.ReadFull(conn, make([]byte, 18))
	}
	fmt.Fprintf(conn, "GET %s HTTP/1.0\r\nHost: %s\r\nUser-Agent: zu-ui\r\n\r\n", path, host)
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	if !strings.Contains(status, "200") {
		return "", fmt.Errorf("HTTP %s", strings.TrimSpace(status))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" || line == "\n" {
			break
		}
	}
	body, err := io.ReadAll(io.LimitReader(br, 256))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(string(body))
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("返回内容异常")
	}
	return ip, nil
}
