# Lever Browser Worker

Node Worker，用 playwright-core 管理浏览器生命周期，由 Go Browser Manager
通过 JSON-lines stdio 协议驱动。Go 侧把本目录文件与 playwright-core
（解压到本目录 `node_modules/`）一并 `go:embed`，运行时落盘后以
`node worker.mjs` 启动；Worker 用 `createRequire` 从同目录
`node_modules` 解析 playwright-core，不依赖全局安装。

## 协议

一行一个 JSON 对象：

- stdin 请求：`{"id": number, "method": string, "params": object}`
- stdout 响应：`{"id": number, "ok": true, "result": any}` 或
  `{"id": number, "ok": false, "error": {"code": string, "message": string}}`
- stdout 事件：`{"event": string, "pageId"?: string, "method"?: string, "params"?: any}`
- stderr 只打日志，绝不写协议数据。

### 方法

| 方法 | 参数 | 结果 |
| --- | --- | --- |
| `ping` | `{}` | `{worker, version, playwrightCore}`（版本拿不到为 `"unknown"`） |
| `session_open` | `{pageId, kind, profileDir?, headless, channel?, executablePath?, args?, proxy?, downloadDir?, url?, viewport?, userAgent?}` | `{pageId, url, title, browserVersion, navError?}` |
| `session_close` | `{pageId}` | `{closed: true}`（幂等） |
| `cdp` | `{pageId, method, params}` | CDP `send` 的 result；page 不存在时 error code 为 `page_not_found` |
| `page_info` | `{pageId}` | `{url, title}` |
| `list_pages` | `{}` | `{pages: [{pageId, url, title, kind}]}` |
| `probe` | `{channel?, executablePath?, headless: true, args?}` | `{ok: true, browserVersion, executablePath}`；失败 error 带原始 message（截断 500 字） |
| `shutdown` | `{}` | 有序关全部 context、browser，响应后进程退出 |

### 事件

- `{"event": "cdp", "pageId", "method", "params"}`：该页 CDP 会话的全部
  事件转发。下载也合成成这一形状上报：
  `Browser.downloadWillBegin`（`{guid, url, suggestedFilename, frameId: ""}`）
  与 `Browser.downloadProgress`
  （`{guid, state: "completed"|"canceled", receivedBytes, totalBytes}`），
  文件 `saveAs` 到会话的 `downloadDir`（文件名 sanitize 防路径穿越，
  重名加 ` (n)` 后缀；未给 `downloadDir` 则取消下载）。
- `{"event": "page_closed", "pageId"}`：页面/context 被关闭、浏览器断开，
  或 isolated 启动参数变化导致旧共享 browser 被关（其上会话逐个上报）。
  主动 `session_close` / 同 pageId 重开 / `shutdown` 不发，避免旧事件
  误杀新会话。

### 会话语义

- `kind: "isolated"`：共享一个 `chromium.launch` 的 browser（headless /
  channel / executablePath / args 一致时复用，参数变化先有序关旧的，
  其上 isolated 会话随之结束），每会话独立 `newContext`
  （`acceptDownloads: true`，可带 proxy / viewport / userAgent），
  绝不共享 userDataDir。
- `kind: "persistent"`：`chromium.launchPersistentContext(profileDir)`
  独占该 profile（必填），取 `pages()[0]` 或新建页。
- 同 `pageId` 重复 `session_open` 先关旧会话。
- `url` 非空且非 `about:blank` 时 `goto`（`domcontentloaded`，30s 超时）；
  失败不抛错，页面保留（错误页可截图），结果带 `navError`。
- `channel`（`"chrome"` / `"msedge"`）与 `executablePath` 互斥时
  `executablePath` 优先。`args` 透传，但过滤 `--user-data-dir` 与
  `--remote-debugging-*`。
- 关闭永远有序：context → browser，单步 5s 超时兜底，禁止随意 kill。
  SIGTERM / SIGINT / stdin EOF 时尽力有序关闭后退出。
- 所有错误结构化返回，不崩进程；`uncaughtException` 记录到 stderr 后继续。

## 单独调试

```bash
cd internal/tools/browser/worker
npm install            # 仅本地调试需要；正式交付由 Go 解压 playwright-core
node worker.mjs
```

然后逐行喂 JSON，例如：

```json
{"id":1,"method":"ping","params":{}}
{"id":2,"method":"probe","params":{"headless":true}}
{"id":3,"method":"session_open","params":{"pageId":"p1","kind":"isolated","headless":true,"url":"https://example.com"}}
{"id":4,"method":"cdp","params":{"pageId":"p1","method":"Runtime.evaluate","params":{"expression":"document.title","returnByValue":true}}}
{"id":5,"method":"list_pages","params":{}}
{"id":6,"method":"session_close","params":{"pageId":"p1"}}
{"id":7,"method":"shutdown","params":{}}
```

指定本机浏览器可用 `executablePath`（优先）或 `channel: "chrome"`；
无沙箱环境（如 root 容器）可在 `args` 里加 `"--no-sandbox"`。
