package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ---- system info helpers ----

func osPrettyName() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return runtime.GOOS + "/" + runtime.GOARCH
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), "\"")
		}
	}
	return runtime.GOOS + "/" + runtime.GOARCH
}

func loadAvg1() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

func sysUptimeSec() int64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

// netCounters sums rx/tx bytes over non-loopback interfaces.
func netCounters() (rx, tx uint64) {
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, ":") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if strings.TrimSpace(parts[0]) == "lo" {
			continue
		}
		f := strings.Fields(parts[1])
		if len(f) >= 9 {
			r, _ := strconv.ParseUint(f[0], 10, 64)
			t, _ := strconv.ParseUint(f[8], 10, 64)
			rx += r
			tx += t
		}
	}
	return rx, tx
}

// ---- rate + traffic sampler (every 2s) ----

type ratePoint struct {
	T  int64   `json:"t"`
	Rx float64 `json:"rx"`
	Tx float64 `json:"tx"`
}

type trafficTotals struct{ up, down uint64 }

// samplerLoop samples NIC counters every 2s for rx/tx rate history, and
// clash_api /connections every 500ms for per-node traffic accumulation
// (official sing-box builds have no with_v2ray_api, so cumulative stats
// counters are unavailable). Traffic accumulates per-connection
// upload/download deltas keyed by connection id; bytes transferred by
// connections that open and close entirely between two samples, and the
// tail after the last sample of a closing connection, are missed -- the
// numbers are a real lower bound, never invented. trafficAvailable is
// false when clash_api is unreachable or the core is stopped.
func (p *Panel) samplerLoop() {
	go p.trafficLoop()
	p.sampleRate()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		p.sampleRate()
	}
}

func (p *Panel) sampleRate() {
	now := time.Now()
	rx, tx := netCounters()
	p.rateMu.Lock()
	defer p.rateMu.Unlock()
	if !p.rateLastAt.IsZero() && rx >= p.rateLastRx && tx >= p.rateLastTx {
		dt := now.Sub(p.rateLastAt).Seconds()
		if dt > 0 {
			p.rxRate = float64(rx-p.rateLastRx) / dt
			p.txRate = float64(tx-p.rateLastTx) / dt
			p.rateHistory = append(p.rateHistory, ratePoint{T: now.Unix(), Rx: p.rxRate, Tx: p.txRate})
			if len(p.rateHistory) > 60 {
				p.rateHistory = p.rateHistory[len(p.rateHistory)-60:]
			}
		}
	}
	p.rateLastRx, p.rateLastTx, p.rateLastAt = rx, tx, now
}

func (p *Panel) trafficLoop() {
	p.sampleTraffic()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		p.sampleTraffic()
	}
}

func (p *Panel) sampleTraffic() {
	conns, ok := p.fetchClashConnections()
	p.trafficMu.Lock()
	defer p.trafficMu.Unlock()
	if !ok {
		return
	}
	p.trafficOKAt = time.Now()
	if p.nodeTraffic == nil {
		p.nodeTraffic = map[string]*trafficTotals{}
	}
	if p.connLast == nil {
		p.connLast = map[string]connTraffic{}
	}
	seen := map[string]bool{}
	for _, c := range conns {
		if c.ID == "" || c.NodeID == "" {
			continue
		}
		seen[c.ID] = true
		last, existed := p.connLast[c.ID]
		var dUp, dDown uint64
		if existed && last.nodeID == c.NodeID {
			if c.Upload >= last.up {
				dUp = c.Upload - last.up
			}
			if c.Download >= last.down {
				dDown = c.Download - last.down
			}
		} else {
			dUp, dDown = c.Upload, c.Download
		}
		p.connLast[c.ID] = connTraffic{nodeID: c.NodeID, up: c.Upload, down: c.Download}
		tot := p.nodeTraffic[c.NodeID]
		if tot == nil {
			tot = &trafficTotals{}
			p.nodeTraffic[c.NodeID] = tot
		}
		tot.up += dUp
		tot.down += dDown
	}
	for id := range p.connLast {
		if !seen[id] {
			delete(p.connLast, id)
		}
	}
}

type connTraffic struct {
	nodeID string
	up     uint64
	down   uint64
}

// trafficSnapshot returns per-node totals, grand totals and availability.
func (p *Panel) trafficSnapshot() (map[string]trafficTotals, uint64, uint64, bool) {
	p.trafficMu.Lock()
	defer p.trafficMu.Unlock()
	per := map[string]trafficTotals{}
	var up, down uint64
	for id, t := range p.nodeTraffic {
		per[id] = *t
		up += t.up
		down += t.down
	}
	available := !p.trafficOKAt.IsZero() && time.Since(p.trafficOKAt) < 10*time.Second && p.coreRunning()
	return per, up, down, available
}

func (p *Panel) rateSnapshot() (float64, float64, []ratePoint) {
	p.rateMu.Lock()
	defer p.rateMu.Unlock()
	hist := make([]ratePoint, len(p.rateHistory))
	copy(hist, p.rateHistory)
	return p.rxRate, p.txRate, hist
}

// ---- scheduled core restart ----

func (p *Panel) scheduledRestartLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		p.mu.Lock()
		if !p.store.ScheduledRestartEnabled {
			p.schedNextRestart = time.Time{}
			p.mu.Unlock()
			continue
		}
		if p.schedNextRestart.IsZero() {
			p.schedNextRestart = time.Now().Add(time.Duration(p.store.scheduledRestartHours()) * time.Hour)
			p.mu.Unlock()
			continue
		}
		if time.Now().Before(p.schedNextRestart) {
			p.mu.Unlock()
			continue
		}
		p.schedNextRestart = time.Now().Add(time.Duration(p.store.scheduledRestartHours()) * time.Hour)
		if p.coreManuallyStopped {
			p.mu.Unlock()
			p.log("定时重启：核心已被手动停止，跳过")
			continue
		}
		err := p.applyConfig()
		if err != nil {
			p.addUpdateLogLocked("定时重启核心失败: " + err.Error())
			p.mu.Unlock()
			p.log("定时重启核心失败: " + err.Error())
		} else {
			p.addUpdateLogLocked("定时重启核心完成")
			p.mu.Unlock()
			p.log("定时重启核心完成")
		}
	}
}

// ---- core control handlers ----

func (p *Panel) handleCoreStop(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.coreManuallyStopped = true
	p.stopCore()
	p.mu.Unlock()
	p.log("核心已手动停止（面板保持运行）")
	writeJSON(w, 200, map[string]interface{}{"ok": true, "coreRunning": false})
}

func (p *Panel) handleCoreStart(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.coreManuallyStopped = false
	err := p.applyConfig()
	running := p.coreRunning()
	p.mu.Unlock()
	if err != nil {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "coreRunning": running, "message": err.Error()})
		return
	}
	p.log("核心已手动启动")
	writeJSON(w, 200, map[string]interface{}{"ok": true, "coreRunning": running})
}

func (p *Panel) handleCoreCheckConfig(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	cfg := p.buildConfig()
	bin := p.coreBin
	p.mu.Unlock()
	data, _ := json.MarshalIndent(cfg, "", "  ")
	tmp := filepath.Join(p.dataDir, "config-check-"+randHex(4)+".json")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "output": err.Error()})
		return
	}
	defer os.Remove(tmp)
	out, err := exec.Command(bin, "check", "-c", tmp).CombinedOutput()
	output := strings.TrimSpace(string(out))
	if len(output) > 2000 {
		output = output[:2000]
	}
	if err != nil {
		if output == "" {
			output = err.Error()
		}
		writeJSON(w, 200, map[string]interface{}{"ok": false, "output": output})
		return
	}
	if output == "" {
		output = "配置检查通过"
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "output": output})
}

// ---- time diagnose (real NTP query) ----

func ntpOffset(server string) (offsetMs float64, err error) {
	conn, err := net.DialTimeout("udp", server, 3*time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	req := make([]byte, 48)
	req[0] = 0x23 // LI=0, VN=4, Mode=3 (client)
	t1 := time.Now()
	if _, err := conn.Write(req); err != nil {
		return 0, err
	}
	resp := make([]byte, 48)
	n, err := conn.Read(resp)
	t4 := time.Now()
	if err != nil {
		return 0, err
	}
	if n < 48 {
		return 0, fmt.Errorf("NTP 响应不完整（%d 字节）", n)
	}
	if resp[0]&0x07 != 4 && resp[0]&0x07 != 5 {
		return 0, fmt.Errorf("NTP 响应模式异常")
	}
	parseTS := func(b []byte) time.Time {
		sec := binary.BigEndian.Uint32(b[0:4])
		frac := binary.BigEndian.Uint32(b[4:8])
		// NTP epoch 1900 -> Unix epoch 1970
		unixSec := int64(sec) - 2208988800
		nsec := int64(float64(frac) / 4294967296.0 * 1e9)
		return time.Unix(unixSec, nsec)
	}
	t2 := parseTS(resp[32:40]) // server receive
	t3 := parseTS(resp[40:48]) // server transmit
	if t3.IsZero() || t3.Unix() <= 0 {
		return 0, fmt.Errorf("NTP 服务器返回空时间")
	}
	offset := (t2.Sub(t1) + t3.Sub(t4)) / 2
	return float64(offset) / float64(time.Millisecond), nil
}

func (p *Panel) handleTimeDiagnose(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	resp := map[string]interface{}{
		"serverTime":     now.Format("2006-01-02 15:04:05"),
		"serverTimeUnix": now.Unix(),
		"timezone":       now.Location().String(),
		"sysUptimeSec":   sysUptimeSec(),
		"ntpServer":      "time.apple.com",
		"ntpOk":          false,
		"offsetMs":       0,
		"error":          "",
	}
	offsetMs, err := ntpOffset("time.apple.com:123")
	if err != nil {
		resp["error"] = "NTP 查询失败: " + err.Error()
	} else {
		resp["ntpOk"] = true
		resp["offsetMs"] = offsetMs
	}
	writeJSON(w, 200, resp)
}

// ---- backup / restore ----

func (p *Panel) handleBackup(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	data, err := json.MarshalIndent(p.store, "", "  ")
	p.mu.Unlock()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	fname := "zu-ui-backup-" + time.Now().Format("20060102-150405") + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+fname+"\"")
	w.Write(data)
}

func validateStore(s *Store) error {
	if s.PanelPort < 1 || s.PanelPort > 65535 {
		return fmt.Errorf("panelPort 不合法")
	}
	if strings.TrimSpace(s.Username) == "" || s.PassHash == "" || s.PassSalt == "" {
		return fmt.Errorf("备份缺少账号信息")
	}
	if s.PortPool != "" {
		if _, err := parsePortPool(s.PortPool); err != nil {
			return fmt.Errorf("portPool 不合法: %v", err)
		}
	}
	if s.DNS != "" && s.DNS != "system" && s.DNS != "cloudflare" && s.DNS != "google" {
		return fmt.Errorf("dns 不合法")
	}
	if s.DNSStrategy != "" {
		switch s.DNSStrategy {
		case "prefer_ipv4", "prefer_ipv6", "ipv4_only", "ipv6_only":
		default:
			return fmt.Errorf("dnsStrategy 不合法")
		}
	}
	ports := map[int]bool{s.PanelPort: true}
	nodeIDs := map[string]bool{}
	for _, n := range s.Nodes {
		if n.ID == "" || nodeIDs[n.ID] {
			return fmt.Errorf("节点 id 缺失或重复")
		}
		nodeIDs[n.ID] = true
		if !protocols[n.Protocol] {
			return fmt.Errorf("节点 %s 协议不支持: %s", n.Name, n.Protocol)
		}
		if n.Port < 1 || n.Port > 65535 || ports[n.Port] {
			return fmt.Errorf("节点 %s 端口不合法或冲突: %d", n.Name, n.Port)
		}
		ports[n.Port] = true
		if err := validateNodeFields(n); err != nil {
			return fmt.Errorf("节点 %s: %v", n.Name, err)
		}
		for _, hp := range hopPorts(n) {
			if ports[hp] {
				return fmt.Errorf("节点 %s 跳跃端口冲突: %d", n.Name, hp)
			}
			ports[hp] = true
		}
	}
	exitIDs := map[string]bool{}
	for _, e := range s.Exits {
		if e.ID == "" || exitIDs[e.ID] {
			return fmt.Errorf("出口 id 缺失或重复")
		}
		exitIDs[e.ID] = true
		if e.Outbound == nil {
			return fmt.Errorf("出口 %s 缺少 outbound 配置", e.Name)
		}
	}
	for _, n := range s.Nodes {
		if n.ExitID != "" && n.ExitID != "direct" && n.ExitID != "block" && !exitIDs[n.ExitID] {
			return fmt.Errorf("节点 %s 引用的出口不存在", n.Name)
		}
	}
	return nil
}

func (p *Panel) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	var incoming Store
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	if err := dec.Decode(&incoming); err != nil {
		writeErr(w, 400, "备份文件不是合法 JSON: "+err.Error())
		return
	}
	incoming.PanelPath = normalizePath(incoming.PanelPath)
	incoming.normalize()
	if err := validateStore(&incoming); err != nil {
		writeErr(w, 400, "备份校验失败: "+err.Error())
		return
	}
	p.mu.Lock()
	oldJSON, _ := json.Marshal(p.store)
	oldPort, oldPath := p.store.PanelPort, p.store.PanelPath
	// if the panel port changes, it must be free on the OS (unless same)
	if incoming.PanelPort != oldPort && !portFreeOS(incoming.PanelPort) {
		p.mu.Unlock()
		writeErr(w, 400, fmt.Sprintf("备份中的面板端口 %d 已被系统占用", incoming.PanelPort))
		return
	}
	p.store = &incoming
	if err := p.applyConfig(); err != nil {
		var old Store
		json.Unmarshal(oldJSON, &old)
		old.normalize()
		p.store = &old
		p.applyConfig()
		p.saveLocked()
		p.mu.Unlock()
		writeErr(w, 500, "恢复后核心配置应用失败，已回滚: "+err.Error())
		return
	}
	p.sessions = map[string]time.Time{}
	p.schedNextRestart = time.Time{}
	if err := p.saveLocked(); err != nil {
		p.mu.Unlock()
		writeErr(w, 500, "保存失败: "+err.Error())
		return
	}
	newPort, newPath, username := p.store.PanelPort, p.store.PanelPath, p.store.Username
	p.mu.Unlock()
	p.log(fmt.Sprintf("已从备份恢复 端口 %d 路径 %s 账号 %s", newPort, newPath, username))
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "panelPort": newPort, "panelPath": newPath, "username": username,
		"portChanged": newPort != oldPort, "pathChanged": newPath != oldPath,
	})
	if newPort != oldPort {
		p.restartListener()
	}
}

// ---- random free panel port ----

func (p *Panel) handleRandomPort(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	used := p.store.usedPorts()
	pool, poolErr := parsePortPool(p.store.PortPool)
	p.mu.Unlock()
	var candidates []int
	if poolErr == nil {
		for _, port := range pool {
			if !used[port] {
				candidates = append(candidates, port)
			}
		}
	}
	// try pool candidates in random order, then fall back to 10000-60000
	rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	for _, port := range candidates {
		if portFreeOS(port) {
			writeJSON(w, 200, map[string]interface{}{"port": port})
			return
		}
	}
	for i := 0; i < 200; i++ {
		port := 10000 + rand.Intn(50001)
		if !used[port] && portFreeOS(port) {
			writeJSON(w, 200, map[string]interface{}{"port": port})
			return
		}
	}
	writeErr(w, 500, "未找到空闲端口")
}
