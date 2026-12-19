package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Node struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Protocol      string `json:"protocol"`
	Port          int    `json:"port"`
	Enabled       bool   `json:"enabled"`
	ExitID        string `json:"exitId"`
	UUID          string `json:"uuid,omitempty"`
	Password      string `json:"password,omitempty"`
	Username      string `json:"username,omitempty"`
	SNI           string `json:"sni,omitempty"`
	WSPath        string `json:"wsPath,omitempty"`
	GRPCService   string `json:"grpcService,omitempty"`
	PrivateKey    string `json:"privateKey,omitempty"`
	PublicKey     string `json:"publicKey,omitempty"`
	ShortID       string `json:"shortId,omitempty"`
	Method        string `json:"method,omitempty"`
	ShadowTLS     bool   `json:"shadowtls,omitempty"`
	ShadowTLSPass string `json:"shadowtlsPassword,omitempty"`
	Obfs          bool   `json:"obfs,omitempty"`
	ObfsPassword  string `json:"obfsPassword,omitempty"`
	// 1.0.2 full node fields
	WSHost           string `json:"wsHost,omitempty"`
	ALPN             string `json:"alpn,omitempty"`
	RealityDest      string `json:"realityDest,omitempty"`
	Flow             string `json:"flow,omitempty"`
	Fingerprint      string `json:"fingerprint,omitempty"`
	SpiderX          string `json:"spiderX,omitempty"`
	AnyTLSPadding    string `json:"anytlsPadding,omitempty"`
	Hy2UpMbps        int    `json:"hy2UpMbps,omitempty"`
	Hy2DownMbps      int    `json:"hy2DownMbps,omitempty"`
	Hy2HopPorts      string `json:"hy2HopPorts,omitempty"`
	ShadowTLSVersion int    `json:"shadowtlsVersion,omitempty"`
	CreatedAt        int64  `json:"createdAt"`
}

type Exit struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Builtin    bool   `json:"builtin,omitempty"`
	Server     string `json:"server,omitempty"`
	ServerPort int    `json:"serverPort,omitempty"`
	Username   string `json:"username,omitempty"`
	UUID       string `json:"uuid,omitempty"`
	Method     string `json:"method,omitempty"`
	SNI        string `json:"sni,omitempty"`
	// 1.0.2 refill fields for edit form
	Password     string                 `json:"password,omitempty"`
	WSPath       string                 `json:"wsPath,omitempty"`
	WSHost       string                 `json:"wsHost,omitempty"`
	GRPCService  string                 `json:"grpcService,omitempty"`
	Flow         string                 `json:"flow,omitempty"`
	Security     string                 `json:"security,omitempty"`
	PublicKey    string                 `json:"publicKey,omitempty"`
	ShortID      string                 `json:"shortId,omitempty"`
	Fingerprint  string                 `json:"fingerprint,omitempty"`
	ALPN         string                 `json:"alpn,omitempty"`
	Obfs         string                 `json:"obfs,omitempty"`
	ObfsPassword string                 `json:"obfsPassword,omitempty"`
	Outbound     map[string]interface{} `json:"outbound,omitempty"`
	CreatedAt    int64                  `json:"createdAt"`
}

type UpdateLogEntry struct {
	Time   int64  `json:"time"`
	Result string `json:"result"`
}

type Store struct {
	PanelPort               int              `json:"panelPort"`
	Username                string           `json:"username"`
	PassSalt                string           `json:"passSalt"`
	PassHash                string           `json:"passHash"`
	PanelPath               string           `json:"panelPath"`
	PortPool                string           `json:"portPool"`
	IPv6Enabled             bool             `json:"ipv6Enabled"`
	DNS                     string           `json:"dns"`
	DNSStrategy             string           `json:"dnsStrategy,omitempty"`
	DNSCache                *bool            `json:"dnsCache,omitempty"`
	ScheduledRestartEnabled bool             `json:"scheduledRestartEnabled,omitempty"`
	ScheduledRestartHours   int              `json:"scheduledRestartHours,omitempty"`
	LastCoreCheck           int64            `json:"lastCoreCheck,omitempty"`
	UpdateLog               []UpdateLogEntry `json:"updateLog,omitempty"`
	CoreAutoUpdate          bool             `json:"coreAutoUpdate"`
	CoreUpdateIntervalHours int              `json:"coreUpdateIntervalHours"`
	ClashSecret             string           `json:"clashSecret"`
	Nodes                   []*Node          `json:"nodes"`
	Exits                   []*Exit          `json:"exits"`
}

// dnsCacheEnabled: nil (old data.json) means cache on, matching core default.
func (s *Store) dnsCacheEnabled() bool { return s.DNSCache == nil || *s.DNSCache }

func (s *Store) dnsStrategy() string {
	switch s.DNSStrategy {
	case "prefer_ipv4", "prefer_ipv6", "ipv4_only", "ipv6_only":
		return s.DNSStrategy
	}
	return "prefer_ipv4"
}

func (s *Store) scheduledRestartHours() int {
	if s.ScheduledRestartHours < 1 {
		return 24
	}
	return s.ScheduledRestartHours
}

// normalize fills defaults for fields added after first release, without
// touching values the user already has (e.g. ipv6Enabled).
func (s *Store) normalize() {
	if s.Nodes == nil {
		s.Nodes = []*Node{}
	}
	if s.Exits == nil {
		s.Exits = []*Exit{}
	}
	if s.DNS == "" {
		s.DNS = "system"
	}
	if s.DNSStrategy == "" {
		s.DNSStrategy = "prefer_ipv4"
	}
	if s.DNSCache == nil {
		t := true
		s.DNSCache = &t
	}
	if s.ScheduledRestartHours < 1 {
		s.ScheduledRestartHours = 24
	}
	if s.UpdateLog == nil {
		s.UpdateLog = []UpdateLogEntry{}
	}
	if s.PortPool == "" {
		s.PortPool = "10000-60000"
	}
	if s.PanelPath == "" {
		s.PanelPath = "/zulpo"
	}
	// backfill 1.0.2 node defaults for nodes created by older versions
	for _, n := range s.Nodes {
		fillNodeSecrets(n)
	}
}

type Panel struct {
	mu            sync.Mutex
	dataDir       string
	coreBin       string
	store         *Store
	sessions      map[string]time.Time
	startTime     time.Time
	core          *coreProc
	logMu         sync.Mutex
	ip4, ip6      string
	ipChecked     time.Time
	latestCore    string
	coreHasUpdate bool
	lastCoreCheck time.Time
	cpuPrev       cpuSample
	clashPortVal  int
	// 1.0.2 runtime state (panel_ext.go)
	coreManuallyStopped bool
	schedNextRestart    time.Time
	rateMu              sync.Mutex
	rateHistory         []ratePoint
	rateLastRx          uint64
	rateLastTx          uint64
	rateLastAt          time.Time
	rxRate              float64
	txRate              float64
	trafficMu           sync.Mutex
	nodeTraffic         map[string]*trafficTotals
	connLast            map[string]connTraffic
	trafficOKAt         time.Time
}

func (p *Panel) storePath() string { return filepath.Join(p.dataDir, "data.json") }

func (p *Panel) saveLocked() error {
	data, err := json.MarshalIndent(p.store, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.storePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p.storePath())
}

func loadStore(dataDir string, initPort int, initUser, initPass, initPath string) (*Store, bool, error) {
	path := filepath.Join(dataDir, "data.json")
	data, err := os.ReadFile(path)
	if err == nil {
		var s Store
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, false, fmt.Errorf("data.json 损坏: %w", err)
		}
		s.normalize()
		return &s, false, nil
	}
	if !os.IsNotExist(err) {
		return nil, false, err
	}
	salt := randHex(16)
	cacheOn := true
	s := &Store{
		PanelPort: initPort, Username: initUser, PassSalt: salt,
		PassHash: hashPassword(initPass, salt), PanelPath: initPath,
		// new installs: IPv6 off by default (existing data.json untouched)
		PortPool: "10000-60000", IPv6Enabled: false, DNS: "system",
		DNSStrategy: "prefer_ipv4", DNSCache: &cacheOn,
		ScheduledRestartHours: 24,
		CoreAutoUpdate:        true, CoreUpdateIntervalHours: 24,
		ClashSecret: randHex(16), Nodes: []*Node{}, Exits: []*Exit{},
		UpdateLog: []UpdateLogEntry{},
	}
	return s, true, nil
}

func (s *Store) nodeByID(id string) *Node {
	for _, n := range s.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func (s *Store) exitByID(id string) *Exit {
	if id == "" || id == "direct" {
		return &Exit{ID: "direct", Name: "直连", Type: "direct", Builtin: true}
	}
	if id == "block" {
		return &Exit{ID: "block", Name: "阻断", Type: "block", Builtin: true}
	}
	for _, e := range s.Exits {
		if e.ID == id {
			return e
		}
	}
	return nil
}

func (s *Store) usedPorts() map[int]bool {
	used := map[int]bool{s.PanelPort: true}
	for _, n := range s.Nodes {
		used[n.Port] = true
		for _, hp := range hopPorts(n) {
			used[hp] = true
		}
	}
	return used
}
