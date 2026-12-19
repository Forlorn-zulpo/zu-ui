package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// latestStableCore queries GitHub latest release (stable only: /releases/latest
// never returns prereleases). Returns version like "1.14.10".
func latestStableCore() (string, map[string]string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest("GET", "https://api.github.com/repos/SagerNet/sing-box/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "zu-ui")
	resp, err := client.Do(req)
	if err != nil {
		return latestStableViaRedirect()
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		// e.g. API rate limit 403: fall back to releases/latest redirect
		return latestStableViaRedirect()
	}
	var rel struct {
		TagName    string `json:"tag_name"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Digest             string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", nil, err
	}
	if rel.Prerelease {
		return "", nil, fmt.Errorf("最新发布为预发布版，已跳过")
	}
	version := strings.TrimPrefix(rel.TagName, "v")
	if strings.Contains(version, "-") {
		return "", nil, fmt.Errorf("非稳定版 %s，已跳过", version)
	}
	assets := map[string]string{}
	for _, a := range rel.Assets {
		assets[a.Name] = a.BrowserDownloadURL
		if a.Digest != "" {
			assets[a.Name+"#digest"] = a.Digest
		}
	}
	return version, assets, nil
}

func versionGreater(a, b string) bool {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// addUpdateLogLocked appends to persistent update log (latest 20). Caller holds p.mu.
func (p *Panel) addUpdateLogLocked(result string) {
	p.store.UpdateLog = append(p.store.UpdateLog, UpdateLogEntry{Time: time.Now().Unix(), Result: result})
	if len(p.store.UpdateLog) > 20 {
		p.store.UpdateLog = p.store.UpdateLog[len(p.store.UpdateLog)-20:]
	}
	p.saveLocked()
}

func (p *Panel) recordUpdateLog(result string) {
	p.mu.Lock()
	p.addUpdateLogLocked(result)
	p.mu.Unlock()
}

// checkCoreUpdate updates cached latest version info.
func (p *Panel) checkCoreUpdate() (current, latest string, hasUpdate bool, err error) {
	current = p.coreVersion()
	latest, _, err = latestStableCore()
	p.mu.Lock()
	p.lastCoreCheck = time.Now()
	p.store.LastCoreCheck = p.lastCoreCheck.Unix()
	if err != nil {
		p.addUpdateLogLocked("检测核心更新失败: " + err.Error())
		p.mu.Unlock()
		return current, "", false, err
	}
	hasUpdate = versionGreater(latest, current)
	p.latestCore = latest
	p.coreHasUpdate = hasUpdate
	if hasUpdate {
		p.addUpdateLogLocked(fmt.Sprintf("检测核心更新：有新版 %s（当前 %s）", latest, current))
	} else {
		p.addUpdateLogLocked(fmt.Sprintf("检测核心更新：已是最新稳定版 %s", current))
	}
	p.mu.Unlock()
	return current, latest, hasUpdate, nil
}

// updateCore wraps updateCoreInner and records the result in updateLog.
func (p *Panel) updateCore() (string, error) {
	msg, err := p.updateCoreInner()
	if err != nil {
		p.recordUpdateLog("核心更新失败: " + err.Error())
	} else {
		p.recordUpdateLog("核心更新：" + msg)
	}
	return msg, err
}

// updateCoreInner downloads latest stable, verifies, config-checks, swaps, rolls back on failure.
// Caller must NOT hold p.mu (it locks internally for apply).
func (p *Panel) updateCoreInner() (string, error) {
	current := p.coreVersion()
	latest, assets, err := latestStableCore()
	if err != nil {
		return "", fmt.Errorf("检测最新版失败: %w", err)
	}
	p.mu.Lock()
	p.latestCore = latest
	p.coreHasUpdate = versionGreater(latest, current)
	p.lastCoreCheck = time.Now()
	p.store.LastCoreCheck = p.lastCoreCheck.Unix()
	p.saveLocked()
	p.mu.Unlock()
	if !versionGreater(latest, current) {
		return fmt.Sprintf("已是最新稳定版 %s", current), nil
	}
	arch := runtime.GOARCH // amd64 / arm64
	assetName := fmt.Sprintf("sing-box-%s-linux-%s.tar.gz", latest, arch)
	url := assets[assetName]
	if url == "" {
		return "", fmt.Errorf("未找到 %s 下载包", assetName)
	}
	tmpDir := filepath.Join(p.dataDir, "core-update")
	os.MkdirAll(tmpDir, 0755)
	defer os.RemoveAll(tmpDir)
	tarPath := filepath.Join(tmpDir, assetName)
	if err := downloadFile(url, tarPath); err != nil {
		return "", fmt.Errorf("下载核心失败: %w", err)
	}
	if digest := assets[assetName+"#digest"]; strings.HasPrefix(digest, "sha256:") {
		data, _ := os.ReadFile(tarPath)
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != strings.TrimPrefix(digest, "sha256:") {
			return "", fmt.Errorf("核心包 SHA256 校验失败")
		}
	}
	newBin := filepath.Join(tmpDir, "sing-box")
	if err := extractSingBox(tarPath, newBin); err != nil {
		return "", err
	}
	os.Chmod(newBin, 0755)
	out, err := exec.Command(newBin, "version").Output()
	if err != nil || !strings.Contains(string(out), latest) {
		return "", fmt.Errorf("新核心无法运行")
	}
	// config check with new core before switching
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.writeConfigAndCheck(newBin); err != nil {
		p.writeConfigAndCheck(p.coreBin)
		return "", fmt.Errorf("新核心配置检查未通过，已取消更新: %w", err)
	}
	backup := p.coreBin + ".bak"
	p.stopCore()
	os.Remove(backup)
	if err := os.Rename(p.coreBin, backup); err != nil {
		// cross-device fallback copy
		if cerr := copyFile(p.coreBin, backup); cerr != nil {
			p.startCore()
			return "", fmt.Errorf("备份旧核心失败: %w", err)
		}
	}
	if err := copyFile(newBin, p.coreBin); err != nil {
		copyFile(backup, p.coreBin)
		p.startCore()
		return "", fmt.Errorf("替换核心失败，已回滚: %w", err)
	}
	os.Chmod(p.coreBin, 0755)
	if err := p.startCore(); err != nil {
		copyFile(backup, p.coreBin)
		p.startCore()
		return "", fmt.Errorf("新核心启动失败，已回滚: %w", err)
	}
	time.Sleep(500 * time.Millisecond)
	if !p.coreRunning() {
		p.stopCore()
		copyFile(backup, p.coreBin)
		p.startCore()
		return "", fmt.Errorf("新核心启动后退出，已回滚")
	}
	p.coreHasUpdate = false
	p.log(fmt.Sprintf("核心已更新 %s -> %s", current, latest))
	return fmt.Sprintf("核心已更新到 %s", latest), nil
}

func downloadFile(url, path string) error {
	client := &http.Client{Timeout: 120 * time.Second}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "zu-ui")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func extractSingBox(tarPath, dest string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if filepath.Base(hdr.Name) == "sing-box" && hdr.Typeflag == tar.TypeReg {
			out, err := os.Create(dest)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
	}
	return fmt.Errorf("核心包内未找到 sing-box")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// coreAutoUpdateLoop: background check; auto-update if enabled.
func (p *Panel) coreAutoUpdateLoop() {
	// initial check shortly after start (detection only)
	time.Sleep(30 * time.Second)
	for {
		p.mu.Lock()
		enabled := p.store.CoreAutoUpdate
		interval := p.store.CoreUpdateIntervalHours
		p.mu.Unlock()
		if interval < 1 {
			interval = 24
		}
		current, latest, has, err := p.checkCoreUpdate()
		if err == nil && has {
			p.log(fmt.Sprintf("检测到核心新版 %s（当前 %s）", latest, current))
			if enabled {
				if msg, err := p.updateCore(); err != nil {
					p.log("核心自动更新失败: " + err.Error())
				} else {
					p.log(msg)
				}
			}
		}
		time.Sleep(time.Duration(interval) * time.Hour)
	}
}

// latestStableViaRedirect resolves github.com/.../releases/latest redirect
// (stable only) without the API, and constructs standard asset URLs.
func latestStableViaRedirect() (string, map[string]string, error) {
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequest("GET", "https://github.com/SagerNet/sing-box/releases/latest", nil)
	req.Header.Set("User-Agent", "zu-ui")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	loc := resp.Header.Get("Location")
	idx := strings.LastIndex(loc, "/tag/")
	if idx < 0 {
		return "", nil, fmt.Errorf("无法解析最新稳定版（HTTP %d）", resp.StatusCode)
	}
	version := strings.TrimPrefix(loc[idx+5:], "v")
	if version == "" || strings.Contains(version, "-") {
		return "", nil, fmt.Errorf("非稳定版 %s，已跳过", version)
	}
	assets := map[string]string{}
	for _, arch := range []string{"amd64", "arm64"} {
		name := fmt.Sprintf("sing-box-%s-linux-%s.tar.gz", version, arch)
		assets[name] = fmt.Sprintf("https://github.com/SagerNet/sing-box/releases/download/v%s/%s", version, name)
	}
	return version, assets, nil
}
