package api

import "strings"

// Bilingual error surface (English mode): writeErr is the single
// exit point for API errors, so high-frequency Chinese messages
// are translated here once instead of at ~100 call sites. The
// wire shape follows the existing writeErrUser split: message =
// English (agent-facing and English UI), user_message = Chinese
// UI wording. The frontend picks by interface language; Chinese
// mode is unchanged. Untranslated dynamic messages (with ids /
// underlying error text) pass through verbatim in both fields —
// detail beats a generic translation.
var errMsgEN = map[string]string{
	"请求体不是合法 JSON":         "Request body is not valid JSON",
	"请求体不是合法 JSON 或超过大小上限": "Request body is not valid JSON or exceeds the size limit",
	"凭据不正确":                "Incorrect credentials",
	"模型客户端未就绪":             "Model client is not ready",
	"附件不存在":                "Attachment not found",
	"尚未设置密码，请先完成初始化设置":     "No password set yet; complete first-time setup first",
	"密码已设置，不能重复初始化":        "Password already set; setup cannot be repeated",
	"创建会话失败":               "Failed to create session",
	"zip 包超过 20MB 上限，已拒绝":  "Zip package exceeds the 20MB limit; rejected",
	"配方不存在":                "Recipe not found",
	"run_workflow 需 recipe_id / workflow_id / nodes 之一（画布当前内容用 run_current）": "run_workflow needs one of recipe_id / workflow_id / nodes (use run_current for the current canvas)",
	"请求超过上限，已拒绝":                "Request exceeds the size limit; rejected",
	"请求超过上限，已拒绝（配方本身上限 1MB）":    "Request exceeds the size limit; rejected (recipe limit 1MB)",
	"请求超过上限，已拒绝（zip 本身上限 20MB）": "Request exceeds the size limit; rejected (zip limit 20MB)",
	"配方超过 1MB 上限，已拒绝":           "Recipe exceeds the 1MB limit; rejected",
	"导入内容超过 10MB 上限":            "Import exceeds the 10MB limit",
	"需要 {id}":                   "Expected {id}",
	"需要 {enabled: bool}":        "Expected {enabled: bool}",
	"需要 {path}":                 "Expected {path}",
	"Host 不在白名单内":               "Host is not in the allowlist",
	"Origin 不在白名单内":             "Origin is not in the allowlist",
	"内部错误已恢复，请重试":               "Internal error recovered; please retry",
	"agent token 不正确":           "Incorrect agent token",
	"agent token 无权调用此接口（审批决定/权限设置/能力批准/设置类只能由主人会话操作）": "Agent token may not call this endpoint (approval decisions, permission settings, capability approval and settings are owner-session only)",
	"未登录或会话已过期":              "Not logged in or session expired",
	"前端构建产物缺失":               "Frontend build assets are missing",
	"初始化只能在本机进行":             "Setup can only be done on this machine",
	"一次性码不存在，请重启服务后查看数据目录":   "One-time code not found; restart the service and check the data directory",
	"一次性码不正确":                "Incorrect one-time code",
	"无法读取密码文件":               "Cannot read the password file",
	"远程访问必须先在本机注册 TOTP 第二因素": "Remote access requires registering a TOTP second factor on this machine first",
	"请输入 TOTP 验证码":           "Enter the TOTP code",
	"拒绝必须填写原因（会记入审批历史，并反馈给 agent 调整方案）":    "A rejection reason is required (recorded in approval history and fed back to the agent)",
	"缺少 approval_id 或 workflow_id+node_id": "Missing approval_id or workflow_id+node_id",
	"拒绝必须填写 reason":                        "Rejection requires a reason",
	"事件流不可用":                               "Event stream unavailable",
	"2FA 注册只能在本机进行":                        "2FA enrolment can only be done on this machine",
	"Wiki 条目不存在":                           "Wiki entry not found",
	"缺少 file 字段":                           "Missing file field",
	"缺少 file 字段（zip 文件）":                   "Missing file field (zip file)",
	"node_id 不能为空":                         "node_id must not be empty",
	"message 不能为空":                         "message must not be empty",
	"client_id 必填且不超过 80 字":                "client_id is required and must be at most 80 characters",
	"自定义节点不存在":                             "Custom node not found",
	"存储未就绪":                                "Storage is not ready",
	"浏览器未就绪":                               "Browser is not ready",
	"浏览器管理器未就绪":                            "Browser manager is not ready",
	"一次最多导入 100 个自定义节点":                    "At most 100 custom nodes per import",
	"请求体须为 JSON {zip_base64}, multipart file, 或 application/zip 原始字节": "Request body must be JSON {zip_base64}, a multipart file, or raw application/zip bytes",
	"zip_base64 不是合法 base64 或为空":                                      "zip_base64 is not valid base64 or is empty",
}

// errMsgENPrefixes translates dynamic messages by their fixed
// Chinese prefix, keeping the dynamic tail (id / error text).
var errMsgENPrefixes = []struct{ zh, en string }{
	{"上传解析失败（单文件上限 200MB）: ", "Upload parsing failed (200MB per file): "},
	{"上传解析失败或超过上限：", "Upload parsing failed or over the limit: "},
	{"请求体不是合法的自定义节点定义 JSON：", "Request body is not valid custom-node definition JSON: "},
	{"请求体不是合法的自定义节点 JSON：", "Request body is not valid custom-node JSON: "},
	{"文件不是合法的自定义节点 JSON：", "File is not valid custom-node JSON: "},
	{"未知 action ", "Unknown action "},
	{"view 须为 ", "view must be "},
	{"zip 解压到受管目录失败：", "Failed to extract zip into the managed directory: "},
	{"保存浏览器设置失败：", "Failed to save browser settings: "},
}

// translateErrMsg returns the English rendering of a known
// Chinese API error message, or "" when untranslated.
func translateErrMsg(msg string) string {
	if en, ok := errMsgEN[msg]; ok {
		return en
	}
	for _, p := range errMsgENPrefixes {
		if strings.HasPrefix(msg, p.zh) {
			return p.en + strings.TrimPrefix(msg, p.zh)
		}
	}
	// unavailable(w, what): "<what> 未就绪" — what itself is a
	// Chinese feature name; keep it, translate the suffix.
	if strings.HasSuffix(msg, " 未就绪") {
		return strings.TrimSuffix(msg, " 未就绪") + " is not ready"
	}
	return ""
}
