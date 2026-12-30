package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Wake commands: the complete whitelist. Anything else — including
// shell-looking text, /run, /exec, unknown verbs — is rejected.
// Approval decisions are deliberately NOT in the whitelist: approving
// from Telegram would bypass the Web UI's approval + 2FA chain.
type Command string

const (
	CmdHelp   Command = "help"
	CmdStatus Command = "status"
	CmdTasks  Command = "tasks"
	CmdNew    Command = "new"    // create a task from a sentence
	CmdCancel Command = "cancel" // cancel by task id
)

var whitelist = map[string]Command{
	"/help": CmdHelp, "/status": CmdStatus, "/tasks": CmdTasks,
	"/new": CmdNew, "/cancel": CmdCancel,
}

var (
	ErrUnauthenticated = errors.New("notify: telegram sender not authenticated")
	ErrUnknownCommand  = errors.New("notify: command not in whitelist")
	ErrWakeDisabled    = errors.New("notify: telegram wake entry disabled")
)

// Authenticator decides whether a Telegram sender may wake the agent.
// Implementations check the allowlisted chat/user IDs from config;
// an empty allowlist must reject everyone (fail closed).
type Authenticator interface {
	Authenticate(chatID, userID string) bool
}

// Allowlist is the default Authenticator.
type Allowlist struct {
	ChatIDs map[string]bool
	UserIDs map[string]bool
}

func (a Allowlist) Authenticate(chatID, userID string) bool {
	if len(a.ChatIDs) == 0 && len(a.UserIDs) == 0 {
		return false
	}
	if len(a.ChatIDs) > 0 && !a.ChatIDs[chatID] {
		return false
	}
	if len(a.UserIDs) > 0 && !a.UserIDs[userID] {
		return false
	}
	return true
}

// WakeHandler performs whitelisted actions. CreateTask goes through
// the normal task pipeline (policy/approval still apply downstream);
// it is not a shell.
type WakeHandler interface {
	Status(ctx context.Context) (string, error)
	Tasks(ctx context.Context) (string, error)
	CreateTask(ctx context.Context, text string) (taskID string, err error)
	CancelTask(ctx context.Context, taskID string) error
}

// Wake is the Telegram wake-up entry point.
type Wake struct {
	Auth    Authenticator
	Handler WakeHandler
	Enabled bool
}

// Handle processes one inbound Telegram message and returns the reply
// text. Authentication is checked before parsing, so an unknown
// sender learns nothing about the command set.
func (w *Wake) Handle(ctx context.Context, chatID, userID, text string) (string, error) {
	if !w.Enabled {
		return "", ErrWakeDisabled
	}
	if w.Auth == nil || w.Handler == nil || !w.Auth.Authenticate(chatID, userID) {
		return "", ErrUnauthenticated
	}
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", ErrUnknownCommand
	}
	verb := strings.ToLower(fields[0])
	if at := strings.Index(verb, "@"); at >= 0 { // /status@botname
		verb = verb[:at]
	}
	cmd, ok := whitelist[verb]
	if !ok {
		return "", ErrUnknownCommand
	}
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), fields[0]))
	switch cmd {
	case CmdHelp:
		return "commands: /status /tasks /new <task> /cancel <task-id>", nil
	case CmdStatus:
		return w.Handler.Status(ctx)
	case CmdTasks:
		return w.Handler.Tasks(ctx)
	case CmdNew:
		if arg == "" || len(arg) > 2000 {
			return "", fmt.Errorf("notify: /new needs a task description (1-2000 chars)")
		}
		id, err := w.Handler.CreateTask(ctx, arg)
		if err != nil {
			return "", err
		}
		return "task created: " + id, nil
	case CmdCancel:
		if arg == "" || strings.ContainsAny(arg, " \t") {
			return "", fmt.Errorf("notify: /cancel needs exactly one task id")
		}
		if err := w.Handler.CancelTask(ctx, arg); err != nil {
			return "", err
		}
		return "cancel requested: " + arg, nil
	}
	return "", ErrUnknownCommand
}

// wakeWired reports whether a production inbound path (poller +
// WakeHandler) is constructed anywhere. It is not yet: the
// notify.telegram_wake config flag exists but nothing builds a
// Wake, so enabling it silently did nothing (R04-24).
const wakeWired = false

// ValidateWakeConfig fails loudly when telegram wake is enabled
// before it is wired, instead of accepting a config that can never
// receive a command. Config validation / startup must call this
// with the configured flag and surface the error to the user;
// flip wakeWired when the inbound path is connected.
func ValidateWakeConfig(enabled bool) error {
	if enabled && !wakeWired {
		return errors.New("notify: telegram_wake is enabled but the Telegram wake entry is not wired yet; set notify.telegram_wake=false")
	}
	return nil
}
