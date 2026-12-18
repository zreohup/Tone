package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"tone/internal/store"
)

const (
	redactedMask       = "[REDACTED]"
	diagRingMaxEntries = 50
	diagRingMaxBytes   = 60 * 1024
	diagRingMaxMsgB    = 512
	diagRingMaxAttrs   = 8
	diagRingMaxAttrB   = 256
)

type diagRingSlot struct {
	entry store.DiagLogEntry
	bytes int
}

// DiagLogRing is a thread-safe bounded (< 64 KB, max 50 entries) ring buffer of scrubbed WARN/ERROR log entries.
type DiagLogRing struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	totalBytes int
	entries    []diagRingSlot
}

// NewDiagLogRing allocates a bounded DiagLogRing.
func NewDiagLogRing() *DiagLogRing {
	return &DiagLogRing{
		maxEntries: diagRingMaxEntries,
		maxBytes:   diagRingMaxBytes,
	}
}

func (r *DiagLogRing) appendEntry(e store.DiagLogEntry) {
	if r == nil {
		return
	}
	e.TimeUTC = strings.TrimSpace(e.TimeUTC)
	e.Level = strings.TrimSpace(e.Level)
	e.Source = store.RedactText(strings.TrimSpace(e.Source))
	e.Message = truncateUTF8(store.RedactText(e.Message), diagRingMaxMsgB)
	if len(e.Attrs) > 0 {
		cleanAttrs := make(map[string]string, minInt(len(e.Attrs), diagRingMaxAttrs))
		for k, v := range e.Attrs {
			if len(cleanAttrs) >= diagRingMaxAttrs {
				break
			}
			cleanKey := truncateUTF8(strings.TrimSpace(k), 64)
			if cleanKey == "" {
				continue
			}
			if isSensitiveAttrKey(cleanKey) {
				cleanAttrs[cleanKey] = redactedMask
			} else {
				cleanAttrs[cleanKey] = truncateUTF8(store.RedactText(v), diagRingMaxAttrB)
			}
		}
		if len(cleanAttrs) > 0 {
			e.Attrs = cleanAttrs
		} else {
			e.Attrs = nil
		}
	}

	sz := estimateEntryBytes(e)
	r.mu.Lock()
	defer r.mu.Unlock()

	if sz > r.maxBytes {
		return
	}
	r.entries = append(r.entries, diagRingSlot{entry: e, bytes: sz})
	r.totalBytes += sz

	for len(r.entries) > r.maxEntries || r.totalBytes > r.maxBytes {
		r.totalBytes -= r.entries[0].bytes
		r.entries[0] = diagRingSlot{}
		r.entries = r.entries[1:]
	}
}

// Snapshot returns a chronological (newest-last) copy of up to limit scrubbed WARN/ERROR entries.
func (r *DiagLogRing) Snapshot(limit int) []store.DiagLogEntry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(r.entries)
	if n == 0 {
		return nil
	}
	start := 0
	if limit > 0 && limit < n {
		start = n - limit
	}
	out := make([]store.DiagLogEntry, 0, n-start)
	for i := start; i < n; i++ {
		out = append(out, cloneDiagLogEntry(r.entries[i].entry))
	}
	return out
}

// TotalBytes returns the current retained byte footprint in the ring.
func (r *DiagLogRing) TotalBytes() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.totalBytes
}

func cloneDiagLogEntry(in store.DiagLogEntry) store.DiagLogEntry {
	cp := in
	if len(in.Attrs) > 0 {
		cp.Attrs = make(map[string]string, len(in.Attrs))
		for k, v := range in.Attrs {
			cp.Attrs[k] = v
		}
	}
	return cp
}

func estimateEntryBytes(e store.DiagLogEntry) int {
	sz := 64 + len(e.TimeUTC) + len(e.Level) + len(e.Source) + len(e.Message)
	for k, v := range e.Attrs {
		sz += 16 + len(k) + len(v)
	}
	return sz
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// NewLogger creates a structured JSON slog.Logger with AddSource: true and automatic
// redaction of phone numbers, sk-*, dsb_live_*, Bearer *, and *key*/*token*/*secret*/*password* attributes.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	logger, _ := NewLoggerWithRing(w, level)
	return logger
}

// NewLoggerWithRing creates a sanitizing JSON slog.Logger paired with a bounded <64KB WARN/ERROR DiagLogRing.
func NewLoggerWithRing(w io.Writer, level slog.Level) (*slog.Logger, *DiagLogRing) {
	ring := NewDiagLogRing()
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		AddSource: true,
		Level:     level,
	})
	return slog.New(&sanitizingHandler{inner: base, ring: ring}), ring
}

// LogRingFromHandler extracts the shared *DiagLogRing from a sanitizing logger handler.
func LogRingFromHandler(h slog.Handler) *DiagLogRing {
	if sh, ok := h.(*sanitizingHandler); ok {
		return sh.ring
	}
	return nil
}

// RedactText scrubs credentials and masks phone numbers in free-form strings.
func RedactText(input string) string {
	return store.RedactText(input)
}

func isSensitiveAttrKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "key") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "pwd") ||
		lower == "authorization"
}

type sanitizingHandler struct {
	inner    slog.Handler
	ring     *DiagLogRing
	preAttrs []slog.Attr
	group    string
}

func (h *sanitizingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *sanitizingHandler) Handle(ctx context.Context, rec slog.Record) error {
	cleanRec := slog.NewRecord(rec.Time, rec.Level, RedactText(rec.Message), rec.PC)
	var ringAttrs map[string]string
	collectRing := h.ring != nil && rec.Level >= slog.LevelWarn
	if collectRing {
		ringAttrs = make(map[string]string, diagRingMaxAttrs)
		for _, pa := range h.preAttrs {
			if len(ringAttrs) >= diagRingMaxAttrs {
				break
			}
			appendRingAttr(ringAttrs, "", pa)
		}
	}

	rec.Attrs(func(a slog.Attr) bool {
		cleaned := sanitizeAttr(a)
		cleanRec.AddAttrs(cleaned)
		if collectRing && len(ringAttrs) < diagRingMaxAttrs {
			appendRingAttr(ringAttrs, h.group, cleaned)
		}
		return true
	})

	if collectRing {
		ts := rec.Time
		if ts.IsZero() {
			ts = time.Now()
		}
		h.ring.appendEntry(store.DiagLogEntry{
			TimeUTC: ts.UTC().Format(time.RFC3339),
			Level:   rec.Level.String(),
			Source:  formatRecordSource(rec.PC),
			Message: cleanRec.Message,
			Attrs:   ringAttrs,
		})
	}
	return h.inner.Handle(ctx, cleanRec)
}

func (h *sanitizingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cleaned := make([]slog.Attr, len(attrs))
	pre := make([]slog.Attr, 0, len(h.preAttrs)+len(attrs))
	pre = append(pre, h.preAttrs...)
	for i, a := range attrs {
		ca := sanitizeAttr(a)
		cleaned[i] = ca
		if h.group != "" && ca.Key != "" {
			pre = append(pre, slog.Attr{Key: h.group + "." + ca.Key, Value: ca.Value})
		} else {
			pre = append(pre, ca)
		}
	}
	return &sanitizingHandler{
		inner:    h.inner.WithAttrs(cleaned),
		ring:     h.ring,
		preAttrs: pre,
		group:    h.group,
	}
}

func (h *sanitizingHandler) WithGroup(name string) slog.Handler {
	nextGroup := h.group
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		if nextGroup != "" {
			nextGroup += "." + trimmed
		} else {
			nextGroup = trimmed
		}
	}
	return &sanitizingHandler{
		inner:    h.inner.WithGroup(name),
		ring:     h.ring,
		preAttrs: h.preAttrs,
		group:    nextGroup,
	}
}

func formatRecordSource(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frames := runtime.CallersFrames([]uintptr{pc})
	frame, _ := frames.Next()
	if frame.File == "" {
		return ""
	}
	return filepath.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
}

func appendRingAttr(dst map[string]string, prefix string, a slog.Attr) {
	if len(dst) >= diagRingMaxAttrs {
		return
	}
	val := a.Value.Resolve()
	key := strings.TrimSpace(a.Key)
	if prefix != "" && key != "" {
		key = prefix + "." + key
	} else if prefix != "" {
		key = prefix
	}
	if val.Kind() == slog.KindGroup {
		for _, child := range val.Group() {
			if len(dst) >= diagRingMaxAttrs {
				break
			}
			appendRingAttr(dst, key, child)
		}
		return
	}
	if key == "" {
		return
	}
	if isSensitiveAttrKey(key) {
		dst[truncateUTF8(key, 64)] = redactedMask
		return
	}
	dst[truncateUTF8(key, 64)] = truncateUTF8(RedactText(val.String()), diagRingMaxAttrB)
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
