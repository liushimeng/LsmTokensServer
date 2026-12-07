# LsmTokensServer 知识库索引

> 开源版 AI Tokens 代理与管理服务（前后端分离架构）
> 设计文档见 [项目迁移解决方案/](项目迁移解决方案/)

## 目录导航

### 架构与迁移
- [项目迁移解决方案/总览](项目迁移解决方案/00-总体迁移方案.md)
- [阶段1：工程骨架搭建](项目迁移解决方案/01-阶段1-工程骨架搭建.md)
- [阶段2：后端基础模块](项目迁移解决方案/02-阶段2-后端基础模块.md)
- [阶段3：代理/协议/API](项目迁移解决方案/03-阶段3-代理协议与API.md)
- [阶段4：爬虫/MCP/WebSocket](项目迁移解决方案/04-阶段4-爬虫MCP与WebSocket.md)
- [阶段5：前端页面实现](项目迁移解决方案/05-阶段5-前端页面实现.md)
- [管理员与用户Web服务双构建隔离升级方案（阶段T）](项目迁移解决方案/管理员与用户Web服务双构建隔离升级方案_20260825.md)
- [源站模型服务质量监控页面方案（v2.0.83）](项目迁移解决方案/源站模型服务质量监控页面方案_20261022_113519.md)
- [源站模型服务质量监控时间维度数据质量优化方案（v2.0.84）](项目迁移解决方案/源站模型服务质量监控时间维度优化方案_20261022_124609.md)
- [源站模型服务质量监控统计与预测方案（v2.0.85）](项目迁移解决方案/源站模型服务质量监控统计与预测方案_20261022_132957.md)
- [源站模型服务质量监控统计化与峰谷预测方案（v2.0.86）](项目迁移解决方案/源站模型服务质量监控统计化与峰谷预测方案_20261022_143602.md)
- [源站模型服务质量监控多窗口统计与源站横向对比方案（v2.0.87）](项目迁移解决方案/源站模型服务质量监控多窗口统计与源站横向对比方案_20261022_150702.md)
- [源站模型服务质量监控逐时段明细矩阵与筛选记忆方案（v2.0.88）](项目迁移解决方案/源站模型服务质量监控逐时段明细矩阵与筛选记忆方案_20261023_101030.md)
- [WorkBuddy 会话 Session 识别与 Session 级负载均衡接入方案（v2.0.79 阶段DD）](项目迁移解决方案/WorkBuddy会话Session识别与Session级负载均衡接入方案_20261118_103338.md)
- [OpenAI 协议未识别 Session 自动生成与轮换负载均衡方案（v2.0.80 阶段DE）](项目迁移解决方案/OpenAI协议未识别Session自动生成与轮换负载均衡方案_20261118_104500.md)
- [爬虫 Chrome 按需启动与空闲回收方案（v2.0.81 阶段DF）](项目迁移解决方案/爬虫Chrome按需启动与空闲回收方案_20261125_160812.md)
- [交易保留期 8 天全量审计与清理续跑方案（阶段DI）](项目迁移解决方案/交易保留期8天全量审计与清理续跑方案_20261126_163120.md)
- [Anthropic 源站专属 MCP 内容块跨源站兼容方案（阶段DJ）](项目迁移解决方案/Anthropic源站专属MCP内容块跨源站兼容方案_20261207_095416.md)
- [阶段6：测试与切换](项目迁移解决方案/06-阶段6-测试与切换.md)

### 开发指南
- [AGENT.md — 通用 AI Agent 规范](开发指南/AGENT.md)
- [AGENT_INDEX.md — 源码文件索引](开发指南/AGENT_INDEX.md)
- [Developer_SOP.md — 开发标准操作规程](开发指南/Developer_SOP.md)
- [SKILL.md — 技能说明](开发指南/SKILL.md)
- [KILO.md — Kilo Code 工具说明](开发指南/KILO.md)
- [DEBUG_TOOL.md — 调试工具](开发指南/DEBUG_TOOL.md)

### 协议分析
- [cc-switch 系列与 Switchyard 借鉴](协议分析/)
- [协议转换优化方案（20260813）](协议分析/LsmTokensServer_OpenAI_Anthropic协议转换优化方案_20260813_01.md)
- [Agent/Tools 检测优化方案](协议分析/LsmTokensServer_Detect_Agent_Tools优化方案_20260813_01.md)

### MCP 接口定义
- [MCP 接口清单](mcp/)
- [SpiderWebData 接口定义](mcp/MCP_SpiderWebData_def.md)
- [爬虫任务流程](mcp/Mission_Spider_MCP_Proc.md)

### 历史归档
- [CHANGELOG](历史归档/CHANGELOG.md)
- [MEMORY](历史归档/MEMORY.md)
- [CLAUDE.md（旧版，仅供参考）](历史归档/CLAUDE.md)

## 工程结构速览

```
LsmTokensServer/
├── ServerGo/       后端 Go（按模块分包：config/logger/database/models/proxy/protocol/api/spider/websocket/system/webserver）
├── ClientWeb/      前端 React + Vite
├── docs/           本文档目录
├── rebuild_restart_app.sh    一键编译前后端+部署+运行
├── go-web-debug-tool/   本地私有调试子模块（git 忽略）
├── LsmTokensServer.conf.example   配置模板（开源可提交）
├── LsmTokensServer.conf           实际配置（含敏感信息，git 忽略）
└── server.crt / server.key        TLS 证书（git 忽略）
```

## 快速开始

```bash
# 完整重启（编译 + 运行）
./rebuild_restart_app.sh

# 运行测试
cd ServerGo && go test ./...
```

> **注意**：`./rebuild_restart_app.sh` 必须不带任何参数（禁止 `--build-only`、`--skip-web`）。
