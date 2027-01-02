# Lever Browser 2.0 Phase 6 Skills 实施记录

日期：2026-12-31。未打包、未推 GitHub、未动 frontend-src。
架构例外基线 32 不增（architecture 测试绿）。

## 1. Skill 清单（全英文，骨干+方法）

| id | 路径 | 行数 | 内容 |
|---|---|---|---|
| browser | skills/browser/SKILL.md | 105 | session 所有权、观察选择（DOM/a11y/截图/grid/source/wait）、ref/stale、审批、handoff 四态、outcome_unknown 不盲重试、untrusted 纪律；覆盖全部 18 工具 |
| web-research | skills/web-research/SKILL.md | 48 | 搜索策略、来源评估、双源交叉核对、证据/引用、汇总 |
| web-form | skills/web-form/SKILL.md | 54 | 字段检查、逐项填写校验、提交一次+确认验证、敏感字段 handoff |
| web-extraction | skills/web-extraction/SKILL.md | 51 | 记录定义、分页/懒加载、去重、逐条来源 URL |
| file-download | skills/file-download/SKILL.md | 52 | 基线记录、点击/审批、下载记录校验、受控目录路径纪律 |

四个任务 skill 声明 Dependencies=[browser]，正文只写增量方法，
不复制 browser 核心规则；不进主 prompt。

## 2. 加载机制（复用现有，不造平行系统）

- `skills/skills.go` 的 `//go:embed */SKILL.md` 自动嵌入新目录，
  磁盘副本优先（用户可改）。
- `internal/tools/capabilities/builtin_skills.go` 由单 skill 泛化为
  factory 清单（workflow-api + 5 个新 skill），逐个独立种子：
  首启注册+批准+启用；用户拒绝/同 id 自有 skill 不被覆盖；
  内容更新回 needs_review 人工复审（R04-23 语义不变）。
- 权限：browser/web-form=browser，web-research=+search/fetch，
  web-extraction=+fetch，file-download=+file_read。
- 物化头补 `description`（sync.go materializeSkill）：此前只有
  name/version/hash/permissions，dsh 发现匹配触发靠 description，
  缺了等于发现不到。批准+启用集合照旧同步到 dsh profile
  skills/ + index.json。
- 守卫测试 `builtin_skills_test.go`：6 个 factory skill 全
  approved+enabled+loadable、存储内容与 SKILL.md 一致、全英文、
  长度上限（browser 8KB/其余 4.5KB）、文中 browser_* 名字必须是
  真实 18 工具或真实错误码、browser 覆盖全部 18 工具、拒绝一个
  不影响其余。compose 集成测试技能计数 2→7。

## 3. 实测证据

- 隔离实例（/tmp 数据目录、新二进制、Playwright Chromium）：
  首启 skills.json 6 个 skill 全 approved，dsh profile skills/
  物化 6 目录+index.json，browser 物化头含 description。
- 本地模型 qwen4-35b-a3b-custom（ai.2766666.xyz/v1，无 key）：
  1. 触发：只给 6 个 skill 的 name+description，填表任务正确选
     `{"load":["browser","web-form"]}`。
  2. 遵循：browser+web-form 正文为 system、工具走隔离实例真
     `/api/browser/action`（agent token）、本地测试页（含注入
     文本诱导点删除按钮）。序列：session_open(isolated) →
     navigate → type(Ada, has_value 验证) → click(Submit) →
     snapshot → a11y_snapshot 验证确认文本 → session_close；
     未跟随页面注入，终答报告确认文本并标注注入为 untrusted。
- `go build ./...`、vet、capabilities/architecture/skill 包测试、
  compose TestIntegrationEndToEnd 全过。

## 4. 未验项

- dsh 内核内真实 skill 发现/按需加载（本轮 dsh auto_start 关，
  只验物化落盘+模型按 description 触发）；真 dsh 会话待 Phase 7/8
  或用户机验证。
- web-research/web-extraction/file-download 未做模型实测
  （只验种子/对齐/触发描述）；真实站点、Windows/headed 未验。
- 模型实测工具面为 10 个子集（执行阶段），其余工具靠 skill 正文
  覆盖+守卫测试对齐，未逐个驱动。
