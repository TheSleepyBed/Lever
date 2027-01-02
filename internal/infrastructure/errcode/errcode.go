// Package errcode is the single definition site for stable
// machine error codes (P2-3, ADR-0011; CONTRACTS.md: "错误带
// 稳定机器码（集中定义，禁止散落字面量）"). Before this package
// the same vocabulary was spelled as string literals at ~760
// sites: writeErr calls, envelope error_code stamps, tool
// Error.Code fields, custom-node validation codes, canvas
// problem codes, recipe-import item codes.
//
// Values are the historical wire strings, unchanged: front-end,
// persisted envelopes/tasks and tests match on them. Renaming a
// constant is free; changing a value is a contract change.
// Package-local names that predate this package (workflow
// ErrCode*, gateway Class*, state/task/workflow
// EnvelopeNeedsApproval) are aliases of these constants, so
// there is still exactly one spelling of each value.
//
// Not here: status strings (ok/failed/running/...), node
// preset/type names, log event names, JSON keys, and codes
// composed dynamically (e.g. "watchdog_"+overall) — those are
// different vocabularies with their own owners.
package errcode

const (
	AgentTokenFailed     = "agent_token_failed"
	AgentTokenScope      = "agent_token_scope"
	AgentUIBadClient     = "agent_ui_bad_client"
	AgentUIBadParams     = "agent_ui_bad_params"
	AgentUIBadView       = "agent_ui_bad_view"
	AgentUINoWorkflow    = "agent_ui_no_workflow"
	AgentUIUnknownAction = "agent_ui_unknown_action"

	AlreadyExists = "already_exists"
	AlreadySetup  = "already_setup"

	ApprovalRejected   = "approval_rejected"
	ApprovalWaitFailed = "approval_wait_failed"

	ApproveFailed = "approve_failed"

	AuthUnavailable = "auth_unavailable"

	BackgroundLoopPanic = "background_loop_panic"

	BackupFailed       = "backup_failed"
	BackupVerifyFailed = "backup_verify_failed"

	BadAgentToken      = "bad_agent_token"
	BadAtTime          = "bad_at_time"
	BadBase64          = "bad_base64"
	BadBrowserSettings = "bad_browser_settings"
	BadConfirmToken    = "bad_confirm_token"
	BadCount           = "bad_count"
	BadCredentials     = "bad_credentials"
	BadCron            = "bad_cron"
	BadDelay           = "bad_delay"
	BadDSHConfig       = "bad_dsh_config"
	BadExpression      = "bad_expression"
	BadJSON            = "bad_json"
	BadMaxIterations   = "bad_max_iterations"
	BadMethod          = "bad_method"
	BadModelSettings   = "bad_model_settings"
	BadPassword        = "bad_password"
	BadPath            = "bad_path"
	BadPattern         = "bad_pattern"
	BadRequest         = "bad_request"
	BadResponse        = "bad_response"
	BadRole            = "bad_role"
	BadSetupCode       = "bad_setup_code"
	BadSource          = "bad_source"
	BadSubgraph        = "bad_subgraph"
	BadThinking        = "bad_thinking"
	BadUpload          = "bad_upload"
	BadURL             = "bad_url"

	BindingUnresolved = "binding_unresolved"

	BrowserBadAllowlist        = "browser_bad_allowlist"
	BrowserBadKey              = "browser_bad_key"
	BrowserBadMouseAction      = "browser_bad_mouse_action"
	BrowserBadRef              = "browser_bad_ref"
	BrowserBadSelector         = "browser_bad_selector"
	BrowserBadSourceQuery      = "browser_bad_source_query"
	BrowserBadURL              = "browser_bad_url"
	BrowserBlockedCredentials  = "browser_blocked_credentials"
	BrowserBlockedPrivate      = "browser_blocked_private"
	BrowserBlockedScheme       = "browser_blocked_scheme"
	BrowserCDPBadEndpoint      = "browser_cdp_bad_endpoint"
	BrowserCDPClosed           = "browser_cdp_closed"
	BrowserCDPError            = "browser_cdp_error"
	BrowserCDPHandshake        = "browser_cdp_handshake"
	BrowserCDPNotLoopback      = "browser_cdp_not_loopback"
	BrowserCDPUnreachable      = "browser_cdp_unreachable"
	BrowserConsoleError        = "browser_console_error"
	BrowserConnectionLost      = "browser_connection_lost"
	BrowserControlHeld         = "browser_control_held"
	BrowserCoordsOutOfViewport = "browser_coords_out_of_viewport"
	BrowserDisabled            = "browser_disabled"
	BrowserDNSFailed           = "browser_dns_failed"
	BrowserElementDisabled     = "browser_element_disabled"
	BrowserElementGone         = "browser_element_gone"
	BrowserElementObscured     = "browser_element_obscured"
	BrowserFailed              = "browser_failed"
	BrowserGridFailed          = "browser_grid_failed"
	BrowserHTTPError           = "browser_http_error"
	BrowserInvalidParams       = "browser_invalid_params"
	BrowserLaunchFailed        = "browser_launch_failed"
	BrowserNeedsApproval       = "browser_needs_approval"
	BrowserNeedsKernel         = "browser_needs_kernel"
	BrowserNetworkFailed       = "browser_network_failed"
	BrowserNoPage              = "browser_no_page"
	BrowserOutcomeUnknown      = "browser_action_outcome_unknown"
	BrowserNoSnapshot          = "browser_no_snapshot"
	BrowserNavigationFailed    = "browser_navigation_failed"
	BrowserNoViewport          = "browser_no_viewport"
	BrowserNotFound            = "browser_not_found"
	BrowserPageError           = "browser_page_error"
	BrowserProfileFailed       = "browser_profile_failed"
	BrowserProfileIsDaily      = "browser_profile_is_daily"
	BrowserProfileReused       = "browser_profile_reused"
	BrowserScreenshotTooLarge  = "browser_screenshot_too_large"
	BrowserSessionBusy         = "browser_session_busy"
	BrowserSessionClosed       = "browser_session_closed"
	BrowserSessionForbidden    = "browser_session_forbidden"
	BrowserSessionLimit        = "browser_session_limit"
	BrowserSessionNotFound     = "browser_session_not_found"
	BrowserStaleSnapshot       = "browser_stale_snapshot"
	BrowserTimeout             = "browser_timeout"
	BrowserUnavailable         = "browser_unavailable"
	BrowserUploadForbidden     = "browser_upload_forbidden"
	BrowserUnknownTool         = "browser_unknown_tool"
	BrowserWaitTimeout         = "browser_wait_timeout"

	CancelFailed = "cancel_failed"

	Cancelled = "cancelled"

	CandidateFailed = "candidate_failed"

	CanvasError       = "canvas_error"
	CanvasNotRunnable = "canvas_not_runnable"
	CanvasRevConflict = "canvas_rev_conflict"

	CapabilityFailed = "capability_failed"

	ClassifierModelOutput = "classifier_model_output"
	ClassifierNoMatch     = "classifier_no_match"

	CodeExitNonzero   = "code_exit_nonzero"
	CodeTempdirFailed = "code_tempdir_failed"
	CodeTimeout       = "code_timeout"
	CodeWriteFailed   = "code_write_failed"

	CommandNotConfigured = "command_not_configured"
	CommandRejected      = "command_rejected"

	ConditionNoNumber = "condition_no_number"
	ConditionNotMet   = "condition_not_met"

	ConfirmFailed   = "confirm_failed"
	ConfirmRequired = "confirm_required"

	ContextTooLong = "context_too_long"

	CopyFailed = "copy_failed"

	CronFailed = "cron_failed"

	CustomNodeBadCategory            = "custom_node_bad_category"
	CustomNodeBadColor               = "custom_node_bad_color"
	CustomNodeBadCreatedBy           = "custom_node_bad_created_by"
	CustomNodeBadHeader              = "custom_node_bad_header"
	CustomNodeBadIcon                = "custom_node_bad_icon"
	CustomNodeBadID                  = "custom_node_bad_id"
	CustomNodeBadInput               = "custom_node_bad_input"
	CustomNodeBadInputKind           = "custom_node_bad_input_kind"
	CustomNodeBadInputType           = "custom_node_bad_input_type"
	CustomNodeBadInputValue          = "custom_node_bad_input_value"
	CustomNodeBadKind                = "custom_node_bad_kind"
	CustomNodeBadLanguage            = "custom_node_bad_language"
	CustomNodeBadMethod              = "custom_node_bad_method"
	CustomNodeBadOutput              = "custom_node_bad_output"
	CustomNodeBadOutputKind          = "custom_node_bad_output_kind"
	CustomNodeBadOutputType          = "custom_node_bad_output_type"
	CustomNodeBadParam               = "custom_node_bad_param"
	CustomNodeBadParamOption         = "custom_node_bad_param_option"
	CustomNodeBadParamType           = "custom_node_bad_param_type"
	CustomNodeBadParamValue          = "custom_node_bad_param_value"
	CustomNodeBadRetries             = "custom_node_bad_retries"
	CustomNodeBadRole                = "custom_node_bad_role"
	CustomNodeBadSnapshot            = "custom_node_bad_snapshot"
	CustomNodeBadTimeout             = "custom_node_bad_timeout"
	CustomNodeBadURL                 = "custom_node_bad_url"
	CustomNodeBadWorkflow            = "custom_node_bad_workflow"
	CustomNodeBadWorkflowDef         = "custom_node_bad_workflow_def"
	CustomNodeBadWorkflowEdge        = "custom_node_bad_workflow_edge"
	CustomNodeBadWorkflowNode        = "custom_node_bad_workflow_node"
	CustomNodeBadWorkflowNodeType    = "custom_node_bad_workflow_node_type"
	CustomNodeBodyTooLarge           = "custom_node_body_too_large"
	CustomNodeCodeTooLarge           = "custom_node_code_too_large"
	CustomNodeConflict               = "custom_node_conflict"
	CustomNodeDescriptionTooLong     = "custom_node_description_too_long"
	CustomNodeDuplicateInput         = "custom_node_duplicate_input"
	CustomNodeDuplicateOutput        = "custom_node_duplicate_output"
	CustomNodeDuplicateParam         = "custom_node_duplicate_param"
	CustomNodeDuplicateParamOption   = "custom_node_duplicate_param_option"
	CustomNodeDuplicateWorkflowNode  = "custom_node_duplicate_workflow_node"
	CustomNodeEmptyWorkflow          = "custom_node_empty_workflow"
	CustomNodeHashMismatch           = "custom_node_hash_mismatch"
	CustomNodeHashMissing            = "custom_node_hash_missing"
	CustomNodeIDMismatch             = "custom_node_id_mismatch"
	CustomNodeMissingCode            = "custom_node_missing_code"
	CustomNodeMissingID              = "custom_node_missing_id"
	CustomNodeMissingInput           = "custom_node_missing_input"
	CustomNodeMissingParam           = "custom_node_missing_param"
	CustomNodeMissingPrompt          = "custom_node_missing_prompt"
	CustomNodeMissingWorkflow        = "custom_node_missing_workflow"
	CustomNodeMixedExecution         = "custom_node_mixed_execution"
	CustomNodeNameRequired           = "custom_node_name_required"
	CustomNodeNameTooLong            = "custom_node_name_too_long"
	CustomNodeNoOutputs              = "custom_node_no_outputs"
	CustomNodeNoSnapshot             = "custom_node_no_snapshot"
	CustomNodeNotFound               = "custom_node_not_found"
	CustomNodeParamInputCollision    = "custom_node_param_input_collision"
	CustomNodeParamOptionsNotAllowed = "custom_node_param_options_not_allowed"
	CustomNodeParamOptionsRequired   = "custom_node_param_options_required"
	CustomNodeParamTextTooLong       = "custom_node_param_text_too_long"
	CustomNodeParamTooManyOptions    = "custom_node_param_too_many_options"
	CustomNodePendingApproval        = "custom_node_pending_approval"
	CustomNodePendingReview          = "custom_node_pending_review"
	CustomNodePromptTooLarge         = "custom_node_prompt_too_large"
	CustomNodeReservedInput          = "custom_node_reserved_input"
	CustomNodeReservedParam          = "custom_node_reserved_param"
	CustomNodeSecretHeader           = "custom_node_secret_header"
	CustomNodeStoreError             = "custom_node_store_error"
	CustomNodeSubgraphTooDeep        = "custom_node_subgraph_too_deep"
	CustomNodeTimeout                = "custom_node_timeout"
	CustomNodeTooLarge               = "custom_node_too_large"
	CustomNodeTooMany                = "custom_node_too_many"
	CustomNodeTooManyHeaders         = "custom_node_too_many_headers"
	CustomNodeTooManyInputs          = "custom_node_too_many_inputs"
	CustomNodeTooManyOutputs         = "custom_node_too_many_outputs"
	CustomNodeTooManyParams          = "custom_node_too_many_params"
	CustomNodeURLCredentials         = "custom_node_url_credentials"
	CustomNodeWorkflowTooLarge       = "custom_node_workflow_too_large"
	CustomNodeWorkflowTooManyDefs    = "custom_node_workflow_too_many_defs"
	CustomNodeWorkflowTooManyEdges   = "custom_node_workflow_too_many_edges"
	CustomNodeWorkflowTooManyNodes   = "custom_node_workflow_too_many_nodes"
	CustomNodeZipInvalid             = "custom_node_zip_invalid"

	DanglingEdge = "dangling_edge"

	DisableFailed = "disable_failed"

	DispatchFailed       = "dispatch_failed"
	DispatchSubmitFailed = "dispatch_submit_failed"
	DispatchUnavailable  = "dispatch_unavailable"
	DispatchWaitFailed   = "dispatch_wait_failed"

	DocExtractFailed = "doc_extract_failed"
	DocIsDir         = "doc_is_dir"
	DocNotFound      = "doc_not_found"
	DocReadFailed    = "doc_read_failed"
	DocTooLarge      = "doc_too_large"

	DraftFailed = "draft_failed"

	DSHAutostartFailed = "dsh_autostart_failed"
	DSHConfigNotFound  = "dsh_config_not_found"
	DSHDeclineFailed   = "dsh_decline_failed"
	DSHExit            = "dsh_exit"
	DSHNotFound        = "dsh_not_found"
	DSHPathInvalid     = "dsh_path_invalid"

	DuplicateNodeID = "duplicate_node_id"

	EmptyCanvas    = "empty_canvas"
	EmptyContent   = "empty_content"
	EmptyEnvelope  = "empty_envelope"
	EmptyInput     = "empty_input"
	EmptyItems     = "empty_items"
	EmptyObjective = "empty_objective"
	EmptyPrompt    = "empty_prompt"
	EmptyScript    = "empty_script"

	EnrollFailed = "enroll_failed"

	EnvFixFailed = "env_fix_failed"

	Error = "error"

	Event = "event"

	ExecutorError        = "executor_error"
	ExecutorPanic        = "executor_panic"
	ExecutorUnavailable  = "executor_unavailable"
	ExecutorUnresponsive = "executor_unresponsive"

	ExtractNothing = "extract_nothing"

	FetchBadURL             = "fetch_bad_url"
	FetchBlockedCaptcha     = "fetch_blocked_captcha"
	FetchBlockedCredentials = "fetch_blocked_credentials"
	FetchBlockedLogin       = "fetch_blocked_login"
	FetchBlockedPrivate     = "fetch_blocked_private"
	FetchBlockedRisk        = "fetch_blocked_risk"
	FetchBlockedScheme      = "fetch_blocked_scheme"
	FetchDNSFailed          = "fetch_dns_failed"
	FetchFailed             = "fetch_failed"
	FetchHTTPStatus         = "fetch_http_status"
	FetchTimeout            = "fetch_timeout"
	FetchTLSFailed          = "fetch_tls_failed"
	FetchTooManyRedirects   = "fetch_too_many_redirects"
	FetchUnavailable        = "fetch_unavailable"
	FetchUnsupportedType    = "fetch_unsupported_type"

	FileRejected = "file_rejected"

	HandlerPanic = "handler_panic"

	HostNotAllowed = "host_not_allowed"

	HTTPBlocked    = "http_blocked"
	HTTPFailed     = "http_failed"
	HTTPReadFailed = "http_read_failed"

	ImportFailed = "import_failed"

	InternalError = "internal_error"

	InterpreterNotFound = "interpreter_not_found"

	Invalid               = "invalid"
	InvalidCwd            = "invalid_cwd"
	InvalidEnvelope       = "invalid_envelope"
	InvalidEnvelopeStatus = "invalid_envelope_status"
	InvalidInput          = "invalid_input"
	InvalidNode           = "invalid_node"
	InvalidPermissions    = "invalid_permissions"
	InvalidWorkflow       = "invalid_workflow"

	KnowledgeNotFound      = "knowledge_not_found"
	KnowledgeProposeFailed = "knowledge_propose_failed"
	KnowledgeUnavailable   = "knowledge_unavailable"

	LoopFailed  = "loop_failed"
	LoopTooDeep = "loop_too_deep"

	LoopbackOnly = "loopback_only"

	MCPCallFailed  = "mcp_call_failed"
	MCPDisabled    = "mcp_disabled"
	MCPToolsFailed = "mcp_tools_failed"

	MemoryFailed        = "memory_failed"
	MemoryProposeFailed = "memory_propose_failed"
	MemoryReadFailed    = "memory_read_failed"
	MemoryUnavailable   = "memory_unavailable"

	MissingAssignments = "missing_assignments"
	MissingCandidate   = "missing_candidate"
	MissingCategories  = "missing_categories"
	MissingCode        = "missing_code"
	MissingCondition   = "missing_condition"
	MissingExpression  = "missing_expression"
	MissingFields      = "missing_fields"
	MissingID          = "missing_id"
	MissingObjective   = "missing_objective"
	MissingParam       = "missing_param"
	MissingParams      = "missing_params"
	MissingPath        = "missing_path"
	MissingProgram     = "missing_program"
	MissingQuery       = "missing_query"
	MissingSchedule    = "missing_schedule"
	MissingSlots       = "missing_slots"
	MissingTemplate    = "missing_template"
	MissingURL         = "missing_url"

	MkdirFailed = "mkdir_failed"

	ModelBusy             = "model_busy"
	ModelError            = "model_error"
	ModelLeaseUnavailable = "model_lease_unavailable"
	ModelNotConfigured    = "model_not_configured"
	ModelOptionUnknown    = "model_option_unknown"

	MoveFailed = "move_failed"

	NeedsApproval = "needs_approval"
	NeedsCommand  = "needs_command"

	NoHandler   = "no_handler"
	NoSelection = "no_selection"

	NodeError     = "node_error"
	NodeFailed    = "node_failed"
	NodeMissingID = "node_missing_id"
	NodeNotFound  = "node_not_found"
	NodeTimeout   = "node_timeout"

	NotADirectory   = "not_a_directory"
	NotARegularFile = "not_a_regular_file"
	NotApproved     = "not_approved"
	NotDeletable    = "not_deletable"
	NotEditable     = "not_editable"
	NotFound        = "not_found"
	NotInPackage    = "not_in_package"
	NotStarted      = "not_started"

	OpenFailed = "open_failed"

	OriginNotAllowed = "origin_not_allowed"

	PackagingJunk = "packaging_junk"

	ParseError = "parse_error"

	PathRejected = "path_rejected"

	PolicyDenied = "policy_denied"

	PhaseConflict = "phase_conflict"

	ProposalConflict = "proposal_conflict"
	ProposalExpired  = "proposal_expired"
	ProposalInvalid  = "proposal_invalid"

	PreviewFailed = "preview_failed"

	ProcessTimeout = "process_timeout"

	PromptTooLong = "prompt_too_long"

	ProviderError       = "provider_error"
	ProviderUnavailable = "provider_unavailable"

	RateLimited = "rate_limited"

	ReadFailed = "read_failed"

	ReasonRequired = "reason_required"

	RecipeBadJSON      = "recipe_bad_json"
	RecipeInvalid      = "recipe_invalid"
	RecipeLibraryFull  = "recipe_library_full"
	RecipeNoNodes      = "recipe_no_nodes"
	RecipeStoreError   = "recipe_store_error"
	RecipeTooLarge     = "recipe_too_large"
	RecipeZipBadBase64 = "recipe_zip_bad_base64"
	RecipeZipBadUpload = "recipe_zip_bad_upload"
	RecipeZipNoFile    = "recipe_zip_no_file"
	RecipeZipTooLarge  = "recipe_zip_too_large"

	ReconciledPriorSuccess = "reconciled_prior_success"

	RegisterFailed = "register_failed"

	ResourceDanger     = "resource_danger"
	ResourceGatePaused = "resource_gate_paused"

	RestoreFailed = "restore_failed"

	RevokeFailed = "revoke_failed"

	RPCError = "rpc_error"

	RuntimeExit     = "runtime_exit"
	RuntimeNotFound = "runtime_not_found"

	SaveFailed = "save_failed"

	ScheduleTooFar = "schedule_too_far"

	SearchBadResponse = "search_bad_response"
	SearchCircuitOpen = "search_circuit_open"
	SearchConfig      = "search_config"
	SearchDisabled    = "search_disabled"
	SearchEmptyQuery  = "search_empty_query"
	SearchHTTPStatus  = "search_http_status"
	SearchOff         = "search_off"
	SearchTimeout     = "search_timeout"
	SearchUnavailable = "search_unavailable"

	SessionFailed   = "session_failed"
	SessionPoisoned = "session_poisoned"

	SessionsFailed = "sessions_failed"

	SetupRequired = "setup_required"

	ShellFailed        = "shell_failed"
	ShellNotConfigured = "shell_not_configured"

	SideEffectStoreError = "side_effect_store_error"
	SideEffectUncertain  = "side_effect_uncertain"

	SkillDisabled    = "skill_disabled"
	SkillNoContent   = "skill_no_content"
	SkillNotLoadable = "skill_not_loadable"

	Skipped = "skipped"

	SSEUnavailable = "sse_unavailable"

	StatFailed = "stat_failed"

	StateTransitionFailed = "state_transition_failed"

	StoreError       = "store_error"
	StoreUnavailable = "store_unavailable"

	SubagentBadEnvelope = "subagent_bad_envelope"
	SubagentError       = "subagent_error"
	SubagentFailed      = "subagent_failed"
	SubagentNoOutput    = "subagent_no_output"
	SubagentNotStarted  = "subagent_not_started"

	SubgraphCancelled = "subgraph_cancelled"
	SubgraphFailed    = "subgraph_failed"
	SubgraphTooDeep   = "subgraph_too_deep"
	SubgraphUnknown   = "subgraph_unknown"

	SubmitFailed = "submit_failed"

	TaskFailed       = "task_failed"
	TaskSubmitFailed = "task_submit_failed"
	TaskWaitFailed   = "task_wait_failed"

	TemplateNotFound = "template_not_found"
	TemplateParams   = "template_params"

	Timeout = "timeout"

	TooLarge     = "too_large"
	TooManyItems = "too_many_items"

	ToolPanic       = "tool_panic"
	ToolRejected    = "tool_rejected"
	ToolUnavailable = "tool_unavailable"

	TrashFailed = "trash_failed"

	TwoFACodeRequired = "twofa_code_required"
	TwoFARequired     = "twofa_required"

	UIMissing = "ui_missing"

	Unauthorized = "unauthorized"

	Unavailable = "unavailable"

	UnknownError    = "unknown_error"
	UnknownLanguage = "unknown_language"
	UnknownNodeType = "unknown_node_type"
	UnknownOutcome  = "unknown_outcome"
	UnknownPreset   = "unknown_preset"
	UnknownTool     = "unknown_tool"

	WalkFailed = "walk_failed"

	WatchdogDown = "watchdog_down"

	WikiFailed = "wiki_failed"

	WorkflowFailed = "workflow_failed"

	WorkspaceUnavailable = "workspace_unavailable"

	WriteFailed = "write_failed"
)
