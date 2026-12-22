package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const panelVersion = "1.0.6"

//go:embed web/index.html
var indexHTML []byte

func main() {
	dataDir := flag.String("data", "/etc/zu-ui", "data directory")
	initPort := flag.Int("port", 8843, "initial panel port")
	initUser := flag.String("username", "zulpo", "initial username")
	initPass := flag.String("password", "zulpo", "initial password")
	initPath := flag.String("path", "/zulpo", "initial panel path")
	coreBin := flag.String("core", "", "sing-box binary path")
	setPort := flag.Int("set-port", 0, "set panel port and exit")
	setUser := flag.String("set-username", "", "set username and exit")
	setPass := flag.String("set-password", "", "set password and exit")
	setPath := flag.String("set-path", "", "set panel path and exit")
	showVer := flag.Bool("version", false, "print version")
	flag.Parse()
	if *showVer {
		fmt.Println("zu-ui", panelVersion)
		return
	}
	os.MkdirAll(*dataDir, 0755)
	store, isNew, err := loadStore(*dataDir, *initPort, *initUser, *initPass, normalizePath(*initPath))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	p := &Panel{
		dataDir: *dataDir, store: store,
		sessions: map[string]time.Time{}, startTime: time.Now(),
		core: &coreProc{},
	}
	p.coreBin = resolveCoreBin(*coreBin, *dataDir)
	if isNew {
		p.mu.Lock()
		p.saveLocked()
		p.mu.Unlock()
	}
	// CLI set operations (used by zu menu script)
	if *setPort != 0 || *setUser != "" || *setPass != "" || *setPath != "" {
		p.mu.Lock()
		if *setPort != 0 {
			if *setPort < 1 || *setPort > 65535 {
				fmt.Fprintln(os.Stderr, "端口不合法")
				os.Exit(1)
			}
			p.store.PanelPort = *setPort
		}
		if *setUser != "" {
			p.store.Username = *setUser
		}
		if *setPass != "" {
			p.store.PassSalt = randHex(16)
			p.store.PassHash = hashPassword(*setPass, p.store.PassSalt)
		}
		if *setPath != "" {
			p.store.PanelPath = normalizePath(*setPath)
		}
		err := p.saveLocked()
		p.mu.Unlock()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("已更新: 端口 %d 账号 %s 路径 %s\n", p.store.PanelPort, p.store.Username, p.store.PanelPath)
		return
	}

	p.ensureCert()
	p.mu.Lock()
	if err := p.writeConfigAndCheck(p.coreBin); err != nil {
		p.log("初始配置生成失败: " + err.Error())
	} else if err := p.startCore(); err != nil {
		p.log("核心启动失败: " + err.Error())
	}
	p.mu.Unlock()
	go p.coreAutoUpdateLoop()
	go p.samplerLoop()
	go p.scheduledRestartLoop()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		p.stopCore()
		os.Exit(0)
	}()
	p.log(fmt.Sprintf("面板启动 端口 %d 路径 %s 核心 %s", p.store.PanelPort, p.store.PanelPath, p.coreVersion()))
	p.serve()
}

func resolveCoreBin(flagVal, dataDir string) string {
	if flagVal != "" {
		return flagVal
	}
	if v := os.Getenv("ZULPO_CORE_BIN"); v != "" {
		return v
	}
	for _, cand := range []string{"/usr/local/bin/sing-box", filepath.Join(dataDir, "sing-box")} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "/usr/local/bin/sing-box"
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/zulpo"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		p = "/zulpo"
	}
	return p
}

var (
	serverMu sync.Mutex
	server   *http.Server
)

func (p *Panel) serve() {
	for {
		p.mu.Lock()
		port := p.store.PanelPort
		p.mu.Unlock()
		mux := http.NewServeMux()
		mux.HandleFunc("/", p.handle)
		srv := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: mux}
		serverMu.Lock()
		server = srv
		serverMu.Unlock()
		err := srv.ListenAndServe()
		if err == http.ErrServerClosed {
			// port changed, restart listener
			time.Sleep(200 * time.Millisecond)
			continue
		}
		fmt.Fprintln(os.Stderr, "面板监听失败:", err)
		time.Sleep(2 * time.Second)
	}
}

func (p *Panel) restartListener() {
	go func() {
		time.Sleep(300 * time.Millisecond)
		serverMu.Lock()
		s := server
		serverMu.Unlock()
		if s != nil {
			s.Close()
		}
	}()
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func (p *Panel) authed(r *http.Request) bool {
	c, err := r.Cookie("zulpo_session")
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.sessions[c.Value]
	return ok && time.Now().Before(exp)
}

func (p *Panel) handle(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	base := p.store.PanelPath
	p.mu.Unlock()
	path := r.URL.Path
	if path == base {
		http.Redirect(w, r, base+"/", http.StatusFound)
		return
	}
	if !strings.HasPrefix(path, base+"/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(path, base+"/")
	if rest == "" || rest == "index.html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
		return
	}
	if !strings.HasPrefix(rest, "api/") {
		http.NotFound(w, r)
		return
	}
	api := strings.TrimPrefix(rest, "api/")
	if api == "login" && r.Method == "POST" {
		p.handleLogin(w, r)
		return
	}
	if !p.authed(r) {
		writeErr(w, 401, "未登录")
		return
	}
	switch {
	case api == "logout" && r.Method == "POST":
		if c, err := r.Cookie("zulpo_session"); err == nil {
			p.mu.Lock()
			delete(p.sessions, c.Value)
			p.mu.Unlock()
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case api == "status" && r.Method == "GET":
		p.handleStatus(w, r)
	case api == "nodes" && r.Method == "GET":
		p.handleListNodes(w, r)
	case api == "nodes" && r.Method == "POST":
		p.handleCreateNode(w, r)
	case api == "nodes/batch" && r.Method == "POST":
		p.handleBatchNodes(w, r)
	case strings.HasPrefix(api, "nodes/"):
		p.handleNodeByID(w, r, strings.TrimPrefix(api, "nodes/"))
	case api == "exits" && r.Method == "GET":
		p.handleListExits(w, r)
	case api == "exits" && r.Method == "POST":
		p.handleCreateExit(w, r)
	case api == "exits/parse" && r.Method == "POST":
		p.handleParseExit(w, r)
	case strings.HasPrefix(api, "exits/"):
		p.handleExitByID(w, r, strings.TrimPrefix(api, "exits/"))
	case api == "settings" && r.Method == "GET":
		p.handleGetSettings(w, r)
	case api == "settings" && (r.Method == "PUT" || r.Method == "POST"):
		p.handleSettings(w, r)
	case api == "settings/panel" && (r.Method == "PUT" || r.Method == "POST"):
		p.handlePanelSettings(w, r)
	case api == "settings/random-port" && r.Method == "POST":
		p.handleRandomPort(w, r)
	case api == "core/stop" && r.Method == "POST":
		p.handleCoreStop(w, r)
	case api == "core/start" && r.Method == "POST":
		p.handleCoreStart(w, r)
	case api == "core/check-config" && r.Method == "POST":
		p.handleCoreCheckConfig(w, r)
	case api == "system/time-diagnose" && r.Method == "POST":
		p.handleTimeDiagnose(w, r)
	case api == "backup" && r.Method == "GET":
		p.handleBackup(w, r)
	case api == "backup/restore" && r.Method == "POST":
		p.handleBackupRestore(w, r)
	case api == "core/restart" && r.Method == "POST":
		p.mu.Lock()
		p.coreManuallyStopped = false
		err := p.applyConfig()
		p.mu.Unlock()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		p.log("核心已重启")
		writeJSON(w, 200, map[string]bool{"ok": true})
	case api == "core/check" && r.Method == "POST":
		current, latest, has, err := p.checkCoreUpdate()
		if err != nil {
			writeJSON(w, 200, map[string]interface{}{"current": current, "latest": "", "hasUpdate": false, "message": "检测失败: " + err.Error()})
			return
		}
		msg := "已是最新稳定版"
		if has {
			msg = "有新版 " + latest
		}
		writeJSON(w, 200, map[string]interface{}{"current": current, "latest": latest, "hasUpdate": has, "message": msg})
	case api == "core/update" && r.Method == "POST":
		msg, err := p.updateCore()
		if err != nil {
			writeJSON(w, 200, map[string]interface{}{"ok": false, "message": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "message": msg})
	case api == "logs" && r.Method == "GET":
		writeJSON(w, 200, map[string]interface{}{"lines": p.readLogs()})
	default:
		writeErr(w, 404, "接口不存在")
	}
}

func (p *Panel) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if decodeJSON(r, &in) != nil {
		writeErr(w, 400, "请求不合法")
		return
	}
	p.mu.Lock()
	ok := in.Username == p.store.Username &&
		hashPassword(in.Password, p.store.PassSalt) == p.store.PassHash
	var token string
	if ok {
		token = randHex(32)
		p.sessions[token] = time.Now().Add(7 * 24 * time.Hour)
	}
	p.mu.Unlock()
	if !ok {
		time.Sleep(500 * time.Millisecond)
		writeErr(w, 401, "账号或密码错误")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "zulpo_session", Value: token, Path: "/", HttpOnly: true,
		MaxAge: 7 * 24 * 3600, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

type cpuSample struct {
	total, idle uint64
	at          time.Time
	pct         float64
}

func readCPU() (uint64, uint64) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "cpu ") {
			f := strings.Fields(line)[1:]
			var total, idle uint64
			for i, v := range f {
				n, _ := strconv.ParseUint(v, 10, 64)
				total += n
				if i == 3 || i == 4 {
					idle += n
				}
			}
			return total, idle
		}
	}
	return 0, 0
}

func (p *Panel) handleStatus(w http.ResponseWriter, r *http.Request) {
	total, idle := readCPU()
	p.mu.Lock()
	cpuPct := p.cpuPrev.pct
	if p.cpuPrev.total > 0 && total > p.cpuPrev.total {
		dt := float64(total - p.cpuPrev.total)
		di := float64(idle - p.cpuPrev.idle)
		cpuPct = (1 - di/dt) * 100
	}
	p.cpuPrev = cpuSample{total: total, idle: idle, at: time.Now(), pct: cpuPct}
	latest := p.latestCore
	hasUpdate := p.coreHasUpdate
	ipv6 := p.store.IPv6Enabled
	defaultPw := hashPassword("zulpo", p.store.PassSalt) == p.store.PassHash && p.store.Username == "zulpo"
	nodeCount := len(p.store.Nodes)
	enabledNodeCount := 0
	for _, n := range p.store.Nodes {
		if n.Enabled {
			enabledNodeCount++
		}
	}
	exitCount := len(p.store.Exits) + 2 // incl. builtin direct/block
	lastCoreCheck := p.store.LastCoreCheck
	updateLog := p.store.UpdateLog
	if updateLog == nil {
		updateLog = []UpdateLogEntry{}
	}
	schedEnabled := p.store.ScheduledRestartEnabled
	schedHours := p.store.scheduledRestartHours()
	var schedNext int64
	if schedEnabled && !p.schedNextRestart.IsZero() {
		schedNext = p.schedNextRestart.Unix()
	}
	dnsStrategy := p.store.dnsStrategy()
	dnsCache := p.store.dnsCacheEnabled()
	p.mu.Unlock()

	var memTotal, memAvail uint64
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "MemTotal:" {
				memTotal, _ = strconv.ParseUint(f[1], 10, 64)
				memTotal *= 1024
			}
			if len(f) >= 2 && f[0] == "MemAvailable:" {
				memAvail, _ = strconv.ParseUint(f[1], 10, 64)
				memAvail *= 1024
			}
		}
	}
	var diskTotal, diskUsed uint64
	var stat syscall.Statfs_t
	if syscall.Statfs("/", &stat) == nil {
		diskTotal = stat.Blocks * uint64(stat.Bsize)
		diskUsed = diskTotal - stat.Bavail*uint64(stat.Bsize)
	}
	var netRx, netTx uint64
	if data, err := os.ReadFile("/proc/net/dev"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.Contains(line, ":") {
				continue
			}
			parts := strings.SplitN(line, ":", 2)
			iface := strings.TrimSpace(parts[0])
			if iface == "lo" {
				continue
			}
			f := strings.Fields(parts[1])
			if len(f) >= 9 {
				rx, _ := strconv.ParseUint(f[0], 10, 64)
				tx, _ := strconv.ParseUint(f[8], 10, 64)
				netRx += rx
				netTx += tx
			}
		}
	}
	_, totalConns := p.connectionCounts()
	ip4, ip6 := p.publicIPs()
	rxRate, txRate, rateHistory := p.rateSnapshot()
	_, trafficUp, trafficDown, trafficAvailable := p.trafficSnapshot()
	writeJSON(w, 200, map[string]interface{}{
		"panelVersion": panelVersion, "coreVersion": p.coreVersion(),
		"latestCoreVersion": latest, "coreHasUpdate": hasUpdate,
		"coreRunning": p.coreRunning(),
		"uptimeSec":   int64(time.Since(p.startTime).Seconds()),
		"cpuPct":      cpuPct,
		"memUsed":     memTotal - memAvail, "memTotal": memTotal,
		"diskUsed": diskUsed, "diskTotal": diskTotal,
		"netRx": netRx, "netTx": netTx,
		"tcpConns": totalConns.tcp, "udpConns": totalConns.udp,
		"ipv6Enabled": ipv6, "defaultPassword": defaultPw,
		"serverIP4": ip4, "serverIP6": ip6,
		// 1.0.2 additions
		"cpuCores": runtime.NumCPU(), "loadAvg": loadAvg1(),
		"osInfo": osPrettyName(), "sysUptimeSec": sysUptimeSec(),
		"nodeCount": nodeCount, "enabledNodeCount": enabledNodeCount,
		"exitCount": exitCount,
		"rxRate":    rxRate, "txRate": txRate, "rateHistory": rateHistory,
		"lastCoreCheck": lastCoreCheck, "updateLog": updateLog,
		"scheduledRestart": map[string]interface{}{
			"enabled": schedEnabled, "hours": schedHours, "nextRestartAt": schedNext,
		},
		"dnsStrategy": dnsStrategy, "dnsCache": dnsCache,
		"trafficUp": trafficUp, "trafficDown": trafficDown,
		"trafficAvailable": trafficAvailable,
	})
}

// ---- nodes ----

func (p *Panel) nodeView(n *Node, counts map[string]connCounts) map[string]interface{} {
	exitName := "直连"
	if e := p.store.exitByID(n.ExitID); e != nil {
		exitName = e.Name
	}
	cc := counts[n.ID]
	if !n.Enabled {
		cc = connCounts{}
	}
	perTraffic, _, _, trafficAvailable := p.trafficSnapshot()
	tot := perTraffic[n.ID]
	return map[string]interface{}{
		"id": n.ID, "name": n.Name, "protocol": n.Protocol, "port": n.Port,
		"enabled": n.Enabled, "exitId": n.ExitID, "exitName": exitName,
		"link": p.nodeLink(n), "tcp": cc.tcp, "udp": cc.udp,
		"sni": n.SNI, "shadowtls": n.ShadowTLS, "obfs": n.Obfs,
		// full refill fields for edit dialog
		"uuid": n.UUID, "password": n.Password, "username": n.Username,
		"wsPath": n.WSPath, "wsHost": n.WSHost, "grpcService": n.GRPCService,
		"privateKey": n.PrivateKey, "publicKey": n.PublicKey, "shortId": n.ShortID,
		"method": n.Method, "shadowtlsPassword": n.ShadowTLSPass,
		"shadowtlsVersion": n.ShadowTLSVersion, "obfsPassword": n.ObfsPassword,
		"alpn": n.ALPN, "realityDest": n.RealityDest, "flow": n.Flow,
		"fingerprint": n.Fingerprint, "spiderX": n.SpiderX,
		"anytlsPadding": n.AnyTLSPadding,
		"hy2UpMbps":     n.Hy2UpMbps, "hy2DownMbps": n.Hy2DownMbps,
		"hy2HopPorts":      n.Hy2HopPorts,
		"trafficUp":        tot.up,
		"trafficDown":      tot.down,
		"trafficAvailable": trafficAvailable,
	}
}

func (p *Panel) handleListNodes(w http.ResponseWriter, r *http.Request) {
	counts, _ := p.connectionCounts()
	p.mu.Lock()
	defer p.mu.Unlock()
	nodes := []map[string]interface{}{}
	for _, n := range p.store.Nodes {
		nodes = append(nodes, p.nodeView(n, counts))
	}
	writeJSON(w, 200, map[string]interface{}{"nodes": nodes})
}

func (p *Panel) pickPortLocked() (int, error) {
	pool, err := parsePortPool(p.store.PortPool)
	if err != nil {
		return 0, err
	}
	used := p.store.usedPorts()
	var free []int
	for _, port := range pool {
		if !used[port] && portFreeOS(port) {
			free = append(free, port)
		}
	}
	if len(free) == 0 {
		return 0, fmt.Errorf("端口池已用完")
	}
	return free[rand.Intn(len(free))], nil
}

func portFreeOS(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	ln.Close()
	pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	pc.Close()
	return true
}

// flexString accepts a JSON string or array of strings (joined by newline),
// used for anytlsPadding which the frontend may send either way.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		*f = flexString(s)
		return nil
	}
	var arr []string
	if err := json.Unmarshal(data, &arr); err != nil {
		return err
	}
	*f = flexString(strings.Join(arr, "\n"))
	return nil
}

type nodeInput struct {
	Name             string     `json:"name"`
	Protocol         string     `json:"protocol"`
	Port             int        `json:"port"`
	ExitID           string     `json:"exitId"`
	SNI              string     `json:"sni"`
	ShadowTLS        bool       `json:"shadowtls"`
	Obfs             bool       `json:"obfs"`
	Enabled          *bool      `json:"enabled"`
	UUID             string     `json:"uuid"`
	Password         string     `json:"password"`
	Username         string     `json:"username"`
	WSPath           string     `json:"wsPath"`
	WSHost           string     `json:"wsHost"`
	GRPCService      string     `json:"grpcService"`
	PrivateKey       string     `json:"privateKey"`
	PublicKey        string     `json:"publicKey"`
	ShortID          string     `json:"shortId"`
	Method           string     `json:"method"`
	ShadowTLSPass    string     `json:"shadowtlsPassword"`
	ShadowTLSVersion int        `json:"shadowtlsVersion"`
	ObfsPassword     string     `json:"obfsPassword"`
	ALPN             string     `json:"alpn"`
	RealityDest      string     `json:"realityDest"`
	Flow             string     `json:"flow"`
	Fingerprint      string     `json:"fingerprint"`
	SpiderX          string     `json:"spiderX"`
	AnyTLSPadding    flexString `json:"anytlsPadding"`
	Hy2UpMbps        int        `json:"hy2UpMbps"`
	Hy2DownMbps      int        `json:"hy2DownMbps"`
	Hy2HopPorts      string     `json:"hy2HopPorts"`
}

// applyToNode copies full fields from input into node (create path).
func (in nodeInput) applyToNode(n *Node) {
	n.UUID, n.Password, n.Username = in.UUID, in.Password, in.Username
	n.WSPath, n.WSHost, n.GRPCService = in.WSPath, in.WSHost, in.GRPCService
	n.PrivateKey, n.PublicKey, n.ShortID = in.PrivateKey, in.PublicKey, in.ShortID
	n.Method, n.ShadowTLSPass, n.ShadowTLSVersion = in.Method, in.ShadowTLSPass, in.ShadowTLSVersion
	n.ObfsPassword = in.ObfsPassword
	n.ALPN, n.RealityDest, n.Flow = in.ALPN, in.RealityDest, in.Flow
	n.Fingerprint, n.SpiderX = in.Fingerprint, in.SpiderX
	n.AnyTLSPadding = string(in.AnyTLSPadding)
	n.Hy2UpMbps, n.Hy2DownMbps, n.Hy2HopPorts = in.Hy2UpMbps, in.Hy2DownMbps, in.Hy2HopPorts
}

func (p *Panel) createNodeLocked(in nodeInput) (*Node, error) {
	if !protocols[in.Protocol] {
		return nil, fmt.Errorf("不支持的协议")
	}
	port := in.Port
	used := p.store.usedPorts()
	if port == 0 {
		var err error
		port, err = p.pickPortLocked()
		if err != nil {
			return nil, err
		}
	} else {
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("端口不合法")
		}
		if used[port] {
			return nil, fmt.Errorf("端口 %d 已被占用", port)
		}
	}
	if in.ExitID != "" && p.store.exitByID(in.ExitID) == nil {
		return nil, fmt.Errorf("出口不存在")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = in.Protocol + "-" + strconv.Itoa(port)
	}
	n := &Node{
		ID: randHex(6), Name: name, Protocol: in.Protocol, Port: port,
		Enabled: true, ExitID: in.ExitID, SNI: in.SNI,
		ShadowTLS: in.ShadowTLS && in.Protocol == "shadowsocks",
		Obfs:      in.Obfs && in.Protocol == "hysteria2",
		CreatedAt: time.Now().Unix(),
	}
	if n.ExitID == "" {
		n.ExitID = "direct"
	}
	in.applyToNode(n)
	if err := validateNodeFields(n); err != nil {
		return nil, err
	}
	for _, hp := range hopPorts(n) {
		if used[hp] {
			return nil, fmt.Errorf("跳跃端口 %d 已被占用", hp)
		}
	}
	fillNodeSecrets(n)
	p.store.Nodes = append(p.store.Nodes, n)
	return n, nil
}

func (p *Panel) handleCreateNode(w http.ResponseWriter, r *http.Request) {
	var in nodeInput
	if decodeJSON(r, &in) != nil {
		writeErr(w, 400, "请求不合法")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := p.createNodeLocked(in)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := p.applyConfig(); err != nil {
		// rollback node
		p.store.Nodes = p.store.Nodes[:len(p.store.Nodes)-1]
		p.applyConfig()
		writeErr(w, 500, err.Error())
		return
	}
	p.saveLocked()
	p.log(fmt.Sprintf("创建节点 %s %s:%d", n.Name, n.Protocol, n.Port))
	writeJSON(w, 200, map[string]interface{}{"node": p.nodeView(n, nil)})
}

func (p *Panel) handleBatchNodes(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Protocol   string `json:"protocol"`
		Count      int    `json:"count"`
		NamePrefix string `json:"namePrefix"`
		ExitID     string `json:"exitId"`
		SNI        string `json:"sni"`
		ShadowTLS  bool   `json:"shadowtls"`
		Obfs       bool   `json:"obfs"`
		PortMode   string `json:"portMode"` // random (default) / manual
		StartPort  int    `json:"startPort"`
		// full-field pass-through applied to every created node
		WSHost           string     `json:"wsHost"`
		ALPN             string     `json:"alpn"`
		RealityDest      string     `json:"realityDest"`
		Flow             string     `json:"flow"`
		Fingerprint      string     `json:"fingerprint"`
		SpiderX          string     `json:"spiderX"`
		AnyTLSPadding    flexString `json:"anytlsPadding"`
		Hy2UpMbps        int        `json:"hy2UpMbps"`
		Hy2DownMbps      int        `json:"hy2DownMbps"`
		ShadowTLSVersion int        `json:"shadowtlsVersion"`
		Method           string     `json:"method"`
	}
	if decodeJSON(r, &in) != nil || in.Count < 1 || in.Count > 50 {
		writeErr(w, 400, "数量需在 1-50")
		return
	}
	if in.PortMode != "" && in.PortMode != "random" && in.PortMode != "manual" {
		writeErr(w, 400, "portMode 只支持 random/manual")
		return
	}
	if in.PortMode == "manual" && (in.StartPort < 1 || in.StartPort > 65535) {
		writeErr(w, 400, "手动端口模式需提供合法 startPort")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var created []*Node
	nextPort := in.StartPort
	for i := 0; i < in.Count; i++ {
		name := in.NamePrefix
		if name != "" {
			name = fmt.Sprintf("%s-%d", name, i+1)
		}
		port := 0
		if in.PortMode == "manual" {
			// sequential from startPort, skipping used / OS-occupied ports
			used := p.store.usedPorts()
			for nextPort <= 65535 && (used[nextPort] || !portFreeOS(nextPort)) {
				nextPort++
			}
			if nextPort > 65535 {
				p.store.Nodes = p.store.Nodes[:len(p.store.Nodes)-len(created)]
				writeErr(w, 400, "起始端口之后没有足够空闲端口")
				return
			}
			port = nextPort
			nextPort++
		}
		n, err := p.createNodeLocked(nodeInput{
			Name: name, Protocol: in.Protocol, Port: port, ExitID: in.ExitID,
			SNI: in.SNI, ShadowTLS: in.ShadowTLS, Obfs: in.Obfs,
			WSHost: in.WSHost, ALPN: in.ALPN, RealityDest: in.RealityDest,
			Flow: in.Flow, Fingerprint: in.Fingerprint, SpiderX: in.SpiderX,
			AnyTLSPadding: in.AnyTLSPadding, Hy2UpMbps: in.Hy2UpMbps,
			Hy2DownMbps: in.Hy2DownMbps, ShadowTLSVersion: in.ShadowTLSVersion,
			Method: in.Method,
		})
		if err != nil {
			// rollback created
			p.store.Nodes = p.store.Nodes[:len(p.store.Nodes)-len(created)]
			writeErr(w, 400, err.Error())
			return
		}
		created = append(created, n)
	}
	if err := p.applyConfig(); err != nil {
		p.store.Nodes = p.store.Nodes[:len(p.store.Nodes)-len(created)]
		p.applyConfig()
		writeErr(w, 500, err.Error())
		return
	}
	p.saveLocked()
	views := []map[string]interface{}{}
	for _, n := range created {
		views = append(views, p.nodeView(n, nil))
	}
	p.log(fmt.Sprintf("批量创建 %d 个 %s 节点", len(created), in.Protocol))
	writeJSON(w, 200, map[string]interface{}{"nodes": views})
}

func (p *Panel) handleNodeByID(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	id := parts[0]
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.store.nodeByID(id)
	if n == nil {
		writeErr(w, 404, "节点不存在")
		return
	}
	if len(parts) == 2 && parts[1] == "toggle" && r.Method == "POST" {
		n.Enabled = !n.Enabled
		if err := p.applyConfig(); err != nil {
			n.Enabled = !n.Enabled
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
		p.saveLocked()
		writeJSON(w, 200, map[string]interface{}{"node": p.nodeView(n, nil)})
		return
	}
	switch r.Method {
	case "PUT":
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		var in nodeInput
		var present map[string]json.RawMessage
		if json.Unmarshal(body, &in) != nil || json.Unmarshal(body, &present) != nil {
			writeErr(w, 400, "请求不合法")
			return
		}
		old := *n
		if strings.TrimSpace(in.Name) != "" {
			n.Name = strings.TrimSpace(in.Name)
		}
		if in.Port != 0 && in.Port != n.Port {
			if in.Port < 1 || in.Port > 65535 {
				writeErr(w, 400, "端口不合法")
				return
			}
			used := p.store.usedPorts()
			delete(used, n.Port)
			if used[in.Port] {
				writeErr(w, 400, fmt.Sprintf("端口 %d 已被占用", in.Port))
				return
			}
			n.Port = in.Port
		}
		if in.ExitID != "" {
			if p.store.exitByID(in.ExitID) == nil {
				*n = old
				writeErr(w, 400, "出口不存在")
				return
			}
			n.ExitID = in.ExitID
		}
		if in.SNI != "" {
			n.SNI = in.SNI
		}
		if in.Enabled != nil {
			n.Enabled = *in.Enabled
		}
		// full fields: apply keys present in the request (empty = clear,
		// required secrets are refilled by fillNodeSecrets below)
		has := func(k string) bool { _, ok := present[k]; return ok }
		if has("uuid") {
			n.UUID = in.UUID
		}
		if has("password") {
			n.Password = in.Password
		}
		if has("username") {
			n.Username = in.Username
		}
		if has("wsPath") {
			n.WSPath = in.WSPath
		}
		if has("wsHost") {
			n.WSHost = in.WSHost
		}
		if has("grpcService") {
			n.GRPCService = in.GRPCService
		}
		if has("privateKey") {
			n.PrivateKey = in.PrivateKey
			if !has("publicKey") {
				n.PublicKey = "" // re-derive from new private key
			}
		}
		if has("publicKey") {
			n.PublicKey = in.PublicKey
		}
		if has("shortId") {
			n.ShortID = in.ShortID
		}
		if has("method") {
			n.Method = in.Method
		}
		if has("shadowtls") {
			n.ShadowTLS = in.ShadowTLS && n.Protocol == "shadowsocks"
		}
		if has("shadowtlsPassword") {
			n.ShadowTLSPass = in.ShadowTLSPass
		}
		if has("shadowtlsVersion") {
			n.ShadowTLSVersion = in.ShadowTLSVersion
		}
		if has("obfs") {
			n.Obfs = in.Obfs && n.Protocol == "hysteria2"
		}
		if has("obfsPassword") {
			n.ObfsPassword = in.ObfsPassword
		}
		if has("alpn") {
			n.ALPN = in.ALPN
		}
		if has("realityDest") {
			n.RealityDest = in.RealityDest
		}
		if has("flow") {
			n.Flow = in.Flow
		}
		if has("fingerprint") {
			n.Fingerprint = in.Fingerprint
		}
		if has("spiderX") {
			n.SpiderX = in.SpiderX
		}
		if has("anytlsPadding") {
			n.AnyTLSPadding = string(in.AnyTLSPadding)
		}
		if has("hy2UpMbps") {
			n.Hy2UpMbps = in.Hy2UpMbps
		}
		if has("hy2DownMbps") {
			n.Hy2DownMbps = in.Hy2DownMbps
		}
		if has("hy2HopPorts") {
			n.Hy2HopPorts = in.Hy2HopPorts
		}
		if err := validateNodeFields(n); err != nil {
			*n = old
			writeErr(w, 400, err.Error())
			return
		}
		{
			used := map[int]bool{p.store.PanelPort: true}
			for _, other := range p.store.Nodes {
				if other.ID == n.ID {
					continue
				}
				used[other.Port] = true
				for _, hp := range hopPorts(other) {
					used[hp] = true
				}
			}
			for _, hp := range hopPorts(n) {
				if used[hp] {
					*n = old
					writeErr(w, 400, fmt.Sprintf("跳跃端口 %d 已被占用", hp))
					return
				}
			}
		}
		fillNodeSecrets(n)
		// explicit clears that fillNodeSecrets would otherwise re-default
		if has("flow") {
			n.Flow = in.Flow
		}
		if has("alpn") {
			n.ALPN = in.ALPN
		}
		if err := p.applyConfig(); err != nil {
			*n = old
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
		p.saveLocked()
		writeJSON(w, 200, map[string]interface{}{"node": p.nodeView(n, nil)})
	case "DELETE":
		idx := -1
		for i, x := range p.store.Nodes {
			if x.ID == id {
				idx = i
			}
		}
		removed := p.store.Nodes[idx]
		p.store.Nodes = append(p.store.Nodes[:idx], p.store.Nodes[idx+1:]...)
		if err := p.applyConfig(); err != nil {
			p.store.Nodes = append(p.store.Nodes, removed)
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
		p.saveLocked()
		p.log("删除节点 " + removed.Name)
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeErr(w, 405, "方法不支持")
	}
}

// ---- exits ----

// exitView returns refill fields; for exits stored by older versions the
// fields are derived from the stored outbound config.
func (p *Panel) exitView(e *Exit) map[string]interface{} {
	usedBy := 0
	for _, n := range p.store.Nodes {
		if (n.ExitID == e.ID) || (e.ID == "direct" && n.ExitID == "") {
			usedBy++
		}
	}
	v := map[string]interface{}{
		"id": e.ID, "name": e.Name, "type": e.Type, "builtin": e.Builtin,
		"server": e.Server, "serverPort": e.ServerPort,
		"username": e.Username, "uuid": e.UUID, "method": e.Method, "sni": e.SNI,
		"password": e.Password, "wsPath": e.WSPath, "wsHost": e.WSHost,
		"grpcService": e.GRPCService, "flow": e.Flow, "security": e.Security,
		"publicKey": e.PublicKey, "shortId": e.ShortID,
		"fingerprint": e.Fingerprint, "alpn": e.ALPN,
		"obfs": e.Obfs, "obfsPassword": e.ObfsPassword,
		"usedBy": usedBy,
	}
	// derive missing refill fields from outbound (old data)
	ob := e.Outbound
	if ob == nil {
		return v
	}
	getStr := func(m map[string]interface{}, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return s
	}
	fill := func(key, val string) {
		if v[key] == "" && val != "" {
			v[key] = val
		}
	}
	fill("password", getStr(ob, "password"))
	fill("username", getStr(ob, "username"))
	fill("uuid", getStr(ob, "uuid"))
	fill("method", getStr(ob, "method"))
	fill("flow", getStr(ob, "flow"))
	if tls, ok := ob["tls"].(map[string]interface{}); ok {
		fill("sni", getStr(tls, "server_name"))
		if v["security"] == "" {
			v["security"] = "tls"
		}
		if reality, ok := tls["reality"].(map[string]interface{}); ok {
			v["security"] = "reality"
			fill("publicKey", getStr(reality, "public_key"))
			fill("shortId", getStr(reality, "short_id"))
		}
		if utls, ok := tls["utls"].(map[string]interface{}); ok {
			fill("fingerprint", getStr(utls, "fingerprint"))
		}
		if alpn, ok := tls["alpn"].([]interface{}); ok && v["alpn"] == "" {
			var parts []string
			for _, a := range alpn {
				if s, ok := a.(string); ok {
					parts = append(parts, s)
				}
			}
			v["alpn"] = strings.Join(parts, ",")
		}
	}
	if tr, ok := ob["transport"].(map[string]interface{}); ok {
		switch getStr(tr, "type") {
		case "ws":
			fill("wsPath", getStr(tr, "path"))
			if headers, ok := tr["headers"].(map[string]interface{}); ok {
				fill("wsHost", getStr(headers, "Host"))
			}
		case "grpc":
			fill("grpcService", getStr(tr, "service_name"))
		}
	}
	if obfs, ok := ob["obfs"].(map[string]interface{}); ok {
		fill("obfs", getStr(obfs, "type"))
		fill("obfsPassword", getStr(obfs, "password"))
	}
	if v["type"] == "http" {
		if _, hasTLS := ob["tls"]; hasTLS {
			v["type"] = "https"
		}
	}
	return v
}

// handleParseExit parses a share link without saving, returning refill fields.
func (p *Panel) handleParseExit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Link string `json:"link"`
	}
	if decodeJSON(r, &in) != nil || strings.TrimSpace(in.Link) == "" {
		writeErr(w, 400, "请提供 link")
		return
	}
	e, err := parseExitLink(in.Link)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p.mu.Lock()
	v := p.exitView(e)
	p.mu.Unlock()
	delete(v, "id")
	delete(v, "builtin")
	delete(v, "usedBy")
	writeJSON(w, 200, v)
}

func (p *Panel) handleListExits(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	exits := []map[string]interface{}{
		p.exitView(p.store.exitByID("direct")),
		p.exitView(p.store.exitByID("block")),
	}
	for _, e := range p.store.Exits {
		exits = append(exits, p.exitView(e))
	}
	writeJSON(w, 200, map[string]interface{}{"exits": exits})
}

func (p *Panel) handleCreateExit(w http.ResponseWriter, r *http.Request) {
	var in exitInput
	if decodeJSON(r, &in) != nil {
		writeErr(w, 400, "请求不合法")
		return
	}
	var e *Exit
	if strings.TrimSpace(in.Link) != "" {
		parsed, err := parseExitLink(in.Link)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		e = parsed
		if strings.TrimSpace(in.Name) != "" {
			e.Name = strings.TrimSpace(in.Name)
		}
	} else {
		ob, err := buildOutbound(in)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = in.Type + "-" + in.Server
		}
		e = &Exit{
			Name: name, Type: in.Type, Server: in.Server, ServerPort: in.ServerPort,
			Outbound: ob,
		}
		in.applyToExit(e)
	}
	e.ID = randHex(6)
	e.CreatedAt = time.Now().Unix()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.store.Exits = append(p.store.Exits, e)
	if err := p.applyConfig(); err != nil {
		p.store.Exits = p.store.Exits[:len(p.store.Exits)-1]
		p.applyConfig()
		writeErr(w, 500, err.Error())
		return
	}
	p.saveLocked()
	p.log("添加出口 " + e.Name)
	writeJSON(w, 200, map[string]interface{}{"exit": p.exitView(e)})
}

func (p *Panel) handleExitByID(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	id := parts[0]
	if len(parts) == 2 && parts[1] == "test" && r.Method == "POST" {
		p.mu.Lock()
		e := p.store.exitByID(id)
		var copyExit *Exit
		if e != nil {
			c := *e
			copyExit = &c
		}
		p.mu.Unlock()
		if copyExit == nil {
			writeErr(w, 404, "出口不存在")
			return
		}
		ip, latency, err := p.testExit(copyExit)
		if err != nil {
			writeJSON(w, 200, map[string]interface{}{"ok": false, "ip": "", "latencyMs": latency, "error": err.Error(), "message": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "ip": ip, "latencyMs": latency, "error": "", "message": "出口 IP " + ip})
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var e *Exit
	idx := -1
	for i, x := range p.store.Exits {
		if x.ID == id {
			e = x
			idx = i
		}
	}
	if e == nil {
		writeErr(w, 404, "出口不存在")
		return
	}
	switch r.Method {
	case "PUT":
		var in exitInput
		if decodeJSON(r, &in) != nil {
			writeErr(w, 400, "请求不合法")
			return
		}
		old := *e
		if strings.TrimSpace(in.Link) != "" {
			parsed, err := parseExitLink(in.Link)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			parsed.ID = e.ID
			parsed.CreatedAt = e.CreatedAt
			if strings.TrimSpace(in.Name) != "" {
				parsed.Name = strings.TrimSpace(in.Name)
			}
			*e = *parsed
		} else {
			// empty fields keep old values where sensible
			if in.Server == "" {
				in.Server = e.Server
			}
			if in.ServerPort == 0 {
				in.ServerPort = e.ServerPort
			}
			if in.Type == "" {
				in.Type = e.Type
			}
			if in.Username == "" {
				in.Username = e.Username
			}
			if in.UUID == "" {
				in.UUID = e.UUID
			}
			if in.Method == "" {
				in.Method = e.Method
			}
			if in.SNI == "" {
				in.SNI = e.SNI
			}
			if in.Password == "" {
				in.Password = e.Password
				if in.Password == "" {
					if pw, ok := e.Outbound["password"].(string); ok {
						in.Password = pw
					}
				}
			}
			if in.WSPath == "" {
				in.WSPath = e.WSPath
			}
			if in.WSHost == "" {
				in.WSHost = e.WSHost
			}
			if in.GRPCService == "" {
				in.GRPCService = e.GRPCService
			}
			if in.Flow == "" {
				in.Flow = e.Flow
			}
			if in.Security == "" {
				in.Security = e.Security
			}
			if in.PublicKey == "" {
				in.PublicKey = e.PublicKey
			}
			if in.ShortID == "" {
				in.ShortID = e.ShortID
			}
			if in.Fingerprint == "" {
				in.Fingerprint = e.Fingerprint
			}
			if in.ALPN == "" {
				in.ALPN = e.ALPN
			}
			if in.Obfs == "" {
				in.Obfs = e.Obfs
			}
			if in.ObfsPassword == "" {
				in.ObfsPassword = e.ObfsPassword
			}
			ob, err := buildOutbound(in)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			if strings.TrimSpace(in.Name) != "" {
				e.Name = strings.TrimSpace(in.Name)
			}
			e.Type, e.Server, e.ServerPort = in.Type, in.Server, in.ServerPort
			in.applyToExit(e)
			e.Outbound = ob
		}
		if err := p.applyConfig(); err != nil {
			*e = old
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
		p.saveLocked()
		writeJSON(w, 200, map[string]interface{}{"exit": p.exitView(e)})
	case "DELETE":
		for _, n := range p.store.Nodes {
			if n.ExitID == id {
				writeErr(w, 400, "有节点正在使用该出口，先切换节点出口")
				return
			}
		}
		removed := p.store.Exits[idx]
		p.store.Exits = append(p.store.Exits[:idx], p.store.Exits[idx+1:]...)
		if err := p.applyConfig(); err != nil {
			p.store.Exits = append(p.store.Exits, removed)
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
		p.saveLocked()
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeErr(w, 405, "方法不支持")
	}
}

// ---- settings ----

func (p *Panel) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.store
	poolCount, poolFree := 0, 0
	if pool, err := parsePortPool(s.PortPool); err == nil {
		poolCount = len(pool)
		used := s.usedPorts()
		for _, port := range pool {
			if !used[port] {
				poolFree++
			}
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"portPool": s.PortPool, "ipv6Enabled": s.IPv6Enabled, "dns": s.DNS,
		"dnsStrategy": s.dnsStrategy(), "dnsCache": s.dnsCacheEnabled(),
		"scheduledRestartEnabled": s.ScheduledRestartEnabled,
		"scheduledRestartHours":   s.scheduledRestartHours(),
		"poolCount":               poolCount, "poolFree": poolFree,
		"coreAutoUpdate": s.CoreAutoUpdate, "coreUpdateIntervalHours": s.CoreUpdateIntervalHours,
		"panelPort": s.PanelPort, "username": s.Username, "panelPath": s.PanelPath,
	})
}

func (p *Panel) handleSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PortPool                *string `json:"portPool"`
		IPv6Enabled             *bool   `json:"ipv6Enabled"`
		DNS                     *string `json:"dns"`
		DNSStrategy             *string `json:"dnsStrategy"`
		DNSCache                *bool   `json:"dnsCache"`
		ScheduledRestartEnabled *bool   `json:"scheduledRestartEnabled"`
		ScheduledRestartHours   *int    `json:"scheduledRestartHours"`
		CoreAutoUpdate          *bool   `json:"coreAutoUpdate"`
		CoreUpdateIntervalHours *int    `json:"coreUpdateIntervalHours"`
	}
	if decodeJSON(r, &in) != nil {
		writeErr(w, 400, "请求不合法")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	old := *p.store
	needApply := false
	if in.PortPool != nil {
		if _, err := parsePortPool(*in.PortPool); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		p.store.PortPool = strings.TrimSpace(*in.PortPool)
	}
	if in.IPv6Enabled != nil && *in.IPv6Enabled != p.store.IPv6Enabled {
		p.store.IPv6Enabled = *in.IPv6Enabled
		needApply = true
	}
	if in.DNS != nil {
		if *in.DNS != "system" && *in.DNS != "cloudflare" && *in.DNS != "google" {
			writeErr(w, 400, "DNS 选项不合法")
			return
		}
		if *in.DNS != p.store.DNS {
			p.store.DNS = *in.DNS
			needApply = true
		}
	}
	if in.DNSStrategy != nil {
		switch *in.DNSStrategy {
		case "prefer_ipv4", "prefer_ipv6", "ipv4_only", "ipv6_only":
		default:
			writeErr(w, 400, "dnsStrategy 不合法")
			return
		}
		if *in.DNSStrategy != p.store.DNSStrategy {
			p.store.DNSStrategy = *in.DNSStrategy
			needApply = true
		}
	}
	if in.DNSCache != nil && *in.DNSCache != p.store.dnsCacheEnabled() {
		v := *in.DNSCache
		p.store.DNSCache = &v
		needApply = true
	}
	if in.ScheduledRestartEnabled != nil {
		p.store.ScheduledRestartEnabled = *in.ScheduledRestartEnabled
		p.schedNextRestart = time.Time{} // reset timer on change
	}
	if in.ScheduledRestartHours != nil {
		if *in.ScheduledRestartHours < 1 || *in.ScheduledRestartHours > 720 {
			writeErr(w, 400, "定时重启间隔需在 1-720 小时")
			return
		}
		p.store.ScheduledRestartHours = *in.ScheduledRestartHours
		p.schedNextRestart = time.Time{}
	}
	if in.CoreAutoUpdate != nil {
		p.store.CoreAutoUpdate = *in.CoreAutoUpdate
	}
	if in.CoreUpdateIntervalHours != nil {
		if *in.CoreUpdateIntervalHours < 1 || *in.CoreUpdateIntervalHours > 720 {
			writeErr(w, 400, "间隔需在 1-720 小时")
			return
		}
		p.store.CoreUpdateIntervalHours = *in.CoreUpdateIntervalHours
	}
	if needApply {
		if err := p.applyConfig(); err != nil {
			*p.store = old
			p.applyConfig()
			writeErr(w, 500, err.Error())
			return
		}
	}
	p.saveLocked()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (p *Panel) handlePanelSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Port     int    `json:"port"`
		Username string `json:"username"`
		Password string `json:"password"`
		Path     string `json:"path"`
	}
	if decodeJSON(r, &in) != nil {
		writeErr(w, 400, "请求不合法")
		return
	}
	p.mu.Lock()
	portChanged := false
	if in.Port != 0 && in.Port != p.store.PanelPort {
		if in.Port < 1 || in.Port > 65535 {
			p.mu.Unlock()
			writeErr(w, 400, "端口不合法")
			return
		}
		for _, n := range p.store.Nodes {
			if n.Port == in.Port {
				p.mu.Unlock()
				writeErr(w, 400, "端口与节点冲突")
				return
			}
		}
		if !portFreeOS(in.Port) {
			p.mu.Unlock()
			writeErr(w, 400, "端口已被系统占用")
			return
		}
		p.store.PanelPort = in.Port
		portChanged = true
	}
	if strings.TrimSpace(in.Username) != "" {
		p.store.Username = strings.TrimSpace(in.Username)
	}
	if in.Password != "" {
		p.store.PassSalt = randHex(16)
		p.store.PassHash = hashPassword(in.Password, p.store.PassSalt)
	}
	if strings.TrimSpace(in.Path) != "" {
		p.store.PanelPath = normalizePath(in.Path)
	}
	newPort, newPath := p.store.PanelPort, p.store.PanelPath
	p.sessions = map[string]time.Time{}
	p.saveLocked()
	p.mu.Unlock()
	p.log(fmt.Sprintf("面板设置已修改 端口 %d 路径 %s", newPort, newPath))
	writeJSON(w, 200, map[string]interface{}{"ok": true, "newPort": newPort, "newPath": newPath})
	if portChanged {
		p.restartListener()
	}
}
