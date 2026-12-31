package api

import (
	"encoding/json"
	"net/http"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/logger"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
)

// ============================================================================
// 阶段DL: 交易分表碎片优化（表重建）管理端 API
//
// 路由 /TransactionOptimizeInterface 只在 RegisterManagerAPIRoutes 中注册，
// 由 webserver 统一套 ManagerAuthMiddleware 保护；用户端路由不挂载此接口，
// 因此用户端登录态也无法触发重量级表重建 DDL。
//
// POST body：
//   - {"action":"state"}                              → 碎片优化状态 + 配置 + 分表实时空间指标 + 最近 5 条记录
//   - {"action":"history","page":1,"page_size":10}    → 分页查询重建报告
//   - {"action":"run","table":"TAgentHttpTransactionDataItem_00"} → 异步手动重建指定分表（table 为空则重建达标候选）
//     可选 "force":true（仅 table 为空时生效：忽略冷却时间，仍强制做磁盘预算预检）
// ============================================================================

type TransactionOptimizeAPIRequest struct {
	Action   string `json:"action,omitempty"`
	Page     int    `json:"page,omitempty"`
	PageSize int    `json:"page_size,omitempty"`
	Table    string `json:"table,omitempty"`
	Force    bool   `json:"force,omitempty"`
}

type TransactionOptimizeAPIResponse struct {
	Success  bool                                       `json:"success"`
	Message  string                                     `json:"message"`
	Action   string                                     `json:"action,omitempty"`
	Started  bool                                       `json:"started,omitempty"`
	State    map[string]interface{}                     `json:"state,omitempty"`
	Tables   []modelsdb.SubTableInspectorInfo           `json:"tables,omitempty"`
	Reports  []modelsdb.TAgentHttpTransactionOptimizeReport `json:"reports,omitempty"`
	Total    int64                                      `json:"total,omitempty"`
	Page     int                                        `json:"page,omitempty"`
	PageSize int                                        `json:"page_size,omitempty"`
}

func transactionOptimizeInterfaceHandle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	setNoCacheHeaders(w)

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(TransactionOptimizeAPIResponse{Success: false, Message: "仅支持 POST 请求"})
		return
	}

	var req TransactionOptimizeAPIRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		json.NewEncoder(w).Encode(TransactionOptimizeAPIResponse{Success: false, Message: "无效的请求体: " + err.Error()})
		return
	}
	if req.Action == "" {
		req.Action = "state"
	}

	subTableNum := config.DEFAULT_SUB_TABLE_NUM
	if config.G != nil && config.G.DBMysqlSubTableNumber > 0 {
		subTableNum = config.G.DBMysqlSubTableNumber
	}

	resp := TransactionOptimizeAPIResponse{Success: true, Action: req.Action}

	switch req.Action {
	case "state":
		resp.State = modelsdb.GetTransactionOptimizeStateSnapshot(config.G)
		entries, err := modelsdb.GetSubTableInspector(subTableNum)
		if err != nil {
			logger.Printf("[WARNING] TransactionOptimize state: inspector failed: %v", err)
		} else {
			resp.Tables = entries
		}
		// 附带最近 5 条重建记录供卡片直接展示
		reports, total, err := modelsdb.QueryOptimizeReports(1, 5)
		if err == nil {
			resp.Reports = reports
			resp.Total = total
		}

	case "history":
		page, pageSize := req.Page, req.PageSize
		if page < 1 {
			page = 1
		}
		if pageSize < 1 || pageSize > 50 {
			pageSize = 10
		}
		reports, total, err := modelsdb.QueryOptimizeReports(page, pageSize)
		if err != nil {
			resp.Success = false
			resp.Message = "查询重建报告失败: " + err.Error()
			json.NewEncoder(w).Encode(resp)
			return
		}
		resp.Reports = reports
		resp.Total = total
		resp.Page = page
		resp.PageSize = pageSize

	case "run":
		started, msg := modelsdb.TriggerManualTransactionOptimize(req.Table, req.Force)
		resp.Success = started
		resp.Started = started
		resp.Message = msg
		logger.Printf("[WEB] TransactionOptimize run table=%q force=%v started=%v msg=%s", req.Table, req.Force, started, msg)

	default:
		resp.Success = false
		resp.Message = "未知 action: " + req.Action + "（支持 state/history/run）"
	}

	json.NewEncoder(w).Encode(resp)
}
