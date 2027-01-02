// Package env is the single place configuration environment
// variables are read (P2-3, ADR-0011). Before this package
// os.Getenv calls were scattered across cmd, api, compose,
// daemon, provider, browser discovery, prompt/skills and the
// collaboration MCP, each spelling the variable name inline.
//
// Scope: reading configuration from the process environment.
// Passing the environment through to a child process
// (os.Environ in exec.Cmd.Env) is process management, not
// configuration reading, and stays at the spawn site. Test
// helper variables (FAKE_ACP, PA_MCP_HELPER, ...) are test
// harness, not configuration, and also stay.
//
// Reads are live (no caching): settings import checks a key's
// presence at request time and tests use t.Setenv, so a cached
// snapshot would change behaviour.
package env

import "os"

// Known configuration variables, named once. Dynamic names from
// config (dsh.api_key_env, search.api_key_env,
// knowledge.embedding_api_key_env, MCP env allowlists) are passed
// to Get/Lookup as-is.
const (
	OpenAIAPIKey           = "OPENAI_API_KEY" // model seed key (cmd/agent, provider default)
	GoMemLimit             = "GOMEMLIMIT"     // respected before applying the soft memory limit
	Path                   = "PATH"           // code-node subprocess environment
	DSHHome                = "DSH_HOME"       // dsh profile discovery
	LeverBrowser           = "LEVER_BROWSER"
	PlaywrightBrowsersPath = "PLAYWRIGHT_BROWSERS_PATH" // Playwright Chromium cache override
	PrivateAgentBrow       = "PRIVATE_AGENT_BROWSER"    // pre-Lever name, still honoured
	// Fetch TLS escape hatches (explicit opt-in only, see
	// internal/tools/fetch): extra CA PEM for a local MITM proxy,
	// and the loudly-logged disable-verification switch.
	LeverFetchExtraCA     = "LEVER_FETCH_EXTRA_CA"
	LeverFetchInsecureTLS = "LEVER_FETCH_INSECURE_TLS"
	LeverPromptDir        = "LEVER_PROMPT_DIR"
	LeverSkillsDir        = "LEVER_SKILLS_DIR"
	LeverCollabDepth      = "LEVER_COLLAB_DEPTH"
	LeverTaskID           = "LEVER_TASK_ID" // owner identity for browser sessions
	LeverBrowserAgentID   = "LEVER_BROWSER_AGENT_ID"
	PrivateAgentDepth     = "PRIVATE_AGENT_COLLAB_DEPTH" // pre-Lever name, still honoured
	// Windows discovery roots (browser / Node / dsh install search).
	AppData        = "APPDATA"
	LocalAppData   = "LOCALAPPDATA"
	UserProfile    = "USERPROFILE"
	ProgramFiles   = "ProgramFiles"
	ProgramFiles86 = "ProgramFiles(x86)"
	ProgramData    = "ProgramData"
	NVMSymlink     = "NVM_SYMLINK"
	NVMHome        = "NVM_HOME"
	FNMDir         = "FNM_DIR"
)

// Get returns the value of the named variable, "" if unset
// (os.Getenv semantics, including "" name -> "").
func Get(name string) string { return os.Getenv(name) }

// Lookup returns the value and whether the variable is set at
// all (os.LookupEnv semantics; allowlist forwarding must
// distinguish set-but-empty from unset).
func Lookup(name string) (string, bool) { return os.LookupEnv(name) }

// IsSet reports whether the named variable has a non-empty
// value — the "api_key_set" check repeated across config,
// daemon and settings. An empty name is never set.
func IsSet(name string) bool { return name != "" && os.Getenv(name) != "" }

// First returns the first non-empty value among names, for
// current-name / pre-Lever-name fallback pairs.
func First(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}
