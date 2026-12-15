package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

const redactedMask = "[REDACTED]"

var (
	reBearerToken  = regexp.MustCompile(`(?i)\bBearer\s+[^\s"',;\]}]+`)
	reDSBotToken   = regexp.MustCompile(`\bdsb_live_[A-Za-z0-9_-]+`)
	reSKToken      = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{4,}`)
	reInlineKV     = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret)[a-z0-9_.-]*)\s*([=:])\s*("[^"]*"|'[^']*'|[^\s,;\]}]+)`)
	reCNMobile     = regexp.MustCompile(`(\+?86[-\s]?)?(1[3-9]\d)\d{4}(\d{4})`)
	reIntlPhone    = regexp.MustCompile(`(\+[1-9]\d{1,2})\d{4,8}(\d{3,4})\b`)
)

// NewLogger creates a structured JSON slog.Logger with AddSource: true and automatic
// redaction of phone numbers, sk-*, dsb_live_*, Bearer *, and *key*/*token*/*secret* attributes.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		AddSource: true,
		Level:     level,
	})
	return slog.New(&sanitizingHandler{inner: base})
}

// RedactText scrubs credentials and masks phone numbers in free-form strings.
func RedactText(input string) string {
	if input == "" {
		return ""
	}
	s := reBearerToken.ReplaceAllString(input, "Bearer "+redactedMask)
	s = reDSBotToken.ReplaceAllString(s, "dsb_live_"+redactedMask)
	s = reSKToken.ReplaceAllString(s, "sk-"+redactedMask)
	s = reInlineKV.ReplaceAllString(s, "$1$2"+redactedMask)
	s = reCNMobile.ReplaceAllString(s, "${1}${2}****${3}")
	s = reIntlPhone.ReplaceAllString(s, "${1}****${2}")
	return s
}

func isSensitiveAttrKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "key") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		lower == "authorization"
}

type sanitizingHandler struct {
	inner slog.Handler
}

func (h *sanitizingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *sanitizingHandler) Handle(ctx context.Context, rec slog.Record) error {
	cleanRec := slog.NewRecord(rec.Time, rec.Level, RedactText(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		cleanRec.AddAttrs(sanitizeAttr(a))
		return true
	})
	return h.inner.Handle(ctx, cleanRec)
}

func (h *sanitizingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cleaned := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		cleaned[i] = sanitizeAttr(a)
	}
	return &sanitizingHandler{inner: h.inner.WithAttrs(cleaned)}
}

func (h *sanitizingHandler) WithGroup(name string) slog.Handler {
	return &sanitizingHandler{inner: h.inner.WithGroup(name)}
}

func sanitizeAttr(a slog.Attr) slog.Attr {
	val := a.Value.Resolve()
	if val.Kind() == slog.KindGroup {
		sub := val.Group()
		cleaned := make([]slog.Attr, len(sub))
		for i, child := range sub {
			cleaned[i] = sanitizeAttr(child)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(cleaned...)}
	}
	if isSensitiveAttrKey(a.Key) {
		return slog.String(a.Key, redactedMask)
	}
	switch val.Kind() {
	case slog.KindString:
		return slog.String(a.Key, RedactText(val.String()))
	case slog.KindAny:
		return slog.Attr{Key: a.Key, Value: sanitizeAnyValue(val.Any())}
	default:
		return slog.Attr{Key: a.Key, Value: val}
	}
}

func sanitizeAnyValue(v any) slog.Value {
	if v == nil {
		return slog.AnyValue(nil)
	}
	switch typed := v.(type) {
	case error:
		return slog.StringValue(RedactText(typed.Error()))
	case fmt.Stringer:
		return slog.StringValue(RedactText(typed.String()))
	case []string:
		out := make([]string, len(typed))
		for i, s := range typed {
			out[i] = RedactText(s)
		}
		return slog.AnyValue(out)
	case map[string]string:
		out := make(map[string]string, len(typed))
		for k, s := range typed {
			if isSensitiveAttrKey(k) {
				out[k] = redactedMask
			} else {
				out[k] = RedactText(s)
			}
		}
		return slog.AnyValue(out)
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			if isSensitiveAttrKey(k) {
				out[k] = redactedMask
			} else if str, ok := item.(string); ok {
				out[k] = RedactText(str)
			} else {
				out[k] = sanitizeAnyValue(item).Any()
			}
		}
		return slog.AnyValue(out)
	default:
		return slog.AnyValue(v)
	}
}
