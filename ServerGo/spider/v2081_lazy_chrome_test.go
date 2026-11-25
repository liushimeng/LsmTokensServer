package spider

// ==================== v2.0.81 阶段DF：Chrome 按需启动（懒启动）+ 空闲回收单测 ====================
//
// 覆盖（不依赖真实 Chrome，CI 默认执行；真实 Chrome 的端到端生命周期见
// spider_cdp_integration_test.go 的 TestSpiderEngineLazyChromeLifecycle）：
//   1) Start() 不再拉起 Chrome（服务启动后没有爬虫任务 → 系统里没有爬虫 Chrome 进程）
//   2) 首个需要浏览器的路径（waitReady / dispatchCDPAction）触发按需拉起；拉起失败回滚到 idle
//   3) 引擎未启动时 ensureBrowser 明确报错
//   4) restart_browser 在 Chrome 未启动时等价于按需启动（不报 "engine not running"）
//   5) 空闲回收判定：在途任务 > 0 / 未拉起 / 禁用 / 未到阈值 均不回收
//   6) 任务活跃度登记（beginTask / endTask）
//   7) /healthz 生产 handler：idle 上报 200、down 返回 503、引擎持锁时不阻塞（busy）
//   8) chromedp 上下文取消幂等：同一代上下文重复取消不阻塞（否则持 e.mu 死锁）
//   9) 健康检查重启前复核 pid：探测期间 Chrome 已被别的路径换掉时不误杀新进程
//  10) 拉起 / 终止 Chrome 不会关掉本进程 fd 0（os.NewFile(0) finalizer 回归）

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"

	"github.com/chromedp/chromedp"
)

// lazyChromeTestEnv 隔离的懒启动测试环境：
//   - config.G 替换为指向「假 Chrome」的临时配置（CDP 端口为空闲端口，绝不触碰生产 9222）；
//   - 假 Chrome 是一个 shell 脚本：把每次调用的参数追加到 launch.log，之后 sleep（永不开放
//     CDP 端口），用于断言「何时发生了拉起」而不需要真实浏览器。
type lazyChromeTestEnv struct {
	t       *testing.T
	engine  *SpiderEngine
	marker  string
	origCfg *config.LsmTokensServerConfig
}

func newLazyChromeTestEnv(t *testing.T) *lazyChromeTestEnv {
	t.Helper()

	// 选一个当前空闲的端口作为测试 CDP 端口（killChrome 会按该端口兜底清理，必须与生产隔离）
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	dir := t.TempDir()
	marker := filepath.Join(dir, "launch.log")
	fakeChrome := filepath.Join(dir, "fake-chrome")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> \"" + marker + "\"\n" +
		"case \"$1\" in\n" +
		"  --version) echo 'Google Chrome 126.0.6478.126'; exit 0 ;;\n" +
		"esac\n" +
		"exec sleep 60\n"
	if err := os.WriteFile(fakeChrome, []byte(script), 0755); err != nil {
		t.Fatalf("write fake chrome: %v", err)
	}

	env := &lazyChromeTestEnv{
		t:       t,
		engine:  GetSpiderEngine(),
		marker:  marker,
		origCfg: config.G,
	}
	// 健康检查 tick 设为 1 小时：本文件的单测不依赖 healthCheckLoop 周期
	config.G = &config.LsmTokensServerConfig{
		SpiderCDPPort:            port,
		SpiderChromePath:         fakeChrome,
		SpiderChromeUserDataDir:  filepath.Join(dir, "profile"),
		SpiderCDPHealthCheckSec:  3600,
		SpiderCDPStartTimeoutSec: 1, // 假 Chrome 永不就绪 → 1s 后判失败，单测更快
		SpiderMaxConcurrency:     4,
		SpiderIdleShutdownSec:    config.DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC,
	}

	env.engine.mu.Lock()
	origRunning := env.engine.isRunning
	env.engine.mu.Unlock()
	t.Cleanup(func() {
		// 先停引擎（取消 healthCheckLoop / orphanChromeCleanupLoop、清理假进程），再恢复配置
		env.engine.Stop()
		env.engine.mu.Lock()
		env.engine.isRunning = origRunning
		env.engine.chromePath = ""
		env.engine.mu.Unlock()
		config.G = env.origCfg
	})
	return env
}

// launchCount 假 Chrome 被以「启动参数」调用的次数（--version 探测不计入）
func (e *lazyChromeTestEnv) launchCount() int {
	data, err := os.ReadFile(e.marker)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "--headless=new") {
			n++
		}
	}
	return n
}

// TestLazyChrome_StartDoesNotLaunchChrome Start() 不拉起 Chrome；首个任务路径按需拉起
func TestLazyChrome_StartDoesNotLaunchChrome(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine

	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	if !engine.isRunning {
		t.Fatal("engine should be running after Start()")
	}
	if got := engine.ChromeState(); got != ChromeStateIdle {
		t.Fatalf("ChromeState after Start() = %q, want %q (Start must not launch Chrome)", got, ChromeStateIdle)
	}
	if n := env.launchCount(); n != 0 {
		t.Fatalf("Start() must not launch Chrome, but fake chrome was invoked %d time(s)", n)
	}
	// 未拉起 → 不满足空闲回收条件，也不会借此把 Chrome 拉起来
	engine.lastActivityUnixNano.Store(time.Now().Add(-time.Hour).UnixNano())
	if engine.releaseChromeIfIdle() {
		t.Fatal("releaseChromeIfIdle must be no-op when Chrome was never launched")
	}
	if n := env.launchCount(); n != 0 {
		t.Fatalf("idle check must not launch Chrome, got %d invocation(s)", n)
	}

	// waitReady 是 crawlWebDataCDP* / attachCDPContext 的统一入口 → 必须触发按需拉起。
	// 假 Chrome 永不开放 CDP 端口：应返回明确的「未就绪」错误，而不是旧版的
	// "spider engine not running"（引擎明明在跑，只是 Chrome 尚未启动）。
	err := engine.waitReady(time.Second)
	if err == nil {
		t.Fatal("expected error: fake chrome never opens the CDP port")
	}
	if strings.Contains(err.Error(), "spider engine not running") {
		t.Fatalf("lazy engine is running; got misleading error: %v", err)
	}
	if !strings.Contains(err.Error(), "chrome not ready") {
		t.Fatalf("expected 'chrome not ready' error, got: %v", err)
	}
	if n := env.launchCount(); n != 1 {
		t.Fatalf("waitReady should trigger exactly one on-demand launch, got %d", n)
	}
	// 拉起失败 → 回滚到「未启动」，不留孤儿进程 / 僵尸 chromeCmd
	if got := engine.ChromeState(); got != ChromeStateIdle {
		t.Fatalf("ChromeState after failed launch = %q, want %q (rolled back)", got, ChromeStateIdle)
	}
	if !engine.isRunning {
		t.Fatal("engine must stay running after a failed on-demand launch")
	}
}

// TestLazyChrome_EnsureBrowserRequiresRunningEngine 引擎未启动 → 明确报错，不尝试拉起
func TestLazyChrome_EnsureBrowserRequiresRunningEngine(t *testing.T) {
	e := &SpiderEngine{}
	if err := e.ensureBrowser(); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected 'spider engine not running', got: %v", err)
	}
	if err := e.waitReady(time.Second); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("waitReady on a stopped engine should fail fast, got: %v", err)
	}
	if e.chromeCmd != nil {
		t.Fatal("stopped engine must not launch anything")
	}
}

// TestLazyChrome_DispatchTriggersOnDemandStart dispatchCDPAction 在进入 action 前按需拉起
func TestLazyChrome_DispatchTriggersOnDemandStart(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	// 普通 action：先走懒启动；拉起失败 → 透传原因（而不是走到后面的 "session is nil"）
	_, err := dispatchCDPAction(nil, &InteractiveAction{Type: ActionTypeNavigate}, &SpiderWebDataRequest{}, nil)
	if err == nil {
		t.Fatal("expected error because fake chrome never becomes ready")
	}
	if !strings.Contains(err.Error(), "spider browser unavailable") {
		t.Fatalf("expected 'spider browser unavailable' from the lazy-start hook, got: %v", err)
	}
	if n := env.launchCount(); n != 1 {
		t.Fatalf("dispatch should trigger exactly one on-demand launch, got %d", n)
	}

	// restart_browser：Chrome 未启动时等价于按需启动 —— 不能再返回旧版的
	// "spider engine not running and rootCtx is healthy"（懒启动下引擎在跑、rootCtx 为 nil 属正常）。
	// dispatch 在 action 之前会做 session 非空检查，这里给一个尚未 attach tab 的 session。
	resp, err := dispatchCDPAction(&SpiderSession{SessionID: "lazy_test_restart"},
		&InteractiveAction{Type: ActionTypeRestartBrowser}, &SpiderWebDataRequest{}, nil)
	if err == nil {
		t.Fatal("expected error because fake chrome never becomes ready")
	}
	if strings.Contains(err.Error(), "not running") {
		t.Fatalf("restart_browser must treat 'not launched' as on-demand start, got: %v", err)
	}
	if !strings.Contains(err.Error(), "restart_browser failed") {
		t.Fatalf("expected 'restart_browser failed' envelope, got: %v", err)
	}
	if resp == nil || resp.SessionID == "" {
		t.Fatalf("restart_browser failure must still return an envelope with a new session_id, got %+v", resp)
	}
	if n := env.launchCount(); n != 2 {
		t.Fatalf("restart_browser should trigger exactly one more on-demand launch, got %d total", n)
	}
}

// TestLazyChrome_IdleShutdownDue 空闲回收判定
func TestLazyChrome_IdleShutdownDue(t *testing.T) {
	origCfg := config.G
	defer func() { config.G = origCfg }()

	e := &SpiderEngine{}
	e.mu.Lock()
	defer e.mu.Unlock()
	launched := func(on bool) {
		if on {
			// 仅用于占位的假进程句柄：本测试只读判定，不会对其发信号
			e.chromeCmd = &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}}
		} else {
			e.chromeCmd = nil
		}
	}
	activityAgo := func(d time.Duration) { e.lastActivityUnixNano.Store(time.Now().Add(-d).UnixNano()) }
	const idle10m = 10 * time.Minute

	config.G = &config.LsmTokensServerConfig{SpiderIdleShutdownSec: 600}

	// Chrome 未拉起：无论空闲多久都不满足（也不需要）回收
	launched(false)
	activityAgo(time.Hour)
	e.inflight.Store(0)
	if e.idleShutdownDueLocked() {
		t.Error("not launched → must not report idle-shutdown due")
	}

	// 已拉起，但从未登记过任务：保守不回收
	launched(true)
	e.lastActivityUnixNano.Store(0)
	if e.idleShutdownDueLocked() {
		t.Error("no activity recorded → must not report idle-shutdown due")
	}

	// 在途任务 > 0：即使空闲时间早已超过阈值也不回收
	activityAgo(time.Hour)
	e.inflight.Store(1)
	if e.idleShutdownDueLocked() {
		t.Error("in-flight task present → must not shut down Chrome")
	}

	// 未到阈值
	e.inflight.Store(0)
	activityAgo(9*time.Minute + 59*time.Second)
	if e.idleShutdownDueLocked() {
		t.Error("idle time below threshold → must not report due")
	}

	// 满足：已拉起 + 无在途任务 + 空闲 ≥ 阈值
	activityAgo(idle10m)
	if !e.idleShutdownDueLocked() {
		t.Error("launched + no in-flight task + idle ≥ threshold → must report due")
	}

	// 禁用（-1）：永不回收
	config.G.SpiderIdleShutdownSec = -1
	activityAgo(time.Hour)
	if e.idleShutdownDueLocked() {
		t.Error("idle shutdown disabled (-1) → must never report due")
	}

	// 配置缺省（0）→ 引擎内按默认 600 处理
	config.G.SpiderIdleShutdownSec = 0
	activityAgo(11 * time.Minute)
	if !e.idleShutdownDueLocked() {
		t.Error("zero config → default 600s applies; 11min idle must report due")
	}
	if e.idleShutdownTimeout() != 600*time.Second {
		t.Errorf("idleShutdownTimeout with zero config = %v, want 600s", e.idleShutdownTimeout())
	}
}

// TestLazyChrome_BeginEndTask 任务活跃度登记
func TestLazyChrome_BeginEndTask(t *testing.T) {
	e := &SpiderEngine{}
	old := time.Now().Add(-time.Hour).UnixNano()
	e.lastActivityUnixNano.Store(old)

	e.beginTask()
	if got := e.inflight.Load(); got != 1 {
		t.Fatalf("inflight after beginTask = %d, want 1", got)
	}
	if got := e.lastActivityUnixNano.Load(); got <= old {
		t.Fatalf("beginTask must refresh last activity: got %d, old %d", got, old)
	}

	e.beginTask()
	if got := e.inflight.Load(); got != 2 {
		t.Fatalf("inflight after second beginTask = %d, want 2", got)
	}
	e.endTask()
	e.endTask()
	if got := e.inflight.Load(); got != 0 {
		t.Fatalf("inflight after matching endTask calls = %d, want 0", got)
	}
}

// TestLazyChrome_ChromeState ChromeState 三态（idle / running / busy），只读不触发拉起
func TestLazyChrome_ChromeState(t *testing.T) {
	e := &SpiderEngine{}
	if got := e.ChromeState(); got != ChromeStateIdle {
		t.Fatalf("fresh engine ChromeState = %q, want idle", got)
	}
	e.chromeCmd = &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}}
	if got := e.ChromeState(); got != ChromeStateRunning {
		t.Fatalf("launched engine ChromeState = %q, want running", got)
	}
	// 引擎正在拉起 / 重启（持 e.mu）→ 立即返回 busy，不阻塞
	e.mu.Lock()
	if got := e.ChromeState(); got != ChromeStateBusy {
		e.mu.Unlock()
		t.Fatalf("locked engine ChromeState = %q, want busy", got)
	}
	e.mu.Unlock()
	if !e.chromeLaunched() {
		t.Fatal("chromeLaunched should block until the lock is free and report true")
	}
}

// runHealthz 用生产 handler 处理一次 /healthz 请求（不调用 t.Fatal，可在任意 goroutine 执行）
func runHealthz() *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mcpHealthzHandler(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec
}

// callHealthz runHealthz + JSON 解码（仅测试 goroutine 调用）
func callHealthz(t *testing.T) (int, map[string]interface{}) {
	t.Helper()
	return decodeHealthz(t, runHealthz())
}

// decodeHealthz 解码 /healthz 响应
func decodeHealthz(t *testing.T, rec *httptest.ResponseRecorder) (int, map[string]interface{}) {
	t.Helper()
	body := map[string]interface{}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid /healthz JSON: %v (raw=%q)", err, rec.Body.String())
	}
	return rec.Code, body
}

// TestHealthzHandler_LazyIdle_Returns200 引擎已启动但 Chrome 未拉起（懒启动待命）→ 200 + up
func TestHealthzHandler_LazyIdle_Returns200(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	code, body := callHealthz(t)
	if code != http.StatusOK {
		t.Errorf("idle (lazy) engine must be reported healthy: got HTTP %d, body=%v", code, body)
	}
	if body["status"] != "up" {
		t.Errorf("status = %v, want up", body["status"])
	}
	if body["chrome_state"] != ChromeStateIdle || body["chrome"] != ChromeStateIdle {
		t.Errorf("chrome_state/chrome = %v/%v, want idle/idle", body["chrome_state"], body["chrome"])
	}
	if body["chrome_healthy"] != true {
		t.Errorf("chrome_healthy = %v, want true (service can serve spider tasks on demand)", body["chrome_healthy"])
	}
	// v2.0.27 并发指标在 idle 态同样透出
	for _, key := range []string{"sem_capacity", "sem_used", "session_total", "chrome_active_sessions", "congestion_alert"} {
		if _, ok := body[key]; !ok {
			t.Errorf("healthz JSON missing key %q", key)
		}
	}
	// /healthz 是只读探测：不能顺手把 Chrome 拉起来
	if n := env.launchCount(); n != 0 {
		t.Fatalf("/healthz must not trigger Chrome launch, got %d invocation(s)", n)
	}
}

// TestHealthzHandlerProd_EngineDown_Returns503 生产 handler：引擎未启动 → 503 + down
// （v2027_healthz_metrics_test.go 的同名用例跑的是测试内副本 handler，这里覆盖真实 handler）
func TestHealthzHandlerProd_EngineDown_Returns503(t *testing.T) {
	engine := GetSpiderEngine()
	engine.mu.Lock()
	origRunning := engine.isRunning
	engine.isRunning = false
	engine.mu.Unlock()
	defer func() {
		engine.mu.Lock()
		engine.isRunning = origRunning
		engine.mu.Unlock()
	}()

	code, body := callHealthz(t)
	if code != http.StatusServiceUnavailable {
		t.Errorf("engine down: got HTTP %d, want 503", code)
	}
	if body["status"] != "down" || body["chrome"] != "not running" {
		t.Errorf("engine down: status/chrome = %v/%v, want down/not running", body["status"], body["chrome"])
	}
}

// TestHealthzHandler_EngineBusy_DoesNotBlock 引擎正在拉起 / 重启 Chrome（持 e.mu）时看门狗探测不被阻塞
func TestHealthzHandler_EngineBusy_DoesNotBlock(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	engine.mu.Lock() // 模拟一次耗时冷启动 / 重启正持有引擎锁
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- runHealthz() }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(2 * time.Second):
		engine.mu.Unlock()
		t.Fatal("/healthz blocked while the engine lock was held (watchdog would time out)")
	}
	engine.mu.Unlock()
	code, body := decodeHealthz(t, rec)
	if code != http.StatusOK {
		t.Errorf("busy engine must still report HTTP 200, got %d", code)
	}
	if body["status"] != "up" || body["chrome_state"] != ChromeStateBusy || body["chrome_healthy"] != true {
		t.Errorf("busy state: status/chrome_state/chrome_healthy = %v/%v/%v, want up/busy/true",
			body["status"], body["chrome_state"], body["chrome_healthy"])
	}
}

// TestLazyChrome_CancelCDPContextsIsIdempotent 每一代 chromedp 上下文只取消一次，重复调用不阻塞。
//
// 回归背景（集成测试 TestSpiderEngineLazyChromeLifecycle 实际暴露）：chromedp.NewContext 的
// CancelFunc 内部 `<-c.allocated`；对 RemoteAllocator 的 root context，该 channel 只预置一个值且
// 永不关闭 —— 同一个 CancelFunc 第二次调用会永久阻塞。「空闲回收 → 再次拉起」「forced restart」
// 「Stop 后再 Start」都会对同一代上下文再次走到取消逻辑，若不幂等就会持 e.mu 死锁。
func TestLazyChrome_CancelCDPContextsIsIdempotent(t *testing.T) {
	// NewRemoteAllocator / NewContext 只构造上下文、不建立连接，无需真实 Chrome
	quietLog := func(string, ...interface{}) {}
	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), "ws://127.0.0.1:1/devtools/browser/unused")
	rootCtx, rootCancel := chromedp.NewContext(allocCtx, chromedp.WithLogf(quietLog))

	e := &SpiderEngine{
		allocCtx: allocCtx, allocCancel: allocCancel,
		rootCtx: rootCtx, rootCancel: rootCancel,
		wsURL: "ws://test",
	}
	done := make(chan struct{})
	go func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.cancelCDPContextsLocked() // 第一次：真正取消
		e.cancelCDPContextsLocked() // 第二次：必须立即返回
		e.cancelCDPContextsLocked() // 第三次：同上
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelCDPContextsLocked blocked on a repeated call (engine mutex would be held forever)")
	}

	if rootCtx.Err() == nil || allocCtx.Err() == nil {
		t.Error("first call must cancel both the root context and the allocator context")
	}
	if e.rootCancel != nil || e.allocCancel != nil || e.wsURL != "" {
		t.Errorf("handles must be cleared after cancelling: rootCancel=%v allocCancel=%v wsURL=%q",
			e.rootCancel != nil, e.allocCancel != nil, e.wsURL)
	}
	// 上下文对象保留（已取消的非 nil 上下文），不加锁的读取方 engine.rootCtx.Err() 仍然安全
	if e.rootCtx == nil || e.allocCtx == nil {
		t.Error("contexts must be cancelled but kept (non-nil) for lock-free readers")
	}

	// 说明性验证：chromedp 原始 CancelFunc 的第二次调用确实不会返回 —— 这正是必须幂等的原因。
	//（上游行为若变化只会影响这条日志，不影响上面的回归断言。）
	rawAllocCtx, _ := chromedp.NewRemoteAllocator(context.Background(), "ws://127.0.0.1:1/devtools/browser/unused2")
	_, rawCancel := chromedp.NewContext(rawAllocCtx, chromedp.WithLogf(quietLog))
	rawCancel()
	rawAgain := make(chan struct{})
	go func() {
		rawCancel()
		close(rawAgain)
	}()
	select {
	case <-rawAgain:
		t.Log("note: chromedp raw CancelFunc returned on a second call (upstream behaviour changed)")
	case <-time.After(300 * time.Millisecond):
		t.Log("confirmed: chromedp raw CancelFunc blocks forever on a second call (hence the idempotent wrapper)")
	}
}

// TestLazyChrome_EnsureBrowserRelaunchesDeadChrome Chrome 已拉起但进程已死（空闲期间崩溃）
// → ensureBrowser 在任务到达时探测到不可用并同步走标准重启路径，而不是把 "chrome not healthy"
// 留给调用方。
//
// 说明：标准重启路径在「新 Chrome 未能就绪」时与既有 RestartChrome 语义一致 —— 保留新进程句柄、
// 交给 healthCheckLoop 下一轮继续处理（假 Chrome 永不就绪，故由测试清理阶段的 Stop() 回收）。
func TestLazyChrome_EnsureBrowserRelaunchesDeadChrome(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	// 模拟「已拉起但进程已死」：占位的真实子进程（会被 SIGTERM 清理）+ 尚未级联取消的上下文
	dead := exec.Command("sleep", "60")
	dead.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := dead.Start(); err != nil {
		t.Fatalf("start placeholder process: %v", err)
	}
	engine.mu.Lock()
	engine.chromeCmd = dead
	engine.rootCtx, engine.rootCancel = context.WithCancel(context.Background())
	engine.allocCtx, engine.allocCancel = context.WithCancel(context.Background())
	engine.mu.Unlock()

	err := engine.ensureBrowser()
	if err == nil {
		t.Fatal("expected error: fake chrome never becomes ready")
	}
	if strings.Contains(err.Error(), "chrome not healthy") {
		t.Fatalf("a dead Chrome must be restarted, not reported as 'chrome not healthy': %v", err)
	}
	if !strings.Contains(err.Error(), "chrome not ready") {
		t.Fatalf("expected a restart attempt ending in 'chrome not ready', got: %v", err)
	}
	// 走的是标准重启路径（RestartChrome），而不是按需启动路径
	if !strings.Contains(err.Error(), "restart:") {
		t.Fatalf("recovery of a launched-but-dead Chrome should use the standard restart path, got: %v", err)
	}
	if n := env.launchCount(); n != 1 {
		t.Fatalf("expected exactly one restart attempt, got %d", n)
	}
	// 旧的死进程已被清理：被 SIGTERM 终止并由 Wait 回收（ProcessState 非空即已回收）
	if dead.ProcessState == nil {
		t.Fatal("stale chrome process should have been terminated and reaped")
	}
	if engine.chromeCmd == nil || engine.chromeCmd == dead {
		t.Fatalf("engine should now hold the handle of the newly started (not yet ready) chrome, got %v", engine.chromeCmd)
	}
}

// startPlaceholderChrome 起一个真实的占位子进程充当「当前 Chrome 主进程」
// （会被引擎的 killChrome 以 SIGTERM 清理；未被清理时由测试收尾兜底）。
func startPlaceholderChrome(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start placeholder chrome: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() }) // 已被引擎回收时 Kill 返回 ErrProcessDone，无副作用
	return cmd
}

// adoptChromeAsCurrent 让引擎把占位进程当作当前 Chrome 主进程
func adoptChromeAsCurrent(engine *SpiderEngine, cmd *exec.Cmd) {
	engine.mu.Lock()
	engine.chromeCmd = cmd
	engine.mu.Unlock()
}

// TestLazyChrome_HealthRestartSkipsWhenChromeReplaced 健康检查的「不健康」结论过期时不重启。
//
// 场景：健康探测（最长 3 秒）期间 Chrome 崩溃，任务到达时 ensureBrowser 已同步重启出新进程；
// 健康检查随后拿着基于「旧进程」的结论加锁重启 —— 若不复核，会把刚恢复的新进程再杀一次。
func TestLazyChrome_HealthRestartSkipsWhenChromeReplaced(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	// 探测开始时记下的是「旧进程」pid；当前 Chrome 已是另一个进程
	stalePID := os.Getpid() + 1000000
	current := startPlaceholderChrome(t)
	adoptChromeAsCurrent(engine, current)

	engine.restartChromeFromHealthCheck(stalePID)

	if current.ProcessState != nil {
		t.Fatal("a chrome replaced during the health check must not be killed by a stale verdict")
	}
	if n := env.launchCount(); n != 0 {
		t.Fatalf("a stale health verdict must not trigger a restart, got %d launch(es)", n)
	}
}

// TestLazyChrome_HealthRestartWhenSameProcess 进程未换人 → 照常重启
func TestLazyChrome_HealthRestartWhenSameProcess(t *testing.T) {
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	current := startPlaceholderChrome(t)
	adoptChromeAsCurrent(engine, current)

	engine.restartChromeFromHealthCheck(current.Process.Pid)

	// 旧进程被清理，并且发起了重启（假 Chrome 永不就绪 → 等待失败，交给下一轮健康检查）
	if current.ProcessState == nil {
		t.Fatal("the unhealthy chrome should have been killed and a restart attempted")
	}
	if n := env.launchCount(); n != 1 {
		t.Fatalf("expected exactly one restart attempt, got %d", n)
	}
}

// TestLazyChrome_ChromeLaunchKeepsStdinOpen 拉起 / 终止 Chrome 不得关闭本进程的 fd 0。
//
// 回归背景：startChromeProcess 曾用 `os.NewFile(0, os.DevNull)` 充当子进程的 stdout / stderr。
// os.NewFile 返回的 *os.File 带 finalizer —— killChrome 把 chromeCmd 置空、对象被 GC 回收时，
// finalizer 会把本进程的 fd 0 关掉（两个对象各关一次）。此后新打开的 socket / 文件一旦复用了
// fd 0，下一次重启的 GC 就会把它误关，表现为 "write tcp ...: write: bad file descriptor"、
// 进行中的抓取卡到超时。懒启动 + 空闲回收让「拉起 / 终止」成为常态，这个隐患必须消除。
func TestLazyChrome_ChromeLaunchKeepsStdinOpen(t *testing.T) {
	if _, err := os.Stdin.Stat(); err != nil {
		t.Skipf("fd 0 is not open in this environment, cannot observe the regression: %v", err)
	}
	env := newLazyChromeTestEnv(t)
	engine := env.engine
	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	// 一次完整的「拉起 → 终止 → 丢弃句柄」：假 Chrome 永不就绪，waitReady 失败并回滚（killChrome）
	for i := 0; i < 2; i++ {
		if err := engine.waitReady(time.Second); err == nil {
			t.Fatal("expected the fake chrome launch to fail")
		}
	}
	// 让 finalizer 有机会运行
	for i := 0; i < 10; i++ {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}

	if _, err := os.Stdin.Stat(); err != nil {
		t.Fatalf("fd 0 of this process was closed by a chrome launch/kill cycle: %v", err)
	}
	if n := env.launchCount(); n != 2 {
		t.Fatalf("expected 2 launch attempts, got %d", n)
	}
}
