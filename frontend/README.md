# Frontend (Vue 3 + Vue Flow)

整站 Vue 3 + @xyflow/vue 重做（方案 A）。源码在 `../frontend-src/`
（App.vue 全视图、components/Canvas.vue 画布、components/NodeCard.vue 节点卡、
lib.js 节点/端口元数据与演示数据、style.css 设计系统）。
`cd ../frontend-src && npm install && npm run build` 产物写入 `dist/`，
Go 以 `//go:embed all:dist` 嵌入，`GET /` + `GET /assets/` 静态服务，
运行时单二进制、Win/Linux 一致。JS bundle ~350KB（gzip ~119KB）。

设计：中性石墨灰 + 单一强调色、毛玻璃顶栏/侧栏、彩色只给节点类型与状态、
字阶拉开、数字等宽、深色模式。画布：Vue Flow 节点拖拽/彩色端口连线
（类型不匹配/成环/重边拒绝）、执行中连线流光、缩放/小地图/适应、
右侧缺失能力/引用模型/节点参数页签、表单运行双模式、让模型现做、
拖入配方 JSON 只预览、导出配方剔密钥、一键示例、模板库。
演示模式 `?demo=1`（可加 view/mode/tab/theme 深链），截图在 `../screenshots-v2/`。
旧单文件版已退役（git 历史/旧包中）。
