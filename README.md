# 额济纳旗源网荷储绿色微电网 — 运维巡检抢修调度协同系统

Go 后端服务，面向额济纳旗源网荷储绿色微电网的储能电池舱与构网型储能变流器日常运维场景，
提供异常上报、工单全生命周期管理、自动派单、特急升级、黑启动演练冲突协调、抢修失败恢复
等核心能力。

## 用途

- 接收风电光伏场站、储能电池舱、构网型变流器三类设备的异常上报
- 依据电压越限、温度超阈值、通信中断的严重程度划分普通 / 紧急 / 特急三级
- 紧急及以上工单自动派给距离最近的巡检班组
- 特急工单 30 分钟无人接单自动转派备用抢修班组并通知旗县应急值班室
- 黑启动演练期间常规巡检自动挂起，演练结束后自动恢复
- 抢修失败时生成复盘工单并支持负荷切至备用储能单元

## 启动方式

```bash
go run . -config config.json
```

服务默认监听 `0.0.0.0:53702`。首次启动会自动播种示例设备、班组和备件数据。

## 主要接口

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/api/v1/equipment` | 注册设备 |
| GET  | `/api/v1/equipment` | 设备列表 |
| POST | `/api/v1/teams` | 注册班组 |
| GET  | `/api/v1/teams` | 班组列表 |
| POST | `/api/v1/parts` | 登记备件库存 |
| GET  | `/api/v1/parts` | 备件库存快照 |
| POST | `/api/v1/workorders` | 创建工单（异常上报） |
| GET  | `/api/v1/workorders` | 工单列表 |
| GET  | `/api/v1/workorders/{id}` | 工单详情 |
| POST | `/api/v1/workorders/{id}/accept` | 班组接单 |
| POST | `/api/v1/workorders/{id}/parts` | 领取备件 |
| POST | `/api/v1/workorders/{id}/dispose` | 开始处置 |
| POST | `/api/v1/workorders/{id}/submit` | 回传检测数据与处置结论 |
| POST | `/api/v1/workorders/{id}/review` | 调度复核 |
| POST | `/api/v1/workorders/{id}/close` | 关单 |
| POST | `/api/v1/workorders/{id}/fail` | 抢修失败（生成复盘工单） |
| POST | `/api/v1/workorders/{id}/switch-load` | 负荷切换至备用储能单元 |
| POST | `/api/v1/drills` | 启动黑启动演练 |
| GET  | `/api/v1/drills` | 演练列表 |
| POST | `/api/v1/drills/{drill_id}/stop` | 结束演练 |
| GET  | `/api/v1/notifications` | 通知列表 |
| GET  | `/health` | 健康检查 |

## 端口

`53702`（可通过 `GRIDOPS_PORT` 环境变量覆盖）

## 测试方法

```bash
go fmt ./...
go mod tidy
go mod verify
go build ./...
go test -timeout=120s -count=1 ./...
```

## Docker

```bash
# 构建（支持 amd64 与 arm64）
docker build -t ejina-gridops .

# 运行
docker run -p 53702:53702 ejina-gridops

# 多架构构建
docker buildx build --platform linux/amd64,linux/arm64 -t ejina-gridops .
```

## 配置

配置文件为 JSON 格式（默认 `config.json`），支持环境变量覆盖：

| 环境变量 | 说明 |
|----------|------|
| `GRIDOPS_PORT` | 监听端口 |
| `GRIDOPS_STORE_PATH` | 状态持久化文件路径 |
| `GRIDOPS_ESCALATION_TIMEOUT_MIN` | 特急升级超时（分钟） |
| `GRIDOPS_LOADSWITCH_TIMEOUT_MIN` | 负荷切换超时（分钟） |
| `GRIDOPS_CHECK_INTERVAL_SEC` | 后台检查间隔（秒） |

## 严重度分级规则

| 故障类型 | 普通 | 紧急 | 特急 |
|----------|------|------|------|
| 电压越限 | <8% | ≥8% | ≥15% |
| 温度超阈值 | <10°C | ≥10°C | ≥20°C |
| 通信中断 | <10min | ≥10min | ≥30min |

## 工单状态流

```
created → dispatched → accepted → parts_collected → disposing → data_submitted → reviewed → closed
                ↓                                                      ↓
            escalated                                            (复核驳回 → disposing)
                ↓                                                      ↓
            accepted                                            failed → switch-load → closed
                                                                     ↓
                                                                  复盘工单生成

任意活跃状态 → suspended（黑启动挂起）→ 自动恢复原状态
```
