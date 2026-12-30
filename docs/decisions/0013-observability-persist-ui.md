# ADR-0013 可观测落盘 + 前端页面 + 侧栏滚动

日期：2026-12-29
状态：已接受

## 决策
1. Recorder 落盘：有界 JSONL（dataDir/observability.jsonl，0600），保留 10000 条/7 天；Add 非阻塞入队、单 writer goroutine append、队列满丢磁盘副本计数、写失败计数+日志节流+自动重开自愈；启动加载历史进 ring，坏行跳过；裁剪重写走 atomicfile。备份不含该文件（7 天可观测数据非状态）。
2. 前端可观测：诊断页接 GET /api/observability，汇总卡/分模型表/审批审计/调用链列表，task/workflow/kind/errors 过滤；复用令牌与现有类。
3. 左侧功能栏：.rail overflow-y auto + 细滚动条，正常高度无滚动条，小窗口可滚动不压扁按钮；移动端横栏不受影响。

## 验证
全量 go test 过；隔离启动截图 18-observability/19-rail-small；重启后 API 查回重启前记录（records at 早于 generated_at）。
