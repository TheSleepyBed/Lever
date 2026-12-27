# Lever

[English](README.md) | [中文](README.zh-CN.md)

**Small agents. Big tasks. One coordinated system.**

Lever lets a capable-limited local model complete complex work under strict
resource limits: reliable tool calling, task decomposition, state management
and error recovery. A main agent dispatches disposable sub-agents that run
serially on a single-model lease, each with isolated context destroyed after
returning a structured envelope. Dangerous actions wait for human approval
(fail-closed). One Go binary + Web UI, same code on Linux and Windows.

## Quick start

1. Copy `config.example.toml` to `config.toml`; set `[model]` `base_url`
   (any OpenAI-compatible endpoint) and `name`.
2. Build: `go build -trimpath -ldflags="-s -w" -o agent-linux ./cmd/agent`
   (Windows: `GOOS=windows GOARCH=amd64 go build ... -o agent-windows.exe`).
3. Run `./agent-linux -config config.toml`, open `http://127.0.0.1:8787`,
   set the password with the one-time code in `data/setup-code.txt`.

Sub-agents run on DeepSeek Harness (dsh); without it, workflow LLM nodes call
the model directly. See [README.zh-CN.md](README.zh-CN.md) for full docs
(search, knowledge base, browser, security defaults).
