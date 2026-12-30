package obs

import (
	"context"
	"log/slog"
)

// SlogLogger bridges log/slog onto an obs Logger, so subsystems
// written against slog (notify.Hub) land in the same structured
// JSONL stream as everything else instead of slog's default text
// handler on stderr (ADR-0010: one logging entry). The slog message
// becomes the event name; attributes become kv pairs; groups prefix
// attribute keys with "group.".
func SlogLogger(log Logger) *slog.Logger {
	return slog.New(slogHandler{log: OrNop(log)})
}

type slogHandler struct {
	log   Logger
	attrs []slog.Attr
	group string
}

func (h slogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h slogHandler) Handle(_ context.Context, r slog.Record) error {
	kv := make([]any, 0, 2*(len(h.attrs)+r.NumAttrs()))
	appendAttr := func(a slog.Attr) {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			return
		}
		key := a.Key
		if h.group != "" {
			key = h.group + "." + key
		}
		if a.Value.Kind() == slog.KindGroup {
			for _, sub := range a.Value.Group() {
				subKey := sub.Key
				if key != "" {
					subKey = key + "." + subKey
				}
				kv = append(kv, subKey, sub.Value.Resolve().Any())
			}
			return
		}
		kv = append(kv, key, a.Value.Any())
	}
	for _, a := range h.attrs {
		appendAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a)
		return true
	})
	switch {
	case r.Level >= slog.LevelError:
		h.log.Error(r.Message, kv...)
	case r.Level >= slog.LevelWarn:
		h.log.Warn(r.Message, kv...)
	default:
		h.log.Info(r.Message, kv...)
	}
	return nil
}

func (h slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := h
	out.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return out
}

func (h slogHandler) WithGroup(name string) slog.Handler {
	out := h
	if name == "" {
		return out
	}
	if out.group != "" {
		out.group += "."
	}
	out.group += name
	return out
}
