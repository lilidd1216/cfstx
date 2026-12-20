package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"gitee.com/liliaic/cfstx/task"
)

// fakePanel 模拟 edgetunnel 面板的最小接口：登录、读配置、写 ADD.txt。
type fakePanel struct {
	mu       sync.Mutex
	password string
	randomIP bool
	failPush bool
	pushes   int
	add      string
	srv      *httptest.Server
}

func newFakePanel(t *testing.T, password string) *fakePanel {
	t.Helper()
	fp := &fakePanel{password: password}
	authed := func(r *http.Request) bool {
		c, err := r.Cookie("auth")
		return err == nil && c.Value == "tok"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		fp.mu.Lock()
		ok := r.FormValue("password") == fp.password
		fp.mu.Unlock()
		if !ok {
			// 与真实面板一致：密码错误也返回 200 登录页，但不发 cookie。
			_, _ = w.Write([]byte("<html>login</html>"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "auth", Value: "tok", Path: "/"})
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/admin/config.json", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		fp.mu.Lock()
		random := fp.randomIP
		fp.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			// 与真实面板一致：随机IP 开关在「优选订阅生成.本地IP库」下面。
			"优选订阅生成": map[string]any{
				"local": true,
				"本地IP库": map[string]any{"随机IP": random},
			},
		})
	})
	mux.HandleFunc("/admin/ADD.txt", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if r.Method == http.MethodGet {
			fp.mu.Lock()
			defer fp.mu.Unlock()
			_, _ = w.Write([]byte(fp.add))
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if fp.failPush {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		}
		fp.pushes++
		fp.add = string(body)
		_, _ = w.Write([]byte("ok"))
	})
	fp.srv = httptest.NewServer(mux)
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakePanel) snapshot() (int, string) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return fp.pushes, fp.add
}

func setupAutoSyncEnv(t *testing.T) *App {
	t.Helper()
	t.Setenv("CFSTX_CONFIG_DIR", t.TempDir())
	app := NewApp()
	hub := NewEventHub()
	app.SetHub(hub)
	return app
}

func statusByPanelID(st AutoSyncStatus) map[string]AutoSyncPanelStatus {
	out := make(map[string]AutoSyncPanelStatus, len(st.Panels))
	for _, p := range st.Panels {
		out[p.ID] = p
	}
	return out
}

func TestAutoSyncPushesSameIPsToAllPanels(t *testing.T) {
	app := setupAutoSyncEnv(t)
	okA := newFakePanel(t, "pw-a")
	okB := newFakePanel(t, "pw-b")
	badAuth := newFakePanel(t, "pw-c") // 保存的密码不对
	badPush := newFakePanel(t, "pw-d")
	badPush.failPush = true

	cfg := AutoSyncConfig{
		DailyTime: "03:00",
		Panels: []AutoSyncPanel{
			{ID: "a", Name: "家里", PanelURL: okA.srv.URL + "/admin", UserAgent: "TestUA/1.0"},
			{ID: "b", Name: "公司", PanelURL: okB.srv.URL},
			{ID: "c", Name: "密码错", PanelURL: badAuth.srv.URL},
			{ID: "d", Name: "写入失败", PanelURL: badPush.srv.URL},
		},
		Filters: AutoSyncFilters{SpeedTopN: 10},
	}
	if err := app.SaveAutoSync(cfg, map[string]string{
		"a": "pw-a", "b": "pw-b", "c": "wrong", "d": "pw-d",
	}); err != nil {
		t.Fatalf("保存配置失败：%v", err)
	}

	runs := 0
	app.auto.testRunner = func() ([]ResultItem, error) {
		runs++
		return []ResultItem{
			{IP: "1.2.3.4", Port: 443, Colo: "HKG", Speed: 12.5, Delay: 88, E2E: &task.E2EResult{OK: true, Best: 120}},
			{IP: "5.6.7.8", Port: 8443, Colo: "SJC", Speed: 20.1, Delay: 150},
		}, nil
	}
	app.auto.runCycle("manual")

	if runs != 1 {
		t.Fatalf("多个面板应只测速一次，实际测速 %d 次", runs)
	}

	// 推送内容按速度降序，每个面板写入的是同一份列表。
	wantAdd := strings.Join([]string{
		task.FormatPanelLine("5.6.7.8", 8443, task.ColoLabel("SJC"), 20.1),
		task.FormatPanelLine("1.2.3.4", 443, task.ColoLabel("HKG"), 12.5),
	}, "\n") + "\n"
	for name, fp := range map[string]*fakePanel{"a": okA, "b": okB} {
		pushes, add := fp.snapshot()
		if pushes != 1 {
			t.Errorf("面板 %s 应推送 1 次，实际 %d 次", name, pushes)
		}
		if add != wantAdd {
			t.Errorf("面板 %s 写入内容不符合预期：\n%s", name, add)
		}
		if !strings.Contains(add, "5.6.7.8:8443#") || !strings.Contains(add, "1.2.3.4:443#") {
			t.Errorf("面板 %s 没有拿到完整的优选 IP：%s", name, add)
		}
	}
	if pushes, add := badAuth.snapshot(); pushes != 0 || add != "" {
		t.Errorf("认证失败的面板不应被写入：pushes=%d add=%q", pushes, add)
	}
	if pushes, add := badPush.snapshot(); pushes != 0 || add != "" {
		t.Errorf("写入失败的面板不应留下内容：pushes=%d add=%q", pushes, add)
	}

	st := app.auto.Status()
	if st.LastStatus != "partial" {
		t.Fatalf("两个成功两个失败，整轮状态应为 partial，实际 %q（error=%q）", st.LastStatus, st.LastError)
	}
	if !strings.Contains(st.LastError, "密码错") || !strings.Contains(st.LastError, "写入失败") {
		t.Errorf("整轮错误摘要应包含失败面板名称：%q", st.LastError)
	}
	if strings.Contains(st.LastError, "家里") || strings.Contains(st.LastError, "公司") {
		t.Errorf("成功的面板不应出现在错误摘要里：%q", st.LastError)
	}
	if st.LastWarn != "" {
		t.Errorf("没有告警时 lastWarn 应为空，实际 %q", st.LastWarn)
	}

	byID := statusByPanelID(st)
	if s := byID["a"]; s.LastStatus != "success" || s.LastPushedCount != 2 || len(s.LastPushed) != 2 || s.LastError != "" {
		t.Errorf("面板 a 状态异常：%+v", s)
	}
	if s := byID["a"]; len(s.LastPushed) == 2 && s.LastPushed[0].IP != "5.6.7.8" {
		t.Errorf("lastPushed 应按推送顺序记录，实际首条 %q", s.LastPushed[0].IP)
	}
	if s := byID["b"]; s.LastStatus != "success" || s.LastPushedCount != 2 {
		t.Errorf("面板 b 状态异常：%+v", s)
	}
	if s := byID["c"]; s.LastStatus != "error" || !strings.Contains(s.LastError, "面板预检失败") || !strings.Contains(s.LastError, "面板认证失败") {
		t.Errorf("面板 c 应记录预检失败：%+v", s)
	}
	if s := byID["d"]; s.LastStatus != "error" || !strings.Contains(s.LastError, "推送失败") || !strings.Contains(s.LastError, "HTTP 500") {
		t.Errorf("面板 d 应记录推送失败：%+v", s)
	}
	if s := byID["d"]; s.LastPushedCount != 0 || s.LastPushed == nil {
		t.Errorf("失败面板的 lastPushed 应为空数组而不是 null：%+v", s)
	}

	// 明文密码只能出现在密钥文件里，schedule.json 不允许出现。
	rawSchedule, err := os.ReadFile(app.schedulePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"pw-a", "pw-b", "wrong", "pw-d"} {
		if strings.Contains(string(rawSchedule), secret) {
			t.Errorf("schedule.json 泄露了密码 %q", secret)
		}
	}
	var onDisk map[string]json.RawMessage
	if err := json.Unmarshal(rawSchedule, &onDisk); err != nil {
		t.Fatal(err)
	}
	if _, legacy := onDisk["panelUrl"]; legacy {
		t.Error("新格式不应再写顶层 panelUrl 字段")
	}
	var diskPanels []AutoSyncPanel
	if err := json.Unmarshal(onDisk["panels"], &diskPanels); err != nil || len(diskPanels) != 4 {
		t.Fatalf("schedule.json 应保存 4 个面板：%v %+v", err, diskPanels)
	}
	if diskPanels[1].UserAgent != task.DefaultPanelUA {
		t.Errorf("未填 UA 的面板应保存默认 UA，实际 %q", diskPanels[1].UserAgent)
	}
	saved := app.readPanelPasswords()
	if len(saved) != 4 || saved["a"] != "pw-a" || saved["b"] != "pw-b" || saved["c"] != "wrong" || saved["d"] != "pw-d" {
		t.Errorf("密钥文件内容不符合预期：%v", saved)
	}
}

func TestAutoSyncWarnOnlyAffectsWarningPanel(t *testing.T) {
	app := setupAutoSyncEnv(t)
	warnPanel := newFakePanel(t, "pw-warn")
	warnPanel.randomIP = true
	okPanel := newFakePanel(t, "pw-ok")

	cfg := AutoSyncConfig{
		Panels: []AutoSyncPanel{
			{ID: "warn", Name: "随机IP面板", PanelURL: warnPanel.srv.URL},
			{ID: "ok", Name: "正常面板", PanelURL: okPanel.srv.URL},
		},
		Filters: AutoSyncFilters{SpeedTopN: 10},
	}
	if err := app.SaveAutoSync(cfg, map[string]string{"warn": "pw-warn", "ok": "pw-ok"}); err != nil {
		t.Fatal(err)
	}
	app.auto.testRunner = func() ([]ResultItem, error) {
		return []ResultItem{{IP: "1.2.3.4", Port: 443, Colo: "HKG", Speed: 15, Delay: 90}}, nil
	}
	app.auto.runCycle("manual")

	st := app.auto.Status()
	if st.LastStatus != "warn" {
		t.Fatalf("有面板告警时整轮状态应为 warn，实际 %q", st.LastStatus)
	}
	if st.LastError != "" {
		t.Errorf("只是告警没有失败，lastError 应为空：%q", st.LastError)
	}
	if !strings.Contains(st.LastWarn, "随机IP") {
		t.Errorf("整轮 lastWarn 应包含随机IP告警，实际 %q", st.LastWarn)
	}
	byID := statusByPanelID(st)
	if s := byID["warn"]; s.LastStatus != "warn" || !strings.Contains(s.LastWarn, "随机IP") || s.LastPushedCount != 1 {
		t.Errorf("告警面板状态异常：%+v", s)
	}
	if s := byID["ok"]; s.LastStatus != "success" || s.LastWarn != "" || s.LastPushedCount != 1 {
		t.Errorf("正常面板不应被告警污染：%+v", s)
	}
	for name, fp := range map[string]*fakePanel{"warn": warnPanel, "ok": okPanel} {
		if pushes, add := fp.snapshot(); pushes != 1 || !strings.Contains(add, "1.2.3.4:443") {
			t.Errorf("面板 %s 应正常写入优选 IP：pushes=%d add=%q", name, pushes, add)
		}
	}
}

func TestAutoSyncNoMatchSkipsAllPanels(t *testing.T) {
	app := setupAutoSyncEnv(t)
	p1 := newFakePanel(t, "pw-1")
	p2 := newFakePanel(t, "pw-2")
	cfg := AutoSyncConfig{
		Panels: []AutoSyncPanel{
			{ID: "p1", PanelURL: p1.srv.URL},
			{ID: "p2", PanelURL: p2.srv.URL},
		},
		Filters: AutoSyncFilters{SpeedTopN: 10, MinSpeed: 999},
	}
	if err := app.SaveAutoSync(cfg, map[string]string{"p1": "pw-1", "p2": "pw-2"}); err != nil {
		t.Fatal(err)
	}
	app.auto.testRunner = func() ([]ResultItem, error) {
		return []ResultItem{{IP: "1.2.3.4", Port: 443, Colo: "HKG", Speed: 1, Delay: 100}}, nil
	}
	app.auto.runCycle("manual")

	st := app.auto.Status()
	if st.LastStatus != "skipped" || st.LastError != "" {
		t.Fatalf("无达标 IP 时整轮应为 skipped，实际 %q（error=%q）", st.LastStatus, st.LastError)
	}
	if !strings.Contains(st.LastWarn, "没有 IP 满足筛选条件") {
		t.Errorf("应提示无达标 IP，实际 %q", st.LastWarn)
	}
	for _, p := range st.Panels {
		if p.LastStatus != "skipped" || p.LastWarn == "" || p.LastError != "" || p.LastPushedCount != 0 {
			t.Errorf("面板 %s 应为 skipped 并保留空推送记录：%+v", p.ID, p)
		}
		if p.LastPushed == nil {
			t.Errorf("面板 %s 的 lastPushed 应为空数组而不是 null", p.ID)
		}
	}
	for name, fp := range map[string]*fakePanel{"p1": p1, "p2": p2} {
		if pushes, _ := fp.snapshot(); pushes != 0 {
			t.Errorf("无达标 IP 时面板 %s 不应被写入，实际推送 %d 次", name, pushes)
		}
	}
	// 前端直接遍历 panels[].lastPushed，JSON 里必须是 [] 而不是 null。
	raw, _ := json.Marshal(st)
	if !strings.Contains(string(raw), `"lastPushed":[]`) {
		t.Errorf("状态 JSON 应包含空的 lastPushed 数组：%s", raw)
	}
}

func TestAutoSyncLegacyConfigMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CFSTX_CONFIG_DIR", dir)
	legacyCfg := `{
  "enabled": true,
  "dailyTime": "04:30",
  "panelUrl": "https://legacy.example.com/admin",
  "userAgent": "LegacyUA/2.0",
  "filters": {"speedTopN": 5, "maxDelay": 200, "countries": ["HK"], "minSpeed": 1.5}
}`
	if err := os.WriteFile(filepath.Join(dir, "schedule.json"), []byte(legacyCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "panel_secrets.json"), []byte(`{"password":"legacy-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	app := NewApp()
	view := app.GetAutoSyncConfig()
	if !view.Enabled || view.DailyTime != "04:30" {
		t.Errorf("旧配置的开关/时间应保留：%+v", view)
	}
	if view.Filters.SpeedTopN != 5 || view.Filters.MaxDelay != 200 || view.Filters.MinSpeed != 1.5 || len(view.Filters.Countries) != 1 {
		t.Errorf("旧配置的筛选条件应保留：%+v", view.Filters)
	}
	if len(view.Panels) != 1 {
		t.Fatalf("旧版单面板应迁移成 1 个面板，实际 %d 个", len(view.Panels))
	}
	p := view.Panels[0]
	if p.ID != legacyPanelID || p.PanelURL != "https://legacy.example.com/admin" || p.UserAgent != "LegacyUA/2.0" || !p.HasPassword {
		t.Errorf("迁移后的面板字段不符合预期：%+v", p)
	}

	st := app.GetAutoSyncStatus()
	if len(st.Panels) != 1 || st.Panels[0].ID != legacyPanelID || !st.Panels[0].HasPassword || st.Panels[0].LastStatus != "never" {
		t.Errorf("调度器未启动时状态也应按迁移后的配置回显：%+v", st)
	}

	// 保存一次后应写成新格式：顶层不再有 panelUrl，密码按面板 ID 存。
	cfg := AutoSyncConfig{
		Enabled:   view.Enabled,
		DailyTime: view.DailyTime,
		Filters:   view.Filters,
		Panels:    []AutoSyncPanel{{ID: p.ID, Name: "旧面板", PanelURL: p.PanelURL, UserAgent: p.UserAgent}},
	}
	if err := app.SaveAutoSync(cfg, nil); err != nil {
		t.Fatal(err)
	}
	rawSchedule, _ := os.ReadFile(filepath.Join(dir, "schedule.json"))
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawSchedule, &top); err != nil {
		t.Fatal(err)
	}
	if _, legacy := top["panelUrl"]; legacy {
		t.Errorf("迁移保存后不应再有顶层 panelUrl：%s", rawSchedule)
	}
	var panels []AutoSyncPanel
	if err := json.Unmarshal(top["panels"], &panels); err != nil || len(panels) != 1 || panels[0].ID != legacyPanelID {
		t.Errorf("迁移保存后面板列表异常：%v %+v", err, panels)
	}
	rawSecrets, err := os.ReadFile(app.panelSecretsPath())
	if err != nil {
		t.Fatal(err)
	}
	var sf panelSecretsFile
	if err := json.Unmarshal(rawSecrets, &sf); err != nil {
		t.Fatal(err)
	}
	if sf.Password != "" || sf.Passwords[legacyPanelID] != "legacy-secret" {
		t.Errorf("旧密码应迁移到面板 ID 名下：%s", rawSecrets)
	}
	if got := app.readPanelPasswords()[legacyPanelID]; got != "legacy-secret" {
		t.Errorf("读取密码失败，实际 %q", got)
	}

	t.Run("空面板地址不产生面板", func(t *testing.T) {
		emptyDir := t.TempDir()
		t.Setenv("CFSTX_CONFIG_DIR", emptyDir)
		old := `{"enabled":false,"dailyTime":"03:00","panelUrl":"","userAgent":"","filters":{"speedTopN":10}}`
		if err := os.WriteFile(filepath.Join(emptyDir, "schedule.json"), []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		v := NewApp().GetAutoSyncConfig()
		if len(v.Panels) != 0 {
			t.Errorf("旧配置面板地址为空时不应生成面板：%+v", v.Panels)
		}
	})
}

func TestAutoSyncPanelPasswordsFollowPanelIDs(t *testing.T) {
	app := setupAutoSyncEnv(t)
	cfg := AutoSyncConfig{Panels: []AutoSyncPanel{
		{ID: "a", PanelURL: "https://a.example.com"},
		{ID: "b", PanelURL: "https://b.example.com"},
	}}
	if err := app.SaveAutoSync(cfg, map[string]string{"a": "pa", "b": "pb"}); err != nil {
		t.Fatal(err)
	}
	// 留空保持不变；只给 b 新密码；不属于任何面板的 id 不应落盘。
	if err := app.SaveAutoSync(cfg, map[string]string{"a": "", "b": "pb2", "ghost": "ghostpw"}); err != nil {
		t.Fatal(err)
	}
	pw := app.readPanelPasswords()
	if len(pw) != 2 || pw["a"] != "pa" || pw["b"] != "pb2" {
		t.Fatalf("密码更新/保留语义不符合预期：%v", pw)
	}
	if _, ok := pw["ghost"]; ok {
		t.Error("已删除/不存在的面板密码不应保留")
	}
	if view := app.GetAutoSyncConfig(); !view.Panels[0].HasPassword || !view.Panels[1].HasPassword {
		t.Errorf("两个面板都应回显已保存密码：%+v", view.Panels)
	}

	// 删除面板 b 后，它的密码也必须清理。
	cfg.Panels = cfg.Panels[:1]
	if err := app.SaveAutoSync(cfg, nil); err != nil {
		t.Fatal(err)
	}
	pw = app.readPanelPasswords()
	if len(pw) != 1 || pw["a"] != "pa" {
		t.Fatalf("删除面板后应只剩 a 的密码：%v", pw)
	}
	rawSecrets, _ := os.ReadFile(app.panelSecretsPath())
	if strings.Contains(string(rawSecrets), "pb2") || strings.Contains(string(rawSecrets), "ghostpw") {
		t.Errorf("密钥文件残留了已删除面板的密码：%s", rawSecrets)
	}
	rawSchedule, _ := os.ReadFile(app.schedulePath())
	for _, secret := range []string{"pa", "pb2", "ghostpw"} {
		if strings.Contains(string(rawSchedule), `"`+secret+`"`) {
			t.Errorf("schedule.json 不应包含密码 %q", secret)
		}
	}

	// 清空自动同步会移除全部面板与密码文件。
	if err := app.ClearAutoSync(); err != nil {
		t.Fatal(err)
	}
	if view := app.GetAutoSyncConfig(); len(view.Panels) != 0 || view.Enabled {
		t.Errorf("清空后面板列表应为空：%+v", view)
	}
	if _, err := os.Stat(app.panelSecretsPath()); !os.IsNotExist(err) {
		t.Errorf("清空后密钥文件应被删除，stat err=%v", err)
	}
}

func TestNormalizeAutoSyncPanels(t *testing.T) {
	in := AutoSyncConfig{Panels: []AutoSyncPanel{
		{ID: "", PanelURL: " https://one.example.com "},
		{ID: "dup", PanelURL: "https://two.example.com", UserAgent: " MyUA "},
		{ID: "dup", PanelURL: "https://three.example.com"},
		{ID: "bad id!", PanelURL: "https://four.example.com"},
		{ID: "empty", PanelURL: "   "},
	}}
	got := normalizeAutoSyncConfig(in)
	if len(got.Panels) != 4 {
		t.Fatalf("空地址面板应被丢弃，预期 4 个，实际 %d 个", len(got.Panels))
	}
	seen := map[string]bool{}
	for i, p := range got.Panels {
		if p.ID == "" || !validPanelID(p.ID) {
			t.Errorf("面板 %d 的 ID 非法：%q", i, p.ID)
		}
		if seen[p.ID] {
			t.Errorf("面板 ID 重复：%q", p.ID)
		}
		seen[p.ID] = true
		if p.PanelURL == "" || strings.TrimSpace(p.PanelURL) != p.PanelURL {
			t.Errorf("面板 %d 地址未规范化：%q", i, p.PanelURL)
		}
		if p.UserAgent == "" {
			t.Errorf("面板 %d 缺少默认 UA", i)
		}
	}
	if got.Panels[0].UserAgent != task.DefaultPanelUA {
		t.Errorf("空 UA 应补默认值，实际 %q", got.Panels[0].UserAgent)
	}
	if got.Panels[1].ID != "dup" || got.Panels[1].UserAgent != "MyUA" {
		t.Errorf("合法 ID 与自定义 UA 应保留：%+v", got.Panels[1])
	}
	if got.Panels[2].ID == "dup" {
		t.Error("重复 ID 应重新生成")
	}
}

func TestAutoSyncAPIMultiPanelRoundTrip(t *testing.T) {
	app := setupAutoSyncEnv(t)
	fp := newFakePanel(t, "api-pw")
	h := NewAPI(app, app.hub, fstest.MapFS{}).Routes()

	payload, _ := json.Marshal(map[string]any{
		"config": AutoSyncConfig{
			DailyTime: "05:15",
			Panels:    []AutoSyncPanel{{ID: "p1", Name: "主面板", PanelURL: fp.srv.URL}},
			Filters:   AutoSyncFilters{SpeedTopN: 3},
		},
		"passwords": map[string]string{"p1": "api-pw"},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/autosync/config", bytes.NewReader(payload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存配置应返回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "api-pw") {
		t.Error("保存接口的响应不应回显明文密码")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autosync/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("读取配置应返回 200，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "api-pw") {
		t.Errorf("配置接口不应返回明文密码：%s", rec.Body.String())
	}
	var view AutoSyncConfigView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Panels) != 1 || view.Panels[0].ID != "p1" || view.Panels[0].Name != "主面板" || !view.Panels[0].HasPassword {
		t.Errorf("配置视图不正确：%+v", view)
	}
	if view.Panels[0].UserAgent != task.DefaultPanelUA {
		t.Errorf("未填 UA 应回显默认 UA：%+v", view.Panels[0])
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autosync/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("读取状态应返回 200，实际 %d", rec.Code)
	}
	var st AutoSyncStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Panels) != 1 || st.Panels[0].ID != "p1" || !st.Panels[0].HasPassword || st.Panels[0].LastStatus != "never" {
		t.Errorf("状态视图不正确：%+v", st)
	}

	// 只带 panelId 测试连接：地址、UA、密码都应回退到该面板已保存的值。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/autosync/test-panel", strings.NewReader(`{"panelId":"p1"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("按 panelId 测试连接应成功，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var testRes struct {
		OK        bool                `json:"ok"`
		Readiness task.PanelReadiness `json:"readiness"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &testRes); err != nil {
		t.Fatal(err)
	}
	if !testRes.OK || testRes.Readiness.Warnings != nil {
		t.Errorf("面板预检应无告警：%+v", testRes)
	}

	// 按 id 取回单个面板密码，方便界面按需回填。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/autosync/reveal", strings.NewReader(`{"id":"p1"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "api-pw") {
		t.Errorf("按 id reveal 应返回对应面板密码，实际 %d：%s", rec.Code, rec.Body.String())
	}
}
