# Lever 前端架构审计（2026-12-29，只读）

范围：`frontend-src/src` 全部 16 个文件，7031 行。结论先行：后端 Go 按包分层尚可，前端是欠账集中地——巨型组件、CSS 三处混用、设计令牌半成品、状态与面板靠补丁协调。以下每条带证据（文件/行数/计数，2026-12-29 实测）。

## 1. 巨型组件：两个文件占一半

| 文件 | 行数 | script | template | style |
|---|---|---|---|---|
| components/Canvas.vue | 1936 | ~1089 | ~478 | ~367 |
| App.vue | 1877 | ~1253 | ~615 | 6 |
| components/Chat.vue | 973 | ~617 | ~128 | ~226 |
| nodeSchema.js | 503 | — | — | — |
| style.css | 426 | — | — | — |
| lib.js | 324 | — | — | — |
| components/NodeParams.vue | 209 | | | |
| components/NodeCard.vue | 166 | | | |

- Canvas + App = 3813 行，占前端 54%。Canvas 一文件装：Vue Flow 画布、dock 工具栏、节点库二级/三级、配方面板、能力面板、自定义节点表单、导入导出、长按抖动。改一个菜单要在 1936 行里定位。
- 函数数：App 168 个、Canvas 156 个、Chat 89 个（正则粗计）。单文件认知负荷过高，子 agent 改动易误伤邻域（v0.31 菜单位置/消失逻辑两轮返工即例证）。
- App.vue 的 `<style scoped>` 只有 6 行，615 行 template 里塞了 126 处内联 `style="`——样式不在样式层，在标记里。

## 2. CSS 三处混用 + 重复配方

样式来源三处并存：

1. 全局 `style.css`（426 行，含两个 `:root` 块：style.css:3 与 :132，令牌分两处定义）；
2. 组件 `<style scoped>`（Canvas 367 行、Chat 226 行、NodeCard、NodeParams；Chat 另有 2 个非 scoped `<style>` 在 Chat.vue:925/946）；
3. 内联样式：`style="` 共 188 处（App 126、Canvas 46、NodeCard 10、NodeParams 5、Chat 1），`:style` 绑定另有 27 处。

重复/漂移证据：

- `backdrop-filter`（液态玻璃核心）出现在 4 个文件共 16 处，各写各的模糊/饱和参数；v0.31 才硬抽 `.glass` 类（仅 Canvas.vue 有定义），App/Chat/style.css 仍是旧配方——画风割裂的根源。
- 硬编码颜色 49 种不同 hex；`#fff` 46 次、`#d92d20` 15 次、`#38bdf8` 11 次、`#c0392b` 8 次——同一语义（危险红）至少 `#d92d20/#c0392b/#e5484d/#e06565` 四种写法。
- rgba 阴影色 `rgba(20,20,30,.10)` 5 次、`.12` 3 次、`.07` 2 次，`rgba(10,10,25,*)` 又一套——阴影无令牌。
- border-radius：999px 29 次、50% 20 次、12px 15 次、10px 9 次、9px 8 次、99px 8 次、14px 8 次、16px 4 次、8px 3 次……所谓“圆角三档”只在新代码里成立（`var(--r-pill/--r-panel/--r-card)` 各仅 3 次），存量是 10+ 种半径混用；999px 与 99px 同义两写。
- padding 取值 100 种不同组合；font-size 有 8/9/10/11/11.5/12/12.5/13/14/14.5/15/16/17/19/26px 共 15 档，无字号阶梯。
- z-index 散布 1–99 共 21 个不同值，无层级令牌（谁压谁靠试）。
- `.chip` 在 style.css 与 Canvas.vue 各定义一份；同名类跨文件靠 scoped 隔离，语义已漂移。

## 3. 设计令牌：半成品

- 已有：`--bg/--surface/--ink/--muted/--line/--accent/--ok/--warn/--err/--glass/--shadow/--r/--mono` + 深色主题覆盖（style.css:3-9），`--ease/--spring/--spring-soft`（:132-133）。`var(--` 引用共 443 处，说明令牌被用起来了。
- 缺失：间距、字号、圆角档位（仅新代码）、阴影档位、玻璃配方（模糊/饱和/高光边）、类别色、端口色、z-index 层级、动画时长档位。
- 动画曲线漂移：`cubic-bezier(.22,1.25,.36,1)` 14 次、`(.22,1.4,…)` 8 次、`(.22,1,…)` 6 次，另有 1.15/1.18/1.3/1.32/1.35/1.5 各 1–2 次——同一“苹果弹性”有 9 种过冲量，`--spring` 令牌（1.32）与实际最常用值（1.25）还不一致。
- `@keyframes` 31 个散在 4 文件（Canvas 9、style.css 11、NodeCard 6、Chat 4），命名无规范（pillIn/panelIn/paneIn/menuIn/histIn/viewIn/cardIn…），同类入场动画多份实现。
- 深色主题只覆盖令牌层；硬编码色（49 种）不随主题，Chat.vue:916 还要 `:global([data-theme=dark])` 打补丁。

## 4. 状态管理散落，无 store

- 无 Pinia/Vuex（package.json 依赖仅 vue/@xyflow/vue/katex）。状态靠 App 持有 + props/emits 下传：Canvas props 10 个、emits 12 个（Canvas.vue:15-16），NodeParams emits 5 个。
- ref/reactive/computed/watch：App 17/14/13/2，Canvas 27/0/18/8，Chat 8/5/11/2。跨组件共享状态（节点、边、选中、缺失能力、子图栈）全靠 props 钻取 + `update:*` 事件回写，App 是事实上的上帝组件。
- 副作用散落：`setInterval` 8 处、`setTimeout` 20 处、`addEventListener` 12 处（App/Canvas/agentUi/main 四文件）、`localStorage` 32 处引用无统一封装（key 命名、序列化、配额失败各写各的；P2-12 聊天历史明文+配额静默即此）。
- API 调用无客户端层：`fetch(/api(` 97 处（App 74、Canvas 15、Chat 5、lib 2、agentUi 1），错误处理/鉴权过期/重试每处自理。

## 5. 面板互斥靠补丁（v0.31 实证）

- Canvas.vue:20-52 是事后补的面板协调：`pickerOpen/pickerCat/pickerClosing/pickerL3Closing/recipesClosing/capClosing` 六个布尔 + `panelTimer/pickerLeaveTimer` 两个定时器 + `panelIsOpen/panelSetClosing/panelSetOpen/closePanel/openPanel/togglePanel` 六函数，用字符串 name 分发、cap 面板状态还不在本地（`props.sideOpen` + emit 回 App）——同一协调器管三种不同所有权的状态。
- 每个新面板要改协调器三处（IsOpen/SetClosing/SetOpen）+ 模板动画类；动画时长 180/200ms 等魔法数散在 setTimeout 里，与 CSS transition 时长双处维护，易失同步。
- 消失规则（0.5s 只关三级）靠 mouseleave 定时器 + 焦点判断（Canvas.vue:57-67），无统一“悬浮意图”抽象；触摸端无对应路径。

## 6. 类型/契约缺失

- 纯 JS，无 TypeScript（package.json 无 typescript，src 无 .ts/.d.ts）。props 只写构造器类型（`nodes:Array, selected:String`），节点/边/配方/自定义定义等核心结构无形状定义，靠 nodeSchema.js（503 行）运行时校验兜底。
- 前后端契约靠手写对齐：nodeSchema.js 与 Go 侧 workflow/customnode 双份维护节点类型/端口/参数规则，漂移靠测试与真机发现（P2 多条源于此，如 search query 必填矛盾、DTO 丢 branch）。
- 唯一前端测试 nodeSchema.test.mjs（99 行，8 用例）；组件无测试，回归靠截图+真机。
- 版本号漂移：package.json version 仍 0.30.0，产品已 v0.31。

## 7. 其他

- i18n.js 89 行但文案大量硬编码中文在 template（t() 覆盖不全），双语靠后补。
- markdown.js/lib.js/agentUi.js 职责边界模糊（lib 324 行杂物间：节点类型、工具函数、API 混装）。
- 无 lint/format 配置（无 eslint/prettier），代码风格靠人（及 agent）自觉，单行多语句、压缩式 CSS 普遍，可读性差。
- 正面：无 TODO/FIXME/console 残留；NodeCard/NodeParams 拆分合理（166/209 行）是正确方向；令牌与 .glass 已起步。

## 结论

弊端排序：①巨型组件（Canvas/App）②CSS 三处混用+配方重复 ③令牌半成品（间距/字号/圆角/阴影/玻璃/层级/时长缺失）④无 store、props 钻取+副作用散落 ⑤面板协调补丁式 ⑥无类型与契约单一来源。修复方案见主文档（方案.md）下半部分：先令牌层、再拆 Canvas、面板管理器、状态收拢，分步可回滚，每步截图回归。
