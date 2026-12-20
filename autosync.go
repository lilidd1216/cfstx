package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gitee.com/liliaic/cfstx/task"
)

// maxAutoSyncPush 是单次推送给每个面板的硬上限，避免把面板写爆。
const maxAutoSyncPush = 200

// autoSyncRequestTimeout 是单个面板单次请求（预检 / 推送）的超时。
const autoSyncRequestTimeout = 30 * time.Second

// autoSyncPanelConcurrency 是同时访问面板的上限，面板较多时分批进行。
const autoSyncPanelConcurrency = 8

// legacyPanelID 是旧版单面板配置迁移后使用的固定 ID，也用于承接旧密码文件。
const legacyPanelID = "default"

// AutoSyncFilters 是推送前的二次筛选条件，多个条件可同时生效。
// 语义：地区 → 速度下限 → 延迟上限 → 按速度降序取前 N。
type AutoSyncFilters struct {
	SpeedTopN int      `json:"speedTopN"` // 按下载速度取前 N，0=不截断
	MaxDelay  int      `json:"maxDelay"`  // 延迟上限 ms，0=不限
	Countries []string `json:"countries"` // 国家/地区代码，空=不过滤
	MinSpeed  float64  `json:"minSpeed"`  // 下载速度下限 MB/s，0=不限
}

// AutoSyncPanel 是单个 edgetunnel 面板的配置（不含密码）。
// 密码按面板 ID 单独存在 panel_secrets.json，绝不写进 schedule.json。
type AutoSyncPanel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PanelURL  string `json:"panelUrl"`
	UserAgent string `json:"userAgent"`
}

// AutoSyncConfig 是自动同步的持久化配置。全局只有一套定时与筛选条件，
// 每次测速完成后把同一批 IP 推送到 Panels 里的每个面板。
type AutoSyncConfig struct {
	Enabled   bool            `json:"enabled"`
	DailyTime string          `json:"dailyTime"` // 每天运行时刻，格式 HH:MM（本地时间）
	Panels    []AutoSyncPanel `json:"panels"`
	Filters   AutoSyncFilters `json:"filters"`
}

// autoSyncConfigOnDisk 是 schedule.json 的读取结构，兼容旧版单面板字段。
// PanelURL / UserAgent 只用于迁移读取，新格式写盘时不会再出现这两个顶层字段。
type autoSyncConfigOnDisk struct {
	Enabled   bool            `json:"enabled"`
	DailyTime string          `json:"dailyTime"`
	Panels    []AutoSyncPanel `json:"panels"`
	Filters   AutoSyncFilters `json:"filters"`
	PanelURL  *string         `json:"panelUrl"`
	UserAgent *string         `json:"userAgent"`
}

// AutoSyncPanelView 是返回给前端的单面板配置，只回显是否已保存密码。
type AutoSyncPanelView struct {
	AutoSyncPanel
	HasPassword bool `json:"hasPassword"`
}

// AutoSyncConfigView 是返回给前端的配置视图，不含任何明文密码。
type AutoSyncConfigView struct {
	Enabled   bool                `json:"enabled"`
	DailyTime string              `json:"dailyTime"`
	Filters   AutoSyncFilters     `json:"filters"`
	Panels    []AutoSyncPanelView `json:"panels"`
}

// AutoSyncPushItem 是推送列表中的一条记录。
type AutoSyncPushItem struct {
	IP    string  `json:"ip"`
	Port  int     `json:"port"`
	Colo  string  `json:"colo"`
	Speed float64 `json:"speed"`
	Delay float64 `json:"delay"`
}

// AutoSyncPanelStatus 是单个面板最近一次同步的结果。
type AutoSyncPanelStatus struct {
	ID              string             `json:"id"`
	Name            string             `json:"name"`
	PanelURL        string             `json:"panelUrl"`
	HasPassword     bool               `json:"hasPassword"`
	LastRun         string             `json:"lastRun"`
	LastStatus      string             `json:"lastStatus"`
	LastError       string             `json:"lastError"`
	LastWarn        string             `json:"lastWarn"`
	LastPushedCount int                `json:"lastPushedCount"`
	LastPushed      []AutoSyncPushItem `json:"lastPushed"`
}

// AutoSyncStatus 是调度器运行状态快照：顶层是整轮状态，Panels 是各面板明细。
type AutoSyncStatus struct {
	Enabled    bool                  `json:"enabled"`
	Running    bool                  `json:"running"`
	DailyTime  string                `json:"dailyTime"`
	NextRun    string                `json:"nextRun"`
	LastRun    string                `json:"lastRun"`
	LastStatus string                `json:"lastStatus"`
	LastError  string                `json:"lastError"`
	LastWarn   string                `json:"lastWarn"`
	Panels     []AutoSyncPanelStatus `json:"panels"`
}

// SelectionReport 记录一次筛选各阶段的数量，便于界面展示与排查。
type SelectionReport struct {
	Input         int      `json:"input"`
	AfterCountry  int      `json:"afterCountry"`
	AfterMinSpeed int      `json:"afterMinSpeed"`
	AfterMaxDelay int      `json:"afterMaxDelay"`
	Selected      int      `json:"selected"`
	Warnings      []string `json:"warnings"`
}

// panelRunState 是单个面板的运行态（只在内存里，重启后重置）。
type panelRunState struct {
	lastRun    time.Time
	lastStatus string
	lastError  string
	lastWarn   string
	lastPushed []AutoSyncPushItem
}

// AutoScheduler 是自动同步的定时调度器，跑在 GUI 进程内。
type AutoScheduler struct {
	app *App

	mu          sync.Mutex
	cfg         AutoSyncConfig
	passwords   map[string]string
	enabled     bool
	running     bool
	started     bool
	nextRun     time.Time
	lastRun     time.Time
	lastStatus  string
	lastError   string
	lastWarn    string
	panelStates map[string]*panelRunState

	// testRunner 仅用于测试替换真实测速，生产环境为 nil。
	testRunner func() ([]ResultItem, error)

	wake chan struct{}
	stop chan struct{}
}

func NewAutoScheduler(app *App) *AutoScheduler {
	return &AutoScheduler{
		app:         app,
		lastStatus:  "never",
		panelStates: make(map[string]*panelRunState),
	}
}

// Start 读取持久化配置并启动调度循环。
func (s *AutoScheduler) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true

	cfg, err := loadAutoSyncConfig(s.app.schedulePath())
	if err != nil {
		cfg = normalizeAutoSyncConfig(defaultAutoSyncConfig())
	}
	s.cfg = cfg
	s.enabled = cfg.Enabled
	s.passwords = s.app.readPanelPasswords()
	if cfg.Enabled {
		s.nextRun = nextRunFrom(time.Now(), cfg)
	}
	s.wake = make(chan struct{}, 1)
	s.stop = make(chan struct{})
	s.mu.Unlock()

	go s.loop()
}

// Stop 停止调度循环。正在执行的测速由 App.Shutdown 里的 task.Cancel 负责打断。
func (s *AutoScheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	stop := s.stop
	s.mu.Unlock()
	if stop != nil {
		close(stop)
	}
}

func (s *AutoScheduler) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

// Apply 应用新配置与全部面板密码，并唤醒调度循环重新计算下次运行时间。
func (s *AutoScheduler) Apply(cfg AutoSyncConfig, passwords map[string]string) {
	s.mu.Lock()
	s.cfg = cfg
	s.enabled = cfg.Enabled
	s.passwords = clonePasswords(passwords)
	if cfg.Enabled {
		s.nextRun = nextRunFrom(time.Now(), cfg)
	} else {
		s.nextRun = time.Time{}
	}
	wake := s.wake
	s.mu.Unlock()

	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func clonePasswords(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for id, pw := range in {
		if id != "" && pw != "" {
			out[id] = pw
		}
	}
	return out
}

// RunNow 立即异步执行一次同步。
func (s *AutoScheduler) RunNow() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return fmt.Errorf("自动同步正在运行中")
	}
	if len(s.cfg.Panels) == 0 {
		s.mu.Unlock()
		return fmt.Errorf("尚未配置面板")
	}
	hasPassword := false
	for _, p := range s.cfg.Panels {
		if s.passwords[p.ID] != "" {
			hasPassword = true
			break
		}
	}
	if !hasPassword {
		s.mu.Unlock()
		return fmt.Errorf("尚未设置面板密码")
	}
	s.mu.Unlock()

	go s.runCycle("manual")
	return nil
}

// Status 返回当前状态快照。
func (s *AutoScheduler) Status() AutoSyncStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := AutoSyncStatus{
		Enabled:    s.enabled,
		Running:    s.running,
		DailyTime:  s.cfg.DailyTime,
		LastStatus: s.lastStatus,
		LastError:  s.lastError,
		LastWarn:   s.lastWarn,
		Panels:     make([]AutoSyncPanelStatus, 0, len(s.cfg.Panels)),
	}
	if !s.nextRun.IsZero() {
		st.NextRun = s.nextRun.Format(time.RFC3339)
	}
	if !s.lastRun.IsZero() {
		st.LastRun = s.lastRun.Format(time.RFC3339)
	}
	for _, p := range s.cfg.Panels {
		ps := AutoSyncPanelStatus{
			ID:          p.ID,
			Name:        p.Name,
			PanelURL:    p.PanelURL,
			HasPassword: s.passwords[p.ID] != "",
			LastStatus:  "never",
			LastPushed:  []AutoSyncPushItem{},
		}
		if rs := s.panelStates[p.ID]; rs != nil {
			if rs.lastStatus != "" {
				ps.LastStatus = rs.lastStatus
			}
			ps.LastError = rs.lastError
			ps.LastWarn = rs.lastWarn
			if !rs.lastRun.IsZero() {
				ps.LastRun = rs.lastRun.Format(time.RFC3339)
			}
			if len(rs.lastPushed) > 0 {
				ps.LastPushed = append(make([]AutoSyncPushItem, 0, len(rs.lastPushed)), rs.lastPushed...)
			}
			ps.LastPushedCount = len(rs.lastPushed)
		}
		st.Panels = append(st.Panels, ps)
	}
	return st
}

func (s *AutoScheduler) panelStateLocked(id string) *panelRunState {
	st := s.panelStates[id]
	if st == nil {
		st = &panelRunState{lastStatus: "never"}
		s.panelStates[id] = st
	}
	return st
}

func (s *AutoScheduler) loop() {
	for {
		s.mu.Lock()
		enabled := s.enabled
		next := s.nextRun
		stopCh := s.stop
		wake := s.wake
		s.mu.Unlock()

		if !enabled || next.IsZero() {
			select {
			case <-stopCh:
				return
			case <-wake:
				continue
			}
		}

		delay := time.Until(next)
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			s.runCycle("schedule")
		case <-wake:
			timer.Stop()
		case <-stopCh:
			timer.Stop()
			return
		}
	}
}

// panelSession 是通过预检、可以接收推送的面板会话。
type panelSession struct {
	panel  AutoSyncPanel
	client *task.PanelClient
	warn   string
}

// runCycle 执行一次完整的「预检各面板 → 测速一次 → 筛选一次 → 推送到多个面板」。
func (s *AutoScheduler) runCycle(trigger string) {
	s.mu.Lock()
	if s.running || (!s.enabled && trigger == "schedule") {
		s.mu.Unlock()
		return
	}
	s.running = true
	cfg := s.cfg
	passwords := clonePasswords(s.passwords)
	s.lastStatus = "running"
	s.lastError = ""
	s.lastWarn = ""
	for _, p := range cfg.Panels {
		st := s.panelStateLocked(p.ID)
		st.lastStatus = "running"
		st.lastError = ""
		st.lastWarn = ""
	}
	s.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("内部错误：%v", r)
			s.markPanels(s.panelsWithStatus(cfg.Panels, "running"), "error", msg, "")
			s.finishCycle("error", msg, "", cfg.Panels)
		}
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	s.app.emit("autosync:started", map[string]any{
		"time":    time.Now().Format("15:04:05"),
		"trigger": trigger,
		"panels":  len(cfg.Panels),
	})

	if len(cfg.Panels) == 0 {
		s.finishCycle("error", "尚未配置面板", "", cfg.Panels)
		return
	}

	// 1. 并发预检各面板：某个面板失败只记在它自己头上，不拖累其他面板。
	sessions := s.preflightPanels(cfg.Panels, passwords)
	if len(sessions) == 0 {
		_, failMsg := s.describeFailures(cfg.Panels)
		s.finishCycle("error", failMsg, "", cfg.Panels)
		return
	}
	readyPanels := make([]AutoSyncPanel, 0, len(sessions))
	for _, ps := range sessions {
		readyPanels = append(readyPanels, ps.panel)
	}

	// 2. 只测速一次，所有面板共用同一份结果（与手动测速共用互斥）。
	results, err := s.runSpeedTest()
	if err != nil {
		if err == task.ErrCancelled {
			s.markPanels(readyPanels, "skipped", "", "测速已取消，本轮未推送")
			s.finishCycle("canceled", "", "", cfg.Panels)
			return
		}
		s.markPanels(readyPanels, "skipped", "", "本轮测速未完成，未推送")
		errMsg := err.Error()
		if _, failMsg := s.describeFailures(cfg.Panels); failMsg != "" {
			errMsg += "；" + failMsg
		}
		s.finishCycle("error", errMsg, "", cfg.Panels)
		return
	}

	// 3. 多条件筛选一次
	selected, report := selectAutoSyncResults(results, cfg.Filters)
	s.app.emit("autosync:filtered", map[string]any{
		"input":         report.Input,
		"afterCountry":  report.AfterCountry,
		"afterMinSpeed": report.AfterMinSpeed,
		"afterMaxDelay": report.AfterMaxDelay,
		"selected":      report.Selected,
		"warnings":      report.Warnings,
	})
	if len(selected) == 0 {
		msg := "本次没有 IP 满足筛选条件，已保留面板上一批 IP"
		if len(results) == 0 {
			msg = "本次测速没有产生结果，已保留面板上一批 IP"
		}
		s.markPanels(readyPanels, "skipped", "", msg)
		if _, failMsg := s.describeFailures(cfg.Panels); failMsg != "" {
			s.finishCycle("error", failMsg, msg, cfg.Panels)
			return
		}
		s.finishCycle("skipped", "", msg, cfg.Panels)
		return
	}

	// 4. 把同一份 IP 列表并发推送到每个预检通过的面板，各自独立计结果。
	lines := make([]string, 0, len(selected))
	items := make([]AutoSyncPushItem, 0, len(selected))
	for _, r := range selected {
		lines = append(lines, task.FormatPanelLine(r.IP, r.Port, task.ColoLabel(r.Colo), r.Speed))
		items = append(items, AutoSyncPushItem{
			IP: r.IP, Port: r.Port, Colo: r.Colo, Speed: r.Speed, Delay: r.Delay,
		})
	}
	text := strings.Join(lines, "\n")

	var wg sync.WaitGroup
	sem := make(chan struct{}, autoSyncPanelConcurrency)
	for _, session := range sessions {
		session := session
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			ctx, cancel := context.WithTimeout(context.Background(), autoSyncRequestTimeout)
			err := session.client.PushADD(ctx, text)
			cancel()
			if err != nil {
				s.setPanelResult(session.panel, "error", "推送失败："+err.Error(), "", nil)
				return
			}
			status := "success"
			if session.warn != "" {
				status = "warn"
			}
			pushed := append(make([]AutoSyncPushItem, 0, len(items)), items...)
			s.setPanelResult(session.panel, status, "", session.warn, pushed)
		}()
	}
	wg.Wait()

	// 5. 汇总整轮结果：全成功 / 有告警 / 部分失败 / 全部失败
	failed, failMsg := s.describeFailures(cfg.Panels)
	warnMsg := strings.Join(s.collectWarns(cfg.Panels), "；")
	switch {
	case failed == len(cfg.Panels):
		s.finishCycle("error", failMsg, warnMsg, cfg.Panels)
	case failed > 0:
		s.finishCycle("partial", failMsg, warnMsg, cfg.Panels)
	case warnMsg != "":
		s.finishCycle("warn", "", warnMsg, cfg.Panels)
	default:
		s.finishCycle("success", "", "", cfg.Panels)
	}
}

// runSpeedTest 是测速入口，测试时可通过 testRunner 替换。
func (s *AutoScheduler) runSpeedTest() ([]ResultItem, error) {
	if s.testRunner != nil {
		return s.testRunner()
	}
	return s.app.runAutoTest(s.app.GetConfig())
}

// preflightPanels 并发登录并检查每个面板，失败的立即记为 error。
func (s *AutoScheduler) preflightPanels(panels []AutoSyncPanel, passwords map[string]string) []panelSession {
	results := make([]*panelSession, len(panels))
	var wg sync.WaitGroup
	sem := make(chan struct{}, autoSyncPanelConcurrency)

	for i, p := range panels {
		i, p := i, p
		pw := passwords[p.ID]
		if pw == "" {
			s.setPanelResult(p, "error", "尚未设置面板密码", "", nil)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			client, err := task.NewPanelClient(p.PanelURL, p.UserAgent)
			if err != nil {
				s.setPanelResult(p, "error", err.Error(), "", nil)
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), autoSyncRequestTimeout)
			ready, err := client.Preflight(ctx, pw)
			cancel()
			if err != nil {
				s.setPanelResult(p, "error", "面板预检失败："+err.Error(), "", nil)
				return
			}
			// client 已经带上登录得到的 cookie，推送时直接复用。
			results[i] = &panelSession{panel: p, client: client, warn: strings.Join(ready.Warnings, "；")}
		}()
	}
	wg.Wait()

	sessions := make([]panelSession, 0, len(panels))
	for _, r := range results {
		if r != nil {
			sessions = append(sessions, *r)
		}
	}
	return sessions
}

// setPanelResult 记录单个面板的最终结果并广播事件。
func (s *AutoScheduler) setPanelResult(p AutoSyncPanel, status, errMsg, warn string, pushed []AutoSyncPushItem) {
	s.mu.Lock()
	st := s.panelStateLocked(p.ID)
	st.lastRun = time.Now()
	st.lastStatus = status
	st.lastError = errMsg
	st.lastWarn = warn
	if pushed != nil {
		st.lastPushed = pushed
	}
	count := len(st.lastPushed)
	s.mu.Unlock()

	s.app.emit("autosync:panel", map[string]any{
		"panelId":  p.ID,
		"name":     p.Name,
		"panelUrl": p.PanelURL,
		"status":   status,
		"error":    errMsg,
		"warn":     warn,
		"pushed":   count,
	})
}

func (s *AutoScheduler) markPanels(panels []AutoSyncPanel, status, errMsg, warn string) {
	for _, p := range panels {
		s.setPanelResult(p, status, errMsg, warn, nil)
	}
}

// panelsWithStatus 返回当前处于指定状态的面板快照（用于异常兜底）。
func (s *AutoScheduler) panelsWithStatus(panels []AutoSyncPanel, status string) []AutoSyncPanel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AutoSyncPanel, 0)
	for _, p := range panels {
		if rs := s.panelStates[p.ID]; rs != nil && rs.lastStatus == status {
			out = append(out, p)
		}
	}
	return out
}

// describeFailures 汇总状态为 error 的面板及原因。
func (s *AutoScheduler) describeFailures(panels []AutoSyncPanel) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	parts := make([]string, 0)
	firstErr := ""
	for i, p := range panels {
		rs := s.panelStates[p.ID]
		if rs == nil || rs.lastStatus != "error" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s（%s）", panelLabel(p, i), rs.lastError))
		if firstErr == "" {
			firstErr = rs.lastError
		}
	}
	if len(parts) == 0 {
		return 0, ""
	}
	if len(panels) == 1 {
		return 1, firstErr
	}
	return len(parts), fmt.Sprintf("%d 个面板失败：%s", len(parts), strings.Join(parts, "；"))
}

// collectWarns 收集本轮有告警面板的提示并去重。
func (s *AutoScheduler) collectWarns(panels []AutoSyncPanel) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, p := range panels {
		rs := s.panelStates[p.ID]
		if rs == nil || rs.lastStatus != "warn" || rs.lastWarn == "" || seen[rs.lastWarn] {
			continue
		}
		seen[rs.lastWarn] = true
		out = append(out, rs.lastWarn)
	}
	return out
}

// panelLabel 生成用于错误汇总的面板名称：优先自定义名称，其次域名。
func panelLabel(p AutoSyncPanel, idx int) string {
	if p.Name != "" {
		return p.Name
	}
	if u, err := url.Parse(p.PanelURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	if p.PanelURL != "" {
		return p.PanelURL
	}
	return fmt.Sprintf("面板 %d", idx+1)
}

// finishCycle 记录整轮结果并发出结束事件。
func (s *AutoScheduler) finishCycle(status, errMsg, warn string, panels []AutoSyncPanel) {
	now := time.Now()

	s.mu.Lock()
	s.lastRun = now
	s.lastStatus = status
	s.lastError = errMsg
	s.lastWarn = warn
	if s.enabled {
		s.nextRun = nextRunFrom(now, s.cfg)
	}
	next := s.nextRun
	succeeded, failed := 0, 0
	for _, p := range panels {
		rs := s.panelStates[p.ID]
		if rs == nil {
			continue
		}
		switch rs.lastStatus {
		case "success", "warn":
			succeeded++
		case "error":
			failed++
		}
	}
	s.mu.Unlock()

	if errMsg != "" {
		s.app.emit("autosync:error", map[string]any{"message": errMsg})
	}
	if status == "skipped" {
		s.app.emit("autosync:skipped", map[string]any{"reason": "no_match", "message": warn})
	}
	nextStr := ""
	if !next.IsZero() {
		nextStr = next.Format(time.RFC3339)
	}
	s.app.emit("autosync:finished", map[string]any{
		"status":    status,
		"error":     errMsg,
		"warn":      warn,
		"nextRun":   nextStr,
		"panels":    len(panels),
		"succeeded": succeeded,
		"failed":    failed,
	})
}

// runAutoTest 以定时任务模式执行一次测速：不导出 CSV、不写历史。
func (a *App) runAutoTest(cfg Config) ([]ResultItem, error) {
	cfg = normalizeConfig(cfg)
	if err := a.beginTest(cfg); err != nil {
		return nil, err
	}
	return a.runTestWithOptions(cfg, autoTestOptions)
}

// ---------------------------------------------------------------------------
// 筛选
// ---------------------------------------------------------------------------

// selectAutoSyncResults 按多条件筛选优选 IP。
//
// 顺序：国家/地区 → 速度下限 → 延迟上限 → 按下载速度降序取前 N。
// 例：速度下限 15、延迟上限 200、速度 TopN 30 = 速度≥15MB/s 且延迟≤200ms 的最快 30 个。
// 国家筛选采用严格匹配：无法识别地区的 IP 不会被推送。
func selectAutoSyncResults(items []ResultItem, f AutoSyncFilters) ([]ResultItem, SelectionReport) {
	rep := SelectionReport{Input: len(items)}
	if len(items) == 0 {
		rep.Warnings = append(rep.Warnings, "本次测速没有产生结果")
		return nil, rep
	}

	filtered := make([]ResultItem, 0, len(items))
	for _, r := range items {
		if len(f.Countries) > 0 {
			country := task.CountryOfColo(r.Colo)
			if country == "" {
				continue
			}
			matched := false
			for _, code := range f.Countries {
				if strings.EqualFold(country, code) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		filtered = append(filtered, r)
	}
	rep.AfterCountry = len(filtered)

	if f.MinSpeed > 0 {
		speedy := make([]ResultItem, 0, len(filtered))
		for _, r := range filtered {
			if r.Speed >= f.MinSpeed {
				speedy = append(speedy, r)
			}
		}
		filtered = speedy
	}
	rep.AfterMinSpeed = len(filtered)

	if f.MaxDelay > 0 {
		delayOK := make([]ResultItem, 0, len(filtered))
		for _, r := range filtered {
			d := resultDelay(r)
			// 延迟未知（0）视为不达标，避免把没测到延迟的 IP 当成"很快"。
			if d > 0 && d <= float64(f.MaxDelay) {
				delayOK = append(delayOK, r)
			}
		}
		filtered = delayOK
	}
	rep.AfterMaxDelay = len(filtered)

	if len(filtered) == 0 {
		return nil, rep
	}

	// 按下载速度降序；速度相同时按 ip:port 保证可复现。
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].Speed != filtered[j].Speed {
			return filtered[i].Speed > filtered[j].Speed
		}
		return resultKey(filtered[i]) < resultKey(filtered[j])
	})

	selected := filtered
	if f.SpeedTopN > 0 && f.SpeedTopN < len(selected) {
		selected = selected[:f.SpeedTopN]
	}
	if len(selected) > maxAutoSyncPush {
		selected = selected[:maxAutoSyncPush]
	}
	rep.Selected = len(selected)
	return selected, rep
}

func resultKey(r ResultItem) string {
	return fmt.Sprintf("%s:%d", r.IP, r.Port)
}

// resultDelay 优先使用端到端真实延迟，没有时退回 L1 延迟。
func resultDelay(r ResultItem) float64 {
	if r.E2E != nil && r.E2E.OK && r.E2E.Best > 0 {
		return r.E2E.Best
	}
	return r.Delay
}

// ---------------------------------------------------------------------------
// 配置持久化
// ---------------------------------------------------------------------------

func defaultAutoSyncConfig() AutoSyncConfig {
	return AutoSyncConfig{
		DailyTime: "03:00",
		Panels:    []AutoSyncPanel{},
		Filters:   AutoSyncFilters{SpeedTopN: 10},
	}
}

func normalizeAutoSyncConfig(c AutoSyncConfig) AutoSyncConfig {
	c.DailyTime = normalizeDailyTime(c.DailyTime)
	if c.Filters.SpeedTopN < 0 {
		c.Filters.SpeedTopN = 0
	}
	if c.Filters.SpeedTopN > maxAutoSyncPush {
		c.Filters.SpeedTopN = maxAutoSyncPush
	}
	if c.Filters.MaxDelay < 0 {
		c.Filters.MaxDelay = 0
	}
	if c.Filters.MinSpeed < 0 {
		c.Filters.MinSpeed = 0
	}
	c.Filters.Countries = task.NormalizeCountryFilter(c.Filters.Countries)

	// 面板列表：丢掉没有地址的空行，补齐 ID 与默认 UA。
	panels := make([]AutoSyncPanel, 0, len(c.Panels))
	seen := make(map[string]bool, len(c.Panels))
	for _, p := range c.Panels {
		p.ID = strings.TrimSpace(p.ID)
		p.Name = strings.TrimSpace(p.Name)
		p.PanelURL = strings.TrimSpace(p.PanelURL)
		p.UserAgent = strings.TrimSpace(p.UserAgent)
		if p.PanelURL == "" {
			continue
		}
		if !validPanelID(p.ID) || seen[p.ID] {
			p.ID = newPanelID()
		}
		seen[p.ID] = true
		if p.UserAgent == "" {
			p.UserAgent = task.DefaultPanelUA
		}
		panels = append(panels, p)
	}
	c.Panels = panels
	return c
}

// validPanelID 限制面板 ID 的字符集，前端可自带 ID，非法或重复的由服务端重新生成。
func validPanelID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func newPanelID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("p%d", time.Now().UnixNano())
	}
	return "p" + hex.EncodeToString(b[:])
}

// loadAutoSyncConfig 读取 schedule.json，并把旧版单面板配置自动迁移成面板列表。
func loadAutoSyncConfig(path string) (AutoSyncConfig, error) {
	var raw autoSyncConfigOnDisk
	if err := readJSONFile(path, &raw); err != nil {
		return normalizeAutoSyncConfig(defaultAutoSyncConfig()), err
	}
	cfg := AutoSyncConfig{
		Enabled:   raw.Enabled,
		DailyTime: raw.DailyTime,
		Panels:    raw.Panels,
		Filters:   raw.Filters,
	}
	// 旧格式：没有 panels 字段，顶层是 panelUrl / userAgent。
	if raw.Panels == nil && raw.PanelURL != nil {
		cfg.Panels = make([]AutoSyncPanel, 0, 1)
		if u := strings.TrimSpace(*raw.PanelURL); u != "" {
			ua := ""
			if raw.UserAgent != nil {
				ua = *raw.UserAgent
			}
			cfg.Panels = append(cfg.Panels, AutoSyncPanel{ID: legacyPanelID, PanelURL: u, UserAgent: ua})
		}
	}
	return normalizeAutoSyncConfig(cfg), nil
}

// normalizeDailyTime 校验并规范化 HH:MM，非法值回退到凌晨 3 点。
func normalizeDailyTime(s string) string {
	s = strings.TrimSpace(s)
	if t, err := time.Parse("15:04", s); err == nil {
		return t.Format("15:04")
	}
	return "03:00"
}

// nextRunFrom 计算下一次运行时刻：今天该时刻已过则顺延到明天。
func nextRunFrom(now time.Time, cfg AutoSyncConfig) time.Time {
	t, err := time.Parse("15:04", normalizeDailyTime(cfg.DailyTime))
	if err != nil {
		t = time.Date(0, 1, 1, 3, 0, 0, 0, time.UTC)
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// GetAutoSyncConfig 返回脱敏后的配置：每个面板只回显是否已保存密码。
func (a *App) GetAutoSyncConfig() AutoSyncConfigView {
	cfg, _ := loadAutoSyncConfig(a.schedulePath())
	passwords := a.readPanelPasswords()
	view := AutoSyncConfigView{
		Enabled:   cfg.Enabled,
		DailyTime: cfg.DailyTime,
		Filters:   cfg.Filters,
		Panels:    make([]AutoSyncPanelView, 0, len(cfg.Panels)),
	}
	for _, p := range cfg.Panels {
		view.Panels = append(view.Panels, AutoSyncPanelView{
			AutoSyncPanel: p,
			HasPassword:   passwords[p.ID] != "",
		})
	}
	return view
}

// SaveAutoSync 持久化配置与各面板密码。
// passwords 里非空的项覆盖旧密码，留空的项保持不变；已删除面板的密码会一并清理。
func (a *App) SaveAutoSync(cfg AutoSyncConfig, passwords map[string]string) error {
	cfg = normalizeAutoSyncConfig(cfg)
	if err := writeFileJSON0600(a.schedulePath(), cfg); err != nil {
		return err
	}

	cur := a.readPanelPasswords()
	merged := make(map[string]string, len(cfg.Panels))
	for _, p := range cfg.Panels {
		pw := cur[p.ID]
		if v := passwords[p.ID]; v != "" {
			pw = v
		}
		if pw != "" {
			merged[p.ID] = pw
		}
	}
	if len(merged) == 0 {
		if err := os.Remove(a.panelSecretsPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if err := writeFileJSON0600(a.panelSecretsPath(), panelSecretsFile{Passwords: merged}); err != nil {
		return err
	}

	if a.auto != nil {
		a.auto.Apply(cfg, merged)
	}
	return nil
}

// ClearAutoSync 关闭自动同步并清除所有面板与密码。
//
// 不停止调度循环：循环保持运行（enabled=false 时只是等待），
// 这样用户再次启用时无需重启程序。
func (a *App) ClearAutoSync() error {
	cfg := defaultAutoSyncConfig()
	cfg.Enabled = false
	_ = writeFileJSON0600(a.schedulePath(), cfg)
	if err := os.Remove(a.panelSecretsPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	if a.auto != nil {
		a.auto.Apply(cfg, nil)
	}
	return nil
}

// GetAutoSyncStatus 返回带面板明细的调度器快照。
//
// 调度器未启动时（如 -serve 模式）内存状态为空，这时用磁盘配置补齐
// enabled / dailyTime / 面板列表，避免前端显示空状态。
func (a *App) GetAutoSyncStatus() AutoSyncStatus {
	if a.auto != nil && a.auto.isStarted() {
		return a.auto.Status()
	}
	cfg := a.GetAutoSyncConfig()
	st := AutoSyncStatus{
		Enabled:    cfg.Enabled,
		DailyTime:  cfg.DailyTime,
		LastStatus: "never",
		Panels:     make([]AutoSyncPanelStatus, 0, len(cfg.Panels)),
	}
	for _, p := range cfg.Panels {
		st.Panels = append(st.Panels, AutoSyncPanelStatus{
			ID:          p.ID,
			Name:        p.Name,
			PanelURL:    p.PanelURL,
			HasPassword: p.HasPassword,
			LastStatus:  "never",
			LastPushed:  []AutoSyncPushItem{},
		})
	}
	return st
}

// panelSecretsFile 是 panel_secrets.json 的结构。
// Password 是旧版单面板格式，只读兼容；新格式按面板 ID 存 Passwords。
type panelSecretsFile struct {
	Password  string            `json:"password,omitempty"`
	Passwords map[string]string `json:"passwords,omitempty"`
}

// readPanelPasswords 返回「面板 ID → 密码」。旧版单面板密码归到 legacyPanelID 名下。
func (a *App) readPanelPasswords() map[string]string {
	var sf panelSecretsFile
	out := make(map[string]string)
	if err := readJSONFile(a.panelSecretsPath(), &sf); err != nil {
		return out
	}
	for id, pw := range sf.Passwords {
		if id != "" && pw != "" {
			out[id] = pw
		}
	}
	if len(out) == 0 && sf.Password != "" {
		out[legacyPanelID] = sf.Password
	}
	return out
}

// resolveAutoSyncPanel 用已保存的配置补齐界面没填的字段，供测试连接与读取端到端凭据使用。
// 优先按 panelID 匹配；没给 ID 时按地址匹配；两者都没有时退回第一个面板（兼容旧前端）。
func (a *App) resolveAutoSyncPanel(panelID, panelURL, userAgent, password string) (string, string, string) {
	cfg := a.GetAutoSyncConfig()
	passwords := a.readPanelPasswords()
	id := strings.TrimSpace(panelID)
	panelURL = strings.TrimSpace(panelURL)

	var matched *AutoSyncPanelView
	if id != "" {
		for i := range cfg.Panels {
			if cfg.Panels[i].ID == id {
				matched = &cfg.Panels[i]
				break
			}
		}
	}
	if matched == nil && panelURL != "" {
		for i := range cfg.Panels {
			if samePanelURL(cfg.Panels[i].PanelURL, panelURL) {
				matched = &cfg.Panels[i]
				break
			}
		}
	}
	if matched == nil && panelURL == "" && id == "" && len(cfg.Panels) > 0 {
		matched = &cfg.Panels[0]
	}
	if matched != nil {
		if panelURL == "" {
			panelURL = matched.PanelURL
		}
		if strings.TrimSpace(userAgent) == "" {
			userAgent = matched.UserAgent
		}
		if password == "" {
			password = passwords[matched.ID]
		}
	}
	return panelURL, userAgent, password
}

func samePanelURL(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimRight(strings.TrimSpace(s), "/")
		if len(s) >= 6 && strings.EqualFold(s[len(s)-6:], "/admin") {
			s = s[:len(s)-6]
		}
		return strings.ToLower(s)
	}
	return norm(a) != "" && norm(a) == norm(b)
}

func (a *App) schedulePath() string {
	return filepath.Join(configDir(), "schedule.json")
}

func (a *App) panelSecretsPath() string {
	return filepath.Join(configDir(), "panel_secrets.json")
}

// writeFileJSON0600 与 writeFileJSON 相同，但把权限收紧到仅当前用户。
func writeFileJSON0600(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
