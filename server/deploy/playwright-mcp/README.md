# Playwright MCP 挂载说明（P2-04 评估 / P2-10 决策记录）

## 结论（先说）

**主路径用 Go 直连 CDP**（`internal/browser`，已实现：有头 Edge/Chromium、独立 profile、
CDP 仅 127.0.0.1、编号元素快照 + `snapshot_id` 防过期、8 个工具、高风险动作审批标记、
按需单张截图不推流）。Playwright MCP 保留为**可选挂载**，不作为默认依赖。理由：

1. **资源**：Playwright MCP = Node 进程 + Playwright 驱动 + 浏览器，在模型已占 ~30GB 的
   机器上多一个常驻 Node 运行时与 Go 直连 CDP（零额外进程）差距明显；且其浏览器
   生命周期/闲置回收不受我们的资源门控管理。
2. **安全面**：Playwright MCP 工具面远大于 8 个（evaluate 任意 JS、文件上传、
   cookie/storage 访问等），与「模型只回编号操作、高风险需审批、Cookie 不给模型」
   的策略冲突；要安全使用必须再包一层工具白名单与审批，等于重做一遍策略层。
3. **可控性**：Go 直连时导航 SSRF 检查、下载隔离限大小、动作日志脱敏都在我们
   代码里；经 MCP 时这些只能靠配置与信任上游实现。
4. **未实测风险**（清单 P2-04 标注）：Playwright MCP 在 dsh/cordis 上的实际挂载、
   编号元素质量、资源占用均未验证。Go CDP 路径已用 fake CDP server 做协议级测试。

若后续实测发现 Go CDP 编号快照在复杂 SPA 上质量不足，再评估切换/并行挂载。

## 可选挂载配置片段（未验证，启用前需审批）

安装与挂载都属于「装 MCP」高风险动作：首次批准 + 哈希/版本锁定后才可启用，
不要用 `@latest` 裸跑。固定版本示例（版本号以启用时实际审核的为准）：

MCP server 定义（stdio 形态，供 dsh/cordis 或其它 MCP host 引用）：

```json
{
  "mcpServers": {
    "playwright": {
      "command": "npx",
      "args": [
        "-y", "@playwright/mcp@<PINNED_VERSION>",
        "--browser", "msedge",
        "--user-data-dir", "<DATA_DIR>/browser-profile-playwright",
        "--output-dir", "<DATA_DIR>/browser-output",
        "--caps", "core"
      ],
      "env": {}
    }
  }
}
```

关键参数说明：

- **不要加 `--headless`**：用户要求有头浏览器，可见、可接管。
- `--browser msedge`：用系统 Edge，避免 Playwright 再下载一份 Chromium（省磁盘/内存）；
  无 Edge 的机器改 `chromium` 并接受其浏览器下载体积。
- `--user-data-dir`：必须指向独立 profile，**禁止**指向用户日常浏览器 profile
  （cookie 不给模型、不污染日常登录态）。
- `--caps core`：只开核心能力；不要开 `pdf`/`vision`/文件上传等扩展能力，
  更不要开启允许任意代码执行的工具。启用后仍须在 Agent 侧做工具白名单：
  只放行 navigate/snapshot/click/type/wait/screenshot 等价物，
  evaluate、cookie/storage、文件上传一律拒绝。
- 不配置 `--host/--port` 对外监听：只用 stdio，避免多一个网络入口；
  如必须用 HTTP 形态，只绑 127.0.0.1 并加鉴权。

## 启用前检查单

- [ ] 固定 `@playwright/mcp` 版本并记录哈希，更新需复审
- [ ] 独立 profile 目录已建（0700），与 Go CDP 的 profile 分开
- [ ] 工具白名单生效：evaluate/cookie/上传类工具对模型不可见
- [ ] 高风险动作（支付/删除/发送/密码输入）仍走审批卡
- [ ] 实测：打开页面取编号快照、登录表单类页面操作、闲置资源占用
- [ ] 回滚：卸载挂载即回到 Go CDP 主路径，无数据迁移

## 未验证说明

以上配置片段按 Playwright MCP 上游文档编写，**未在本机实际挂载验证**
（P2-04 尖峰项未做）。参数名以启用时上游 README 为准。
