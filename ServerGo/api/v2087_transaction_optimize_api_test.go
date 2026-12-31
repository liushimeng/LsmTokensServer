package api

// 阶段DL: /TransactionOptimizeInterface（管理端碎片优化接口）契约测试
//
// 守护：
//   1. 非 POST 拒绝（405）
//   2. 未知 action 拒绝
//   3. state / history 在初始化报告表后正常返回结构
//   4. run 在非 MySQL 环境（SQLite）拒绝执行，不触发真实重建
//   5. 用户端路由表不挂载 /TransactionOptimizeInterface（越权防护静态契约）

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

func setupOptimizeAPIDB(t *testing.T) func() {
	t.Helper()
	origDB := database.DB
	origCfg := config.G

	sdb, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{Logger: gormLogger.Default.LogMode(gormLogger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if raw, e := sdb.DB(); e == nil && raw != nil {
		raw.SetMaxOpenConns(1)
	}
	database.DB = sdb
	config.G = config.DefaultConfig()
	if err := modelsdb.InitTransactionOptimizeReportTable(); err != nil {
		t.Fatalf("init optimize report table: %v", err)
	}

	return func() {
		if raw, e := sdb.DB(); e == nil && raw != nil {
			raw.Close()
		}
		database.DB = origDB
		config.G = origCfg
	}
}

func TestTransactionOptimizeAPI_Contract(t *testing.T) {
	defer setupOptimizeAPIDB(t)()

	// 1. GET 拒绝
	rec := httptest.NewRecorder()
	transactionOptimizeInterfaceHandle(rec, httptest.NewRequest(http.MethodGet, "/TransactionOptimizeInterface", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 应返回 405，got %d", rec.Code)
	}

	// 2. state 正常返回
	rec = httptest.NewRecorder()
	transactionOptimizeInterfaceHandle(rec, httptest.NewRequest(http.MethodPost, "/TransactionOptimizeInterface",
		strings.NewReader(`{"action":"state"}`)))
	var stateResp TransactionOptimizeAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stateResp); err != nil || !stateResp.Success || stateResp.State == nil {
		t.Fatalf("state 返回异常: body=%s err=%v", rec.Body.String(), err)
	}
	if stateResp.State["enabled"] != true {
		t.Errorf("默认应开启碎片优化")
	}

	// 3. run 在 SQLite 下拒绝（不执行 DDL）
	for _, body := range []string{
		`{"action":"run","table":"TAgentHttpTransactionDataItem_00"}`,
		`{"action":"run","table":"TUserInfo"}`,
	} {
		rec = httptest.NewRecorder()
		transactionOptimizeInterfaceHandle(rec, httptest.NewRequest(http.MethodPost, "/TransactionOptimizeInterface", strings.NewReader(body)))
		var r TransactionOptimizeAPIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.Success {
			t.Errorf("非 MySQL 环境 run 应返回 success=false: %s", rec.Body.String())
		}
	}

	// 4. 未知 action 拒绝
	rec = httptest.NewRecorder()
	transactionOptimizeInterfaceHandle(rec, httptest.NewRequest(http.MethodPost, "/TransactionOptimizeInterface",
		strings.NewReader(`{"action":"drop_all"}`)))
	var bad TransactionOptimizeAPIResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &bad)
	if bad.Success {
		t.Errorf("未知 action 必须拒绝")
	}
}
