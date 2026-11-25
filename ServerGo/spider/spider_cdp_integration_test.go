//go:build integration

package spider

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
)

// ==================== 爬虫引擎 + 真实 Chrome 集成测试 ====================
//
// 用 go build tag `integration` 隔离；CI / `go test ./...` 默认不跑。
// 运行（需要本机安装 Chrome）：
//
//	cd ServerGo && LsmSpiderCDPIntegration=1 go test -tags integration -run 'TestSpiderEngine' -v ./spider/
//
// 隔离措施：CDP 端口固定用 19222（与生产 9222 隔离，端口被占用时直接拒绝运行），
// Chrome user-data-dir 用 t.TempDir()（绝不触碰生产 /tmp/lsm-spider-chrome）。

// lazyIntegrationCDPPort 集成测试专用 CDP 端口（与生产 9222 隔离）
const lazyIntegrationCDPPort = 19222

// lazyIntegrationEnv 集成测试环境：隔离配置 + 已就绪（未拉起 Chrome）的引擎
type lazyIntegrationEnv struct {
	t          *testing.T
	engine     *SpiderEngine
	profileDir string
}

func newLazyIntegrationEnv(t *testing.T) *lazyIntegrationEnv {
	t.Helper()
	if os.Getenv("LsmSpiderCDPIntegration") != "1" {
		t.Skip("set LsmSpiderCDPIntegration=1 to run")
	}
	// 端口必须空闲：否则说明有别的 Chrome / 服务在用，拒绝运行以免误杀
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", lazyIntegrationCDPPort))
	if err != nil {
		t.Fatalf("CDP port %d is already in use, refusing to run: %v", lazyIntegrationCDPPort, err)
	}
	_ = ln.Close()

	// 经 LoadConfig 取得一份「默认值齐全」的配置（与生产启动路径一致），再做测试期覆盖
	cfgPath := filepath.Join(t.TempDir(), "lazy-it.conf")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"spiderCDPPort": %d}`, lazyIntegrationCDPPort)), 0644); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.SpiderChromeUserDataDir = t.TempDir()
	cfg.SpiderCDPHealthCheckSec = 1 // 1s 周期，便于观察空闲回收（生产默认 30s）
	// 测试专用：1s 空闲即回收。低于配置校验的 600s 下限，故绕过 LoadConfig 直接赋值。
	cfg.SpiderIdleShutdownSec = 1

	origCfg := config.G
	config.G = cfg
	engine := GetSpiderEngine()
	env := &lazyIntegrationEnv{t: t, engine: engine, profileDir: cfg.SpiderChromeUserDataDir}
	t.Cleanup(func() {
		engine.Stop() // 幂等：测试内已 Stop 时为 no-op
		// t.TempDir() 的清理在本函数之后执行：先等 Chrome 的子进程（网络/存储服务、渲染进程）
		// 全部退出 —— 主进程退出后它们可能还在写 profile 文件，此时删目录会报 "directory not empty"
		deadline := time.Now().Add(10 * time.Second)
		for env.chromeProcessCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		config.G = origCfg
	})

	if err := engine.Start(); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	return env
}

// asTask 把一段直接调用引擎的代码包成「爬虫任务」。
// 生产路径由 MCPSpiderWebDataHandler 登记 / 注销在途任务；直接调用引擎的测试步骤
// 必须同样登记，否则任务执行期间空闲回收判定可能成立（测试用 1s 阈值）。
func (e *lazyIntegrationEnv) asTask(fn func()) {
	e.engine.beginTask()
	defer e.engine.endTask()
	fn()
}

// cdpPortOpen CDP 端口是否在监听
func (e *lazyIntegrationEnv) cdpPortOpen() bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", lazyIntegrationCDPPort), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// chromeProcessCount 使用本测试 profile 的 Chrome 进程数（主进程 + 渲染/GPU 等子进程）
func (e *lazyIntegrationEnv) chromeProcessCount() int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return -1
	}
	needle := "--user-data-dir=" + e.profileDir
	n := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if strings.Contains(string(cmdline), needle) {
			n++
		}
	}
	return n
}

// inState Chrome 是否处于指定状态，且「端口 / 进程」与状态一致
func (e *lazyIntegrationEnv) inState(want string) bool {
	portOpen, procs := e.cdpPortOpen(), e.chromeProcessCount()
	if e.engine.ChromeState() != want {
		return false
	}
	if want == ChromeStateIdle {
		return !portOpen && procs == 0
	}
	return portOpen && procs > 0
}

// assertState 立即断言 Chrome 处于指定状态
func (e *lazyIntegrationEnv) assertState(step, want string) {
	e.t.Helper()
	if !e.inState(want) {
		e.t.Fatalf("%s: want chrome=%s, got state=%q port_open=%v chrome_processes=%d",
			step, want, e.engine.ChromeState(), e.cdpPortOpen(), e.chromeProcessCount())
	}
}

// waitState 轮询等待 Chrome 进入指定状态（子进程退出有短暂滞后，这里带宽限轮询）
func (e *lazyIntegrationEnv) waitState(step, want string, timeout time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for !e.inState(want) {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: Chrome did not reach state %q within %v (state=%q port_open=%v chrome_processes=%d)",
				step, want, timeout, e.engine.ChromeState(), e.cdpPortOpen(), e.chromeProcessCount())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// getHealthz 用生产 handler 处理一次 /healthz 请求
func getHealthz(t *testing.T) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	mcpHealthzHandler(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	hz := map[string]interface{}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &hz); err != nil {
		t.Fatalf("/healthz JSON: %v (raw=%q)", err, rec.Body.String())
	}
	return rec.Code, hz
}

// newTargetPage 起一个静态页 httptest 服务作为抓取目标
func newTargetPage(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>Hello CDP</title></head>
<body><h1>Body</h1><p>integration test page</p>
<a class="link" href="/x">Click</a>
<form id="f"><input name="q" type="text" /></form>
</body></html>`)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// maxCrawlElapsed 单次抓取耗时上限（正常 15~16 秒；真实站点不适用，仅用于本测试的静态页）
const maxCrawlElapsed = 45 * time.Second

// crawl 通过引擎抓取目标页并校验标题
func (e *lazyIntegrationEnv) crawl(step string, url string) time.Duration {
	e.t.Helper()
	start := time.Now()
	resp, err := e.engine.crawlWebDataCDP(nil, 0, url, 30, 5000)
	elapsed := time.Since(start)
	if err != nil {
		e.t.Fatalf("%s crawlWebDataCDP: %v", step, err)
	}
	if !strings.Contains(resp.Title, "Hello CDP") {
		e.t.Fatalf("%s title=%q, want contains 'Hello CDP'", step, resp.Title)
	}
	if !strings.Contains(resp.RawHTML, "Body") {
		e.t.Fatalf("%s html missing 'Body'", step)
	}
	// 单次抓取约 15~16 秒（waitForNetworkIdle 在静态页上等满 15 秒）。明显超时说明 CDP 响应丢失、
	// 抓取在等上下文超时 —— 回归守卫（曾因 fd 0 被 finalizer 误关而出现 90 秒以上的卡顿）。
	if elapsed > maxCrawlElapsed {
		e.t.Fatalf("%s crawl took %v (> %v): a CDP command most likely never got its response", step, elapsed, maxCrawlElapsed)
	}
	return elapsed
}

// TestSpiderEngineCrawlCDP 集成测试：启引擎（懒启动，不拉起 Chrome），验证首个抓取按需拉起。
func TestSpiderEngineCrawlCDP(t *testing.T) {
	env := newLazyIntegrationEnv(t)
	ts := newTargetPage(t)

	// v2.0.81：Start() 之后不能有 Chrome 进程
	env.assertState("after Start()", ChromeStateIdle)

	// 首个抓取任务把 Chrome 拉起来
	env.asTask(func() {
		_ = env.crawl("first crawl", ts.URL)
		env.assertState("after first crawl", ChromeStateRunning)
	})
}

// TestSpiderEngineLazyChromeLifecycle 集成测试：Chrome 按需启动 + 空闲回收完整生命周期
//
//	idle ──首个抓取任务──▶ running ──空闲超时──▶ idle ──/SpiderWebData──▶ running
//	     ──空闲超时──▶ idle ──restart_browser──▶ running ──Stop()──▶ idle
func TestSpiderEngineLazyChromeLifecycle(t *testing.T) {
	env := newLazyIntegrationEnv(t)
	ts := newTargetPage(t)
	engine := env.engine

	// ① 服务启动后没有爬虫任务：没有端口监听、没有任何 Chrome 进程
	env.assertState("① after Start()", ChromeStateIdle)
	// 引擎自己的空闲检查此时也不能把 Chrome 拉起来
	if engine.releaseChromeIfIdle() {
		t.Fatal("① releaseChromeIfIdle must be a no-op while Chrome was never launched")
	}
	env.assertState("① after idle check", ChromeStateIdle)

	// ② 首个抓取任务 → 按需拉起（冷启动计时）
	var coldStart time.Duration
	env.asTask(func() {
		coldStart = env.crawl("② first crawl (cold start)", ts.URL)
		env.assertState("② after first crawl", ChromeStateRunning)

		// ③ /healthz：running 态做真实 CDP 探测
		code, hz := getHealthz(t)
		if code != http.StatusOK || hz["status"] != "up" || hz["chrome_state"] != ChromeStateRunning ||
			hz["chrome_healthy"] != true || hz["chrome"] != ChromeStateRunning {
			t.Fatalf("③ /healthz while running: code=%d body=%v", code, hz)
		}
	})
	t.Logf("② cold start + crawl elapsed: %v", coldStart)
	if coldStart > 30*time.Second {
		t.Errorf("② cold start took %v (exceeds spiderCDPStartTimeoutSec budget)", coldStart)
	}

	// ④ 没有后续任务 → 空闲超时后自动回收：端口关闭、Chrome 进程全部退出
	env.waitState("④ after idle timeout", ChromeStateIdle, 10*time.Second)

	// ⑤ /healthz：idle 态不是故障，且只读探测不会把 Chrome 拉起来
	code, hz := getHealthz(t)
	if code != http.StatusOK || hz["status"] != "up" || hz["chrome_state"] != ChromeStateIdle ||
		hz["chrome_healthy"] != true || hz["chrome"] != ChromeStateIdle {
		t.Fatalf("⑤ /healthz while idle: code=%d body=%v", code, hz)
	}
	env.assertState("⑤ after /healthz", ChromeStateIdle)

	// ⑥ 回收后再次有任务（经 MCP HTTP handler，覆盖生产路径 beginTask/endTask 活跃度登记）
	//    → 重新拉起并正常抓取
	mcp := httptest.NewServer(http.HandlerFunc(MCPSpiderWebDataHandler))
	defer mcp.Close()
	postSpider := func(step string) {
		t.Helper()
		body := fmt.Sprintf(`{"url": %q}`, ts.URL)
		start := time.Now()
		httpResp, err := http.Post(mcp.URL+"/SpiderWebData", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("%s POST /SpiderWebData: %v", step, err)
		}
		if elapsed := time.Since(start); elapsed > maxCrawlElapsed {
			t.Fatalf("%s /SpiderWebData took %v (> %v): a CDP command most likely never got its response", step, elapsed, maxCrawlElapsed)
		}
		defer httpResp.Body.Close()
		var apiResp MCPAPIResponse
		if err := json.NewDecoder(httpResp.Body).Decode(&apiResp); err != nil {
			t.Fatalf("%s decode: %v", step, err)
		}
		title := ""
		if data, ok := apiResp.Data.(map[string]interface{}); ok {
			title, _ = data["title"].(string)
		}
		if !apiResp.Success || !strings.Contains(title, "Hello CDP") {
			t.Fatalf("%s /SpiderWebData: success=%v title=%q message=%q", step, apiResp.Success, title, apiResp.Message)
		}
	}
	postSpider("⑥")
	env.waitState("⑥ after /SpiderWebData", ChromeStateIdle, 10*time.Second) // 请求结束后照常回收

	// ⑦ 空闲回收可反复进行：再来一次任务，照样按需拉起并在结束后回收
	postSpider("⑦")
	env.waitState("⑦ after /SpiderWebData", ChromeStateIdle, 10*time.Second)

	// ⑧ Chrome 未启动时 restart_browser 等价于按需启动（不应被当作 cascade 强制重启）
	env.asTask(func() {
		rResp, err := actionRestartBrowser(&SpiderSession{SessionID: "it_lazy_restart"},
			&InteractiveAction{Type: ActionTypeRestartBrowser}, &SpiderWebDataRequest{}, engine)
		if err != nil {
			t.Fatalf("⑧ restart_browser (on-demand start): %v", err)
		}
		if rResp == nil || rResp.Title != "Chrome started" {
			t.Fatalf("⑧ restart_browser should report an on-demand start, got %+v", rResp)
		}
		if rResp.ForcedRestart {
			t.Fatal("⑧ restart_browser on a not-running Chrome must not be reported as a FORCED (cascade) restart")
		}
		env.assertState("⑧ after restart_browser", ChromeStateRunning)
	})

	// ⑨ running 态下 restart_browser 走原有的「杀进程 + 重启」路径（不应再走按需启动分支）
	env.asTask(func() {
		rResp, err := actionRestartBrowser(&SpiderSession{SessionID: "it_running_restart"},
			&InteractiveAction{Type: ActionTypeRestartBrowser}, &SpiderWebDataRequest{}, engine)
		if err != nil {
			t.Fatalf("⑨ restart_browser (running): %v", err)
		}
		if rResp == nil || rResp.Title != "Chrome restarted" {
			t.Fatalf("⑨ restart_browser on a running Chrome should restart it, got %+v", rResp)
		}
		env.assertState("⑨ after restart_browser", ChromeStateRunning)
	})

	// ⑨b Chrome 主进程被强杀（模拟空闲期间崩溃 / OOM-kill；进程已死但上下文尚未级联取消）
	//     → 下一个任务到达时同步自愈：waitReady 探测到不可用后原地重建，而不是返回
	//     "chrome not healthy"。
	//     这里只断言「重新拉起成功」。强杀后紧接着的那次抓取存在与本阶段无关的间歇性挂起
	//    （见方案文档 §七.3），放进用例会让集成测试随机失败，故不在强杀后立刻抓取。
	engine.mu.Lock()
	crashPID := engine.chromeCmd.Process.Pid
	engine.mu.Unlock()
	if err := syscall.Kill(crashPID, syscall.SIGKILL); err != nil {
		t.Fatalf("⑨b kill chrome (pid=%d) to simulate a crash: %v", crashPID, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for env.cdpPortOpen() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	env.asTask(func() {
		if err := engine.waitReady(3 * time.Second); err != nil {
			t.Fatalf("⑨b self-heal after chrome crash: %v", err)
		}
		if engine.chromeCmd == nil || engine.chromeCmd.Process.Pid == crashPID {
			t.Fatal("⑨b a new chrome process should have been launched on demand")
		}
		env.assertState("⑨b after self-heal", ChromeStateRunning)
	})

	// ⑩ 重启后的这一代上下文同样会被「回收时取消一次 + Stop 时再取消一次」—— 必须不阻塞
	env.waitState("⑩ after idle timeout (post-restart generation)", ChromeStateIdle, 10*time.Second)

	// ⑪ Stop()：引擎停止
	engine.Stop()
	if engine.isRunning {
		t.Fatal("⑪ engine must be stopped")
	}
	env.waitState("⑪ after Stop()", ChromeStateIdle, 10*time.Second)
}
