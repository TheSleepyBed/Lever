# v0.22 Failed to fetch 全挂修复

## 症状
真机 v0.21：导入 zip 预览、载入画布模板、聊天全部 Failed to fetch，
什么都干不了。页面能打开（旧标签页 SPA），模板列表曾加载成功。

## 根因
后端进程已死，浏览器网络层拒绝连接——不是 CORS/鉴权/超时
（那些都有具体文案）。致命点是 v0.21 诊断分类引入的共享 map 并发写：

- `internal/obs/bus.go` Publish 把同一个 `Event.Data` map 发给所有订阅者；
- 每标签页两条 `/api/events` SSE（App.vue + agentUi.js）+ notifyBridge
  同时持有同一 map；
- SSE handler 对每条事件再 `ev.Normalize()`，直接写 Data[level/code/source]；
- 并发 map read/write 在 Go 里是 fatal error，recover 救不了，进程直接崩，
  双击的控制台窗口随之关闭，用户只看到全站 Failed to fetch。

已用 race detector 复现（两订阅者 Normalize+Marshal 同一 map 必报
DATA RACE），修复后同测试转绿并保留为回归测试
`internal/obs/bus_concurrent_test.go`。

## 修复
1. bus Publish 克隆 Data 后 Normalize，每订阅者再克隆一份私有副本；
   调用方 map 不被修改。SSE handler 不再二次 Normalize。
2. 后台循环（scheduler/core/notify/resource/watchdog/backup/cron）
   全部 safeGo：panic 恢复+记日志+发诊断事件+2 秒后重启单循环，
   不拖死 HTTP 服务。
3. main 顶层 recover + 退出原因写 `lever-crash.log`，崩溃不再无声消失。
4. `start-lever.bat` / `start-lever.sh` 自愈启动器：进程异常退出 3 秒后
   自动重启；单实例锁等待旧实例退出最多 15 秒，避免重启竞态误退。
5. 前端健康自愈：任何网络层 fetch 失败触发后端断连横幅，
   `/healthz` 每 5 秒探活，恢复后自动重拉状态并提示；
   EventSource 断开自动重连（旧版关掉就永不再连）。
6. 模板载入详情 fetch 失败时回退列表数据（列表已含 nodes/edges/params），
   不再无 catch 卡死；模板列表加载失败给明确 toast。
7. 聊天 SSE 加 10 秒心跳 + emit 写锁，静默等待不再像断连，
   并发写 ResponseWriter 不再竞态。

## 验证（真模型 ai.2766666.xyz）
- go vet 过；go test ./... 全过；go test -race ./internal/obs/ 过。
- 前端 build 过；双二进制重编（-trimpath -s -w）。
- 隔离实例真模型聊天 SSE：reasoning+正文 done，7.2s / 3.0s 两轮。
- zip 导入预览 API + UI 文件上传：wf1 预览正常，无 Failed to fetch。
- 模板载入 UI：代码审查模板 5 节点载入画布，红框缺失参数正常。
- 并发压测：2 条 SSE 订阅 + 15 轮 zip/模板/system 全 200，无 panic。
- 杀后端：断连横幅出现；重启后探活自动恢复。
- 截图 24-28（lever-screenshots）。

未验证：Windows 真机（bat 启动器、exe 崩溃日志路径）。

次级隐患同轮修复：内存软限额 128MiB→384MiB（zip/ACP 大分配防 OOM fatal）；
task dispatch GetTask 失败不再 nil 解引用；ACP sessions/usage map nil 守卫。
