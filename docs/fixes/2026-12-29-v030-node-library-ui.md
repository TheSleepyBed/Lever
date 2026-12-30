# v0.30 节点库改版（用户标注图）

- 节点库双栏：右侧类别胶囊列（底部「自定义节点」大按钮），
  左侧当前类别节点网格；悬停类别即切换；鼠标离开两栏 0.5s
  自动消失；点 + 打开后不自动收回；Esc 关闭；自定义表单
  打开时不自动消失。
- 视觉与画布节点一致：液态玻璃面板（同配方/能力面板配方），
  节点卡同款彩色标题条+圆角+阴影；悬浮上浮+光晕，悬浮
  超过 2s 显示简介 tooltip（NODE_TYPES 新增 desc）；类别
  选中放大动画；画布节点选中 pop 动画。
- 长按节点 500ms 进入 iOS 式抖动模式：节点摇晃、右上角
  红色 ✕ 删除；点空白/Esc 退出；移动超过 6px 或开始拖动
  取消长按，不误触发。
- 自定义节点导入/导出：界面新建/导入 JSON/导出全部/单个
  导出；后端 GET /api/custom-nodes/export(?id=)、
  POST /api/custom-nodes/import（批量、逐条结果、agent
  token 可导入但 pending 待主人批准，approve 仍主人专属）。
- skills/workflow-api/SKILL.md 新增自定义节点 API 一节。

验证：frontend npm run build 通过；go test internal/api +
internal/customnode 通过。未做：真机截图/触摸长按手感。
