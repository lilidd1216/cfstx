package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitee.com/liliaic/cfstx/task"
	"gitee.com/liliaic/cfstx/version"
)

// API 提供本地 HTTP 接口，前端通过 fetch 调用。
type API struct {
	app    *App
	hub    *EventHub
	assets fs.FS
}

// NewAPI 创建 API 实例。assets 用 fs.FS 而不是 embed.FS，
// 这样开发时可以直接指向磁盘目录调试前端。
func NewAPI(app *App, hub *EventHub, assets fs.FS) *API {
	return &API{app: app, hub: hub, assets: assets}
}

// Routes 返回完整的 HTTP 路由。
func (a *API) Routes() http.Handler {
	mux := http.NewServeMux()

	distFS, err := fs.Sub(a.assets, "frontend/dist")
	if err != nil {
		distFS = a.assets
	}
	mux.Handle("/", http.FileServer(http.FS(distFS)))
	mux.HandleFunc("/api/", a.handleAPI)

	return mux
}

func (a *API) handleAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	switch {
	case path == "/api/config" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetConfig())

	case path == "/api/config" && r.Method == http.MethodPost:
		var cfg Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.SaveConfig(cfg); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/config/reset" && r.Method == http.MethodPost:
		writeJSON(w, a.app.ResetConfig())

	case path == "/api/proxy" && r.Method == http.MethodGet:
		// 测速前检测系统代理，前端据此提示用户关闭代理
		writeJSON(w, a.app.CheckProxy())

	case path == "/api/hosts" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetHostsStatus())

	case path == "/api/hosts/apply" && r.Method == http.MethodPost:
		var body struct {
			Domain string `json:"domain"`
			IP     string `json:"ip"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		backup, err := a.app.ApplyHosts(body.Domain, body.IP)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, map[string]string{"backup": backup})

	case path == "/api/hosts/remove" && r.Method == http.MethodPost:
		if err := a.app.RemoveHosts(); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/proxyip/sources" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetProxyIPSources())

	case path == "/api/proxyip/import" && r.Method == http.MethodPost:
		var body struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		text, count, err := a.app.ImportProxyIPSource(body.Key)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]any{"text": text, "count": count})

	case path == "/api/proxyip/check" && r.Method == http.MethodPost:
		var req ProxyIPCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.StartProxyIPCheck(req); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/proxyip/stop" && r.Method == http.MethodPost:
		a.app.StopProxyIPCheck()
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/proxyip/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetProxyIPStatus())

	case path == "/api/pool/status" && r.Method == http.MethodGet:
		writeJSON(w, map[string]int{"count": a.app.GetPoolCount()})

	case path == "/api/pool" && r.Method == http.MethodDelete:
		if err := a.app.ClearPool(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/e2e/credentials" && r.Method == http.MethodGet:
		// 只回显「有没有」，不回显内容；禁止缓存。
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, a.app.GetE2ECredentialStatus())

	case path == "/api/e2e/credentials/reveal" && r.Method == http.MethodPost:
		// 仅供本机界面重启后回填输入框使用。接口绑定在 127.0.0.1，
		// 与 /api/test/start 接收明文凭据的信任边界一致。
		w.Header().Set("Cache-Control", "no-store")
		creds := a.app.readE2ECredentials()
		writeJSON(w, map[string]string{
			"uuid":     creds.UUID,
			"password": creds.Password,
			"wsPath":   creds.WSPath,
		})

	case path == "/api/e2e/credentials/from-panel" && r.Method == http.MethodPost:
		// 从 edgetunnel 面板的 config.json 自动读取 UUID / WS 路径。
		// 多面板后必须指定用哪个面板（panelId），不再隐式取"唯一的面板"。
		var body struct {
			PanelID   string `json:"panelId"`
			PanelURL  string `json:"panelUrl"`
			UserAgent string `json:"userAgent"`
			Password  string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		panelURL, userAgent, panelPassword := a.app.resolveAutoSyncPanel(
			body.PanelID, body.PanelURL, body.UserAgent, body.Password)
		if strings.TrimSpace(panelURL) == "" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("请先在「自动同步」页填写 edgetunnel 面板地址"))
			return
		}
		if panelPassword == "" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("请先在「自动同步」页填写面板管理员密码"))
			return
		}

		client, err := task.NewPanelClient(panelURL, userAgent)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := client.Login(ctx, panelPassword); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		cfgMap, err := client.ReadConfig(ctx)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}

		uuid := panelStr(cfgMap, "UUID")
		wsPath := panelStr(cfgMap, "完整节点路径")
		if wsPath == "" {
			wsPath = panelStr(cfgMap, "PATH")
		}
		protocol := strings.ToLower(panelStr(cfgMap, "协议类型"))
		host := panelStr(cfgMap, "HOST")

		if uuid == "" {
			writeError(w, http.StatusBadGateway, fmt.Errorf("面板配置里没有找到 UUID"))
			return
		}
		if protocol != "vless" && protocol != "trojan" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("面板协议为 %s，端到端测速仅支持 VLESS / Trojan", protocol))
			return
		}

		password := ""
		patch := E2ECredentials{UUID: uuid, WSPath: wsPath}
		if protocol == "trojan" {
			// edgetunnel 的 Trojan 口令就是 UUID。
			password = uuid
			patch.Password = uuid
		}
		if err := a.app.SaveE2ECredentials(patch); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		writeJSON(w, map[string]any{
			"uuid":     uuid,
			"password": password,
			"wsPath":   wsPath,
			"protocol": protocol,
			"host":     host,
			"port":     443,
		})

	case path == "/api/e2e/credentials" && r.Method == http.MethodPost:
		var c E2ECredentials
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.SaveE2ECredentials(c); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/e2e/credentials" && r.Method == http.MethodDelete:
		if err := a.app.ClearE2ECredentials(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/test/start" && r.Method == http.MethodPost:
		// 兼容两种 body：
		//   旧：直接是 Config（脚本 / 旧前端）
		//   新：{ config: Config, secrets: { uuid, password, wsPath } }
		// 凭据单独提交，前端不会把它混进 config 一起持久化。
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		var cfg Config
		if c, ok := raw["config"]; ok {
			if err := json.Unmarshal(c, &cfg); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
		} else {
			// 旧格式：整个 body 就是 Config
			b, _ := json.Marshal(raw)
			if err := json.Unmarshal(b, &cfg); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
		}
		if s, ok := raw["secrets"]; ok {
			var secrets E2ECredentials
			if err := json.Unmarshal(s, &secrets); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			if err := a.app.SaveE2ECredentials(secrets); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}
		if err := a.app.StartTest(cfg); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/test/stop" && r.Method == http.MethodPost:
		a.app.StopTest()
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/test/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.Status())

	// 主动获取在线 IP：网络不稳时部分来源会静默失败，
	// 让用户自己挑时机抓一次、确认结果后再测速。
	case path == "/api/sources/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetFetchStatus())

	case path == "/api/sources/fetch" && r.Method == http.MethodPost:
		var cfg Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		res, err := a.app.FetchSources(cfg)
		if err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, res)

	case path == "/api/stability/start" && r.Method == http.MethodPost:
		var req StabilityRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.StartStability(req); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/stability/stop" && r.Method == http.MethodPost:
		a.app.StopStability()
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/stability/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.StabilityStatus())

	// 优选域名体检
	case path == "/api/domain/defaults" && r.Method == http.MethodGet:
		writeJSON(w, map[string]any{"domains": a.app.GetDefaultDomains()})

	case path == "/api/domain/import" && r.Method == http.MethodPost:
		var req struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		domains, err := a.app.ImportPreferredDomains(req.URL)
		if err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]any{"domains": domains, "total": len(domains)})

	case path == "/api/domain/start" && r.Method == http.MethodPost:
		var req DomainCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.StartDomainCheck(req); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/domain/stop" && r.Method == http.MethodPost:
		a.app.StopDomainCheck()
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/domain/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.DomainCheckStatus())

	case path == "/api/results" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetResults())

	case path == "/api/results" && r.Method == http.MethodPost:
		var results []ResultItem
		if err := json.NewDecoder(r.Body).Decode(&results); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		a.app.SetResults(results)
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/export" && r.Method == http.MethodPost:
		var req struct {
			Order []string `json:"order"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		filePath, err := a.app.ExportCSV("", req.Order)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]string{"path": filePath})

	case path == "/api/export/txt" && r.Method == http.MethodPost:
		var req struct {
			Order []string `json:"order"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		filePath, err := a.app.ExportTXT("", req.Order)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]string{"path": filePath})

	case path == "/api/export/log" && r.Method == http.MethodPost:
		path, err := a.app.ExportLog("")
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]string{"path": path})

	case path == "/api/history" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetHistory())

	case path == "/api/history" && r.Method == http.MethodDelete:
		if err := a.app.ClearHistory(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case strings.HasPrefix(path, "/api/history/") && r.Method == http.MethodDelete:
		id, err := strconv.ParseInt(strings.TrimPrefix(path, "/api/history/"), 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.DeleteHistory(id); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/version" && r.Method == http.MethodGet:
		// 只返回本地版本号。更新检查走 /api/update/check，
		// 避免上游网络不通时这个高频接口被阻塞十几秒。
		writeJSON(w, map[string]string{
			"version": a.app.GetVersion(),
		})

	case path == "/api/update/check" && r.Method == http.MethodGet:
		info, err := a.app.CheckRelease()
		if err != nil || info == nil {
			writeJSON(w, map[string]any{"hasUpdate": false})
			return
		}
		// 统一前端使用的字段名，避免直接暴露 Gitee 的 browser_download_url
		type assetDTO struct {
			Name string `json:"name"`
			URL  string `json:"url"`
			Size int64  `json:"size"`
		}
		assets := make([]assetDTO, 0, len(info.Assets))
		for _, as := range info.Assets {
			assets = append(assets, assetDTO{Name: as.Name, URL: as.URL, Size: as.Size})
		}
		writeJSON(w, map[string]any{
			"hasUpdate": version.IsNewer(version.Current, info.TagName),
			"current":   version.Current,
			"latest":    info.TagName,
			"name":      info.Name,
			"body":      info.Body,
			"url":       info.HTMLURL,
			"assets":    assets,
		})

	case path == "/api/update/download" && r.Method == http.MethodPost:
		var body struct {
			URL      string `json:"url"`
			Filename string `json:"filename"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		dest, err := a.app.DownloadUpdate(body.URL, body.Filename)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]string{"path": dest})

	case path == "/api/update/install" && r.Method == http.MethodPost:
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.InstallUpdate(body.Path); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	// ---- 定时自动优选 + 推送 edgetunnel 面板 ----
	case path == "/api/autosync/config" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetAutoSyncConfig())

	case path == "/api/autosync/config" && r.Method == http.MethodPost:
		// 密码不混进 config：passwords 是「面板 ID → 新密码」的映射，
		// 留空或未出现的面板保持原密码不变。
		var body struct {
			Config    AutoSyncConfig    `json:"config"`
			Passwords map[string]string `json:"passwords"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := a.app.SaveAutoSync(body.Config, body.Passwords); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "status": a.app.GetAutoSyncStatus()})

	case path == "/api/autosync/status" && r.Method == http.MethodGet:
		writeJSON(w, a.app.GetAutoSyncStatus())

	case path == "/api/autosync/reveal" && r.Method == http.MethodPost:
		// 仅供本机界面按需回填某个面板的密码，绑定在 127.0.0.1。
		// 多面板下不再主动把全部密码推给前端，未指定 id 时只在仅有一份密码时返回。
		w.Header().Set("Cache-Control", "no-store")
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		passwords := a.app.readPanelPasswords()
		if id := strings.TrimSpace(body.ID); id != "" {
			writeJSON(w, map[string]string{"password": passwords[id]})
			return
		}
		if len(passwords) == 1 {
			for _, pw := range passwords {
				writeJSON(w, map[string]string{"password": pw})
				return
			}
		}
		writeJSON(w, map[string]string{"password": ""})

	case path == "/api/autosync/run" && r.Method == http.MethodPost:
		// 允许先应用界面上的当前配置，避免用户没点「保存」就点「立即同步」。
		var body struct {
			Config    *AutoSyncConfig   `json:"config"`
			Passwords map[string]string `json:"passwords"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Config != nil {
			if err := a.app.SaveAutoSync(*body.Config, body.Passwords); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}
		if err := a.app.auto.RunNow(); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/autosync/test-panel" && r.Method == http.MethodPost:
		var body struct {
			PanelID   string `json:"panelId"`
			PanelURL  string `json:"panelUrl"`
			UserAgent string `json:"userAgent"`
			Password  string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// 优先使用界面当前填写的内容，未填写时才按面板 ID 回退到已保存配置，
		// 这样用户不点「保存」也能先测试连接。
		panelURL, userAgent, password := a.app.resolveAutoSyncPanel(
			body.PanelID, body.PanelURL, body.UserAgent, body.Password)
		if strings.TrimSpace(panelURL) == "" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("尚未填写面板地址"))
			return
		}
		client, err := task.NewPanelClient(panelURL, userAgent)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		ready, err := client.Preflight(ctx, password)
		cancel()
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]any{"ok": len(ready.Warnings) == 0, "readiness": ready})

	case path == "/api/autosync" && r.Method == http.MethodDelete:
		if err := a.app.ClearAutoSync(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})

	case path == "/api/events" && r.Method == http.MethodGet:
		a.handleEvents(w, r)

	case path == "/api/open-url" && r.Method == http.MethodPost:
		var body struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		openExternalURL(body.URL)
		writeJSON(w, map[string]bool{"ok": true})

	default:
		http.NotFound(w, r)
	}
}

// handleEvents 通过 SSE 推送测速进度。
func (a *API) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := a.hub.Subscribe()
	defer a.hub.Unsubscribe(ch)

	// 首帧注释，确保浏览器立即建立连接
	fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	for {
		select {
		case msg, open := <-ch:
			if !open {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// panelStr 从面板配置 map 中读取字符串字段，缺失或类型不符时返回空。
func panelStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// openExternalURL 用系统默认浏览器打开链接。
func openExternalURL(url string) {
	if url == "" {
		return
	}
	_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

// absOutputPath 把相对路径转换为绝对路径。
func absOutputPath(name string) string {
	abs, err := filepath.Abs(name)
	if err != nil {
		return name
	}
	return abs
}
