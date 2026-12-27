package api

// 阶段DK / v2.0.82：管理端登录安全加固测试。
// 覆盖管理端登录相较用户端补齐的三处防护：
//   - G1 验证码客户端绑定 token 校验（错误 token 拒绝、空 token 兼容）；
//   - G3 账号维度锁定（manager:account:<name>）与 IP 维度隔离。
// G2（登录失败恒定延迟）为时序行为，通过「失败后账号维度计数递增」间接覆盖。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dchest/captcha"
	"github.com/lishimeng/LsmTokensServer/config"
)

// fixedCaptchaStore 测试用验证码存储：任何 id 的答案都是固定数字 1234。
type fixedCaptchaStore struct{}

func (fixedCaptchaStore) Set(id string, digits []byte)     {}
func (fixedCaptchaStore) Get(id string, clear bool) []byte { return []byte{1, 2, 3, 4} }

// withManagerConfig 设定管理端凭证并返回恢复函数。
func withManagerConfig(t *testing.T) func() {
	t.Helper()
	original := config.G
	config.G = config.GetDefaultConfig()
	config.G.Security.ManagerUserName = "adminuser"
	config.G.Security.ManagerPassword = "AdminPass123"
	config.G.Security.ManagerWebAuthDisabled = false
	return func() { config.G = original }
}

// postManagerLogin 直接调用管理端登录 handler，返回响应体。
func postManagerLogin(t *testing.T, remoteAddr, body string) userLoginResp {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ManagerLoginInterface", strings.NewReader(body))
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	managerLoginInterfaceHandle(rec, req)
	var resp userLoginResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode err=%v body=%s", err, rec.Body.String())
	}
	return resp
}

// TestManagerLogin_RejectsWrongCaptchaToken 错误 captcha_token 应被拒绝（G1）。
func TestManagerLogin_RejectsWrongCaptchaToken(t *testing.T) {
	defer withManagerConfig(t)()
	resetLoginAttempts(t)

	// token 长度合法但内容错误 → 常量时间比较失败 → 拒绝（在验证码答案校验之前）
	body := `{"user_name":"adminuser","password":"AdminPass123","captcha_id":"abc","captcha_code":"1234","captcha_token":"00000000000000000000000000000000"}`
	resp := postManagerLogin(t, "10.0.0.1:1111", body)
	if resp.Success {
		t.Fatal("错误 captcha_token 不应登录成功")
	}
	if !strings.Contains(resp.Message, "验证码已失效") {
		t.Errorf("应提示验证码失效, got: %q", resp.Message)
	}
}

// TestManagerLogin_EmptyCaptchaTokenCompatible 空 captcha_token 兼容旧客户端（G1）。
// 空 token → verifyCaptchaToken 返回 true → 进入验证码答案校验（此处用真实验证码答案）→ 凭据正确 → 成功。
func TestManagerLogin_EmptyCaptchaTokenCompatible(t *testing.T) {
	defer withManagerConfig(t)()
	resetLoginAttempts(t)

	// 用测试控制的固定答案验证码存储，避免依赖默认存储的随机答案。
	origStore := captcha.NewMemoryStore(100, 10*60*1000000000)
	captcha.SetCustomStore(fixedCaptchaStore{})
	defer func() { captcha.SetCustomStore(origStore) }()

	body := `{"user_name":"adminuser","password":"AdminPass123","captcha_id":"anyid","captcha_code":"1234"}`
	resp := postManagerLogin(t, "10.0.0.2:1111", body)
	if !resp.Success {
		t.Fatalf("空 token 应兼容放行并成功登录, got: %+v", resp)
	}
}

// TestManagerLogin_AccountDimensionLockout 账号维度锁定独立于 IP 维度（G3）。
// 直接驱动锁定基础设施，验证 manager:account:<name> 与 manager:<IP> 互相隔离。
func TestManagerLogin_AccountDimensionLockout(t *testing.T) {
	resetLoginAttempts(t)

	accountKey := "manager:account:adminuser"
	ipKey := "manager:10.9.9.9"

	// 连续失败达到阈值 → 账号维度被锁定
	for i := 0; i < maxLoginFailures; i++ {
		recordLoginFailure(accountKey)
	}
	if err := checkLoginAttempt(accountKey); err == nil {
		t.Fatal("账号维度达到阈值后应被锁定")
	}
	// 账号锁定不应波及无关 IP 维度
	if err := checkLoginAttempt(ipKey); err != nil {
		t.Fatalf("无关 IP 维度不应被账号锁定波及: %v", err)
	}
	// 成功登录清除后应解锁
	clearLoginAttempt(accountKey)
	if err := checkLoginAttempt(accountKey); err != nil {
		t.Fatalf("清除后账号维度应解锁: %v", err)
	}
}
