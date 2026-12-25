package logbuffer

import (
	"context"
	"crypto/rand"
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/log/internal/safefmt"
)

// Entry is one captured log record. Attrs carries the resolved structured
// fields (both preset With attrs and per-call attrs), so historical and live
// entries are identical in shape.
//
// Attr values are captured when the entry is logged (preset attrs when New or
// With applies them), so later changes to the logged value do not reach the
// entry. Each value is one of:
//   - nil, or a value whose kind is string, bool, or an int, uint or float
//     kind, kept as logged (except non-finite floats, which become "NaN",
//     "+Inf", or "-Inf" so Entry remains JSON-marshalable), as are time.Time
//     and time.Duration;
//   - an error's message as a string (nil for a typed nil pointer);
//   - map[string]any for a group, holding values of these same types;
//   - json.RawMessage holding json.Marshal of any other value;
//   - a string with the value's fmt text when json.Marshal fails or panics.
//
// json.Marshal of an Entry therefore encodes every marshalable value exactly
// as it would encode the value itself (non-finite floats are stored as strings
// because encoding/json rejects them), up to a size limit: Message and each text
// or JSON value over 8 KiB are cut there and end with a "[truncated]" note, JSON
// as a string. The ring bounds the number of entries only, and requests put text
// of any size into them, such as a User-Agent of a megabyte.
//
// Attrs is owned by the ring: the same map is retained for History and handed
// to every subscriber and backfill, so callers must not mutate it.
type Entry struct {
	Seq     uint64         `json:"seq"`
	Time    time.Time      `json:"time"`
	Level   string         `json:"level"`
	Name    string         `json:"name,omitempty"`
	Message string         `json:"message"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	level   log.Level
}

// DefaultSubscriberBuffer is the live-channel capacity used when
// SubscribeOptions.ChannelBuffer is zero.
const DefaultSubscriberBuffer = 256

// Subscription is a live tail handle returned by Subscribe.
type Subscription struct {
	// Backfill contains the ring entries selected by SubscribeOptions,
	// captured atomically with the live registration: the first entry on C
	// is always the successor of the last backfill entry.
	Backfill []Entry
	// Truncated reports that entries between FromSeq and the oldest ring
	// entry no longer exist (the ring wrapped past the cursor). Backfill
	// then starts at the oldest retained entry.
	Truncated bool
	// Reset reports that SubscribeOptions.StreamID named an earlier Buffer
	// instance. Backfill then follows the fresh-subscription TailLimit rule,
	// and the caller must replace its local cursor with this Buffer's ID and
	// the sequence numbers in Backfill/C.
	Reset bool
	// C delivers live entries. It is never closed; consumers stop by
	// selecting on their own context and calling Cancel.
	C <-chan Entry

	ch      chan Entry
	level   log.Level
	dropped atomic.Uint64
	cancel  func()
}

// Dropped returns the number of live entries discarded because C was full.
// A non-zero value means there is a gap after the last received entry;
// resubscribe from the last seen sequence to recover what the ring retains.
func (s *Subscription) Dropped() uint64 {
	return s.dropped.Load()
}

// Cancel deregisters the subscription. It is idempotent. Entries already
// buffered in C remain readable; C is not closed.
func (s *Subscription) Cancel() {
	s.cancel()
}

// SubscribeOptions selects the backfill and filtering for a Subscription.
type SubscribeOptions struct {
	// StreamID is the Buffer ID associated with FromSeq. When it is non-empty
	// and differs from Buffer.ID, the process (or Buffer) has restarted: the
	// cursor is reset and Subscription.Reset is true. An empty StreamID keeps
	// backward compatibility with sequence-only callers.
	StreamID string
	// FromSeq is the resume cursor: the last sequence number the caller has
	// already seen. Backfill contains entries with Seq > FromSeq. Zero means
	// "no continuity claim": backfill is the newest TailLimit entries and
	// Truncated stays false.
	FromSeq uint64
	// TailLimit caps the backfill size when FromSeq is zero. Zero means no
	// backfill for fresh subscribers; negative means the whole ring.
	TailLimit int
	// MinLevel drops entries below the given level from both backfill and
	// the live channel.
	MinLevel log.Level
	// ChannelBuffer is the live-channel capacity; zero uses
	// DefaultSubscriberBuffer. When the channel is full new entries are
	// dropped and counted (see Dropped) instead of blocking the log path.
	ChannelBuffer int
}

// Buffer is the ring plus its subscriber set. It implements log.Backend; use
// New and pass it to log.InitWithBackends alongside the output backends. The
// zero value is not usable. A Buffer is safe for concurrent use and owns no
// external resources, so it needs no Close.
type Buffer struct {
	mu      sync.Mutex
	id      string
	ring    []Entry
	count   int
	nextSeq uint64 // seq assigned to the next entry; first entry gets 1
	subs    map[*Subscription]struct{}

	// Backend view configuration (root view; With returns derived views).
	name     string
	attrs    map[string]any
	minLevel log.Level
}

// New returns a Buffer retaining the last capacity entries (minimum 1), then
// applies backend options. log.WithMinLevel filters what enters the ring.
func New(capacity int, options ...log.Option) *Buffer {
	capacity = max(capacity, 1)
	b := &Buffer{
		id:      rand.Text(),
		ring:    make([]Entry, capacity),
		nextSeq: 1,
		subs:    make(map[*Subscription]struct{}),
	}
	opts := log.NewOptions(options...)
	b.name = opts.Name
	b.attrs = withPreset(nil, opts.Attrs)
	if opts.MinLevel != nil {
		b.minLevel = *opts.MinLevel
	}
	return b
}

// ID identifies this Buffer instance. It changes whenever New is called, so
// clients can distinguish a valid resume cursor from a sequence number issued
// by an earlier process instance.
func (b *Buffer) ID() string {
	return b.id
}

// Enabled reports whether entries at level will be recorded in the ring.
func (b *Buffer) Enabled(level log.Level) bool {
	return clampLevel(level) >= b.minLevel
}

// Log implements log.Backend: it records the entry into the ring and fans it
// out to live subscribers without ever blocking on a slow one. A level outside
// LevelDebug..LevelError is clamped to the nearest of them first.
func (b *Buffer) Log(_ context.Context, level log.Level, msg string, attrs ...log.Attr) {
	level = clampLevel(level)
	if level < b.minLevel {
		return
	}
	b.publish(level, msg, b.name, b.attrs, attrs)
}

// Sync implements log.Backend; the ring is memory-only so it is a no-op.
func (b *Buffer) Sync() error { return nil }

// With implements log.Backend. The derived backend shares this Buffer's ring
// and subscribers — only the preset attrs, name, and minimum level differ —
// so sub-loggers feed the same tail.
func (b *Buffer) With(options ...log.Option) log.Backend {
	opts := log.NewOptions(options...)
	v := &view{
		buf:      b,
		name:     b.name,
		attrs:    b.attrs,
		minLevel: b.minLevel,
	}
	if opts.Name != "" {
		v.name = joinName(v.name, opts.Name)
	}
	if opts.MinLevel != nil {
		v.minLevel = *opts.MinLevel
	}
	if len(opts.Attrs) > 0 {
		v.attrs = withPreset(b.attrs, opts.Attrs)
	}
	return v
}

// view is a derived Backend sharing the parent Buffer's ring.
type view struct {
	buf      *Buffer
	name     string
	attrs    map[string]any
	minLevel log.Level
}

func (v *view) Log(_ context.Context, level log.Level, msg string, attrs ...log.Attr) {
	level = clampLevel(level)
	if level < v.minLevel {
		return
	}
	v.buf.publish(level, msg, v.name, v.attrs, attrs)
}

func (v *view) Enabled(level log.Level) bool {
	return clampLevel(level) >= v.minLevel
}

func (v *view) Sync() error { return nil }

func (v *view) With(options ...log.Option) log.Backend {
	opts := log.NewOptions(options...)
	next := &view{buf: v.buf, name: v.name, attrs: v.attrs, minLevel: v.minLevel}
	if opts.Name != "" {
		next.name = joinName(next.name, opts.Name)
	}
	if opts.MinLevel != nil {
		next.minLevel = *opts.MinLevel
	}
	if len(opts.Attrs) > 0 {
		next.attrs = withPreset(v.attrs, opts.Attrs)
	}
	return next
}

// publish records one already-level-filtered entry (callers apply their own
// minLevel first) and fans it out to matching subscribers.
func (b *Buffer) publish(level log.Level, msg, name string, preset map[string]any, attrs []log.Attr) {
	entry := Entry{
		Time:    time.Now(),
		Level:   LevelString(level),
		Name:    name,
		Message: capture(msg),
		Attrs:   mergeAttrs(preset, attrs),
		level:   level,
	}

	b.mu.Lock()
	entry.Seq = b.nextSeq
	b.nextSeq++
	b.ring[int((entry.Seq-1)%uint64(len(b.ring)))] = entry
	if b.count < len(b.ring) {
		b.count++
	}
	for sub := range b.subs {
		if level < sub.level {
			continue
		}
		select {
		case sub.ch <- entry:
		default:
			// Never block the process's log path on a slow consumer; the
			// drop is observable via Dropped and recoverable via the ring.
			sub.dropped.Add(1)
		}
	}
	b.mu.Unlock()
}

// Subscribe atomically captures the requested backfill and registers a live
// channel, guaranteeing gap-free continuity between the two. Callers must
// Cancel the subscription when done.
func (b *Buffer) Subscribe(opts SubscribeOptions) *Subscription {
	buffer := opts.ChannelBuffer
	if buffer <= 0 {
		buffer = DefaultSubscriberBuffer
	}
	sub := &Subscription{
		ch:    make(chan Entry, buffer),
		level: opts.MinLevel,
	}
	sub.C = sub.ch
	sub.cancel = sync.OnceFunc(func() {
		b.mu.Lock()
		delete(b.subs, sub)
		b.mu.Unlock()
	})

	b.mu.Lock()
	defer b.mu.Unlock()
	if opts.StreamID != "" && opts.StreamID != b.id {
		sub.Reset = true
		if opts.TailLimit != 0 {
			sub.Backfill = b.collectLocked(0, opts.TailLimit, opts.MinLevel)
		}
	} else if opts.FromSeq > 0 {
		// A cursor at or past the newest entry has nothing to backfill. The
		// guard also keeps a client-supplied math.MaxUint64 from wrapping in
		// FromSeq+1 below, which would falsely report Truncated and return
		// the entire retained ring.
		if opts.FromSeq < b.nextSeq-1 {
			oldest := b.oldestSeqLocked()
			// FromSeq < nextSeq-1 implies count > 0: publish advances count
			// and nextSeq together under mu, and count never shrinks.
			if oldest > opts.FromSeq+1 {
				sub.Truncated = true
			}
			sub.Backfill = b.collectLocked(opts.FromSeq, -1, opts.MinLevel)
		}
	} else if opts.TailLimit != 0 {
		sub.Backfill = b.collectLocked(0, opts.TailLimit, opts.MinLevel)
	}
	b.subs[sub] = struct{}{}
	return sub
}

// History returns up to limit entries with Seq < beforeSeq (newest last) at
// or above minLevel, for paging backwards through the retained tail. A
// beforeSeq of zero starts from the newest entry. more reports whether another
// matching entry remains before this page.
func (b *Buffer) History(beforeSeq uint64, limit int, minLevel log.Level) (entries []Entry, more bool) {
	if limit <= 0 {
		limit = 100
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	oldest := b.oldestSeqLocked()
	end := b.nextSeq // exclusive
	if beforeSeq > 0 && beforeSeq < end {
		end = beforeSeq
	}
	for seq := end - 1; seq >= oldest && seq > 0; seq-- {
		e := b.ring[int((seq-1)%uint64(len(b.ring)))]
		if e.level >= minLevel {
			if len(entries) == limit {
				more = true
				break
			}
			entries = append(entries, e)
		}
	}
	slices.Reverse(entries)
	return entries, more
}

// LatestSeq returns the sequence number of the newest retained entry (zero
// when the ring is empty).
func (b *Buffer) LatestSeq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nextSeq - 1
}

// oldestSeqLocked returns the oldest retained sequence number, or nextSeq
// when the ring is empty.
func (b *Buffer) oldestSeqLocked() uint64 {
	return b.nextSeq - uint64(b.count)
}

// collectLocked gathers entries with Seq > fromSeq at or above minLevel in
// ascending order. A non-negative limit keeps only the newest limit entries.
func (b *Buffer) collectLocked(fromSeq uint64, limit int, minLevel log.Level) []Entry {
	if b.count == 0 || limit == 0 {
		return nil
	}
	oldest := b.oldestSeqLocked()
	start := max(fromSeq+1, oldest)
	var out []Entry
	for seq := start; seq < b.nextSeq; seq++ {
		e := b.ring[int((seq-1)%uint64(len(b.ring)))]
		if e.level >= minLevel {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// withPreset returns a copy of base with attrs captured on top of it, or base
// itself when attrs is empty. A panicking value degrades to an attr_error
// entry as in mergeAttrs.
func withPreset(base, attrs map[string]any) map[string]any {
	if len(attrs) == 0 {
		return base
	}
	out := make(map[string]any, len(base)+len(attrs))
	maps.Copy(out, base)
	for k, v := range attrs {
		if sv, ok := v.(slog.Value); ok {
			setSafe(out, k, func() { addAttr(out, log.Attr{Key: k, Value: sv}) })
			continue
		}
		if k == "" {
			continue
		}
		setSafe(out, k, func() { out[k] = renderValue(v) })
	}
	return out
}

// mergeAttrs combines already-captured preset attrs with per-call slog attrs,
// capturing the latter. Rendering arbitrary attr values can panic (custom
// LogValuer or Error); a panicking value degrades to an attr_error entry,
// mirroring StdioBackend, and the attrs after it are still recorded.
func mergeAttrs(preset map[string]any, attrs []log.Attr) (out map[string]any) {
	if len(preset) == 0 && len(attrs) == 0 {
		return nil
	}
	if len(attrs) == 0 {
		return preset
	}
	out = make(map[string]any, len(preset)+len(attrs))
	maps.Copy(out, preset)
	for _, attr := range attrs {
		setSafe(out, attr.Key, func() { addAttr(out, attr) })
	}
	return out
}

// setSafe runs fn, turning a panic into an attr_error entry in dst.
func setSafe(dst map[string]any, key string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if recover() != nil {
					dst["attr_error"] = key + ": unprintable"
				}
			}()
			dst["attr_error"] = fmt.Sprintf("%s: %s", key, safefmt.Sprint(r))
		}
	}()
	fn()
}

// renderValue captures v as an Entry attr value (see Entry). An error keeps
// its message: errors are usually structs without exported fields, which JSON
// renders as {}. A typed nil error pointer becomes nil instead of calling
// Error on it.
func renderValue(v any) any {
	if v == nil {
		return nil
	}
	if msg, ok := safefmt.Check(v); !ok {
		return msg
	}
	if err, ok := v.(error); ok {
		if rv := reflect.ValueOf(err); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return nil
		}
		return capture(err.Error())
	}
	switch val := v.(type) {
	case time.Time:
		if y := val.Year(); y < 0 || y > 9999 {
			return safefmt.Sprint(val)
		}
		return val
	case time.Duration:
		return val
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		if !hasMarshaler(v) {
			return reflect.ValueOf(capture(rv.String())).Convert(rv.Type()).Interface()
		}
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if !hasMarshaler(v) {
			return v
		}
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		switch {
		case math.IsNaN(f):
			return "NaN"
		case math.IsInf(f, 1):
			return "+Inf"
		case math.IsInf(f, -1):
			return "-Inf"
		}
		if !hasMarshaler(v) {
			return v
		}
	default:
	}
	if raw, ok := marshal(v); ok {
		if len(raw) > maxTextBytes {
			return capture(string(raw))
		}
		return json.RawMessage(raw)
	}
	return capture(safefmt.Sprint(v))
}

// maxTextBytes bounds one text or JSON value kept in the ring.
const maxTextBytes = 8 << 10

// capture returns a copy of s of at most maxTextBytes bytes plus a note when it
// was cut. It copies because s can be a slice of a much larger string, as a
// request path is of the request line, which the ring would then keep alive.
func capture(s string) string {
	if len(s) <= maxTextBytes {
		return strings.Clone(s)
	}
	cut := maxTextBytes
	for cut > maxTextBytes-utf8.UTFMax && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "...[truncated]"
}

// hasMarshaler reports whether encoding/json would call a method of v to
// encode it. Such a value is not kept live: the method can fail, and a failure
// would make json.Marshal of the whole Entry fail later.
func hasMarshaler(v any) bool {
	if _, ok := v.(json.Marshaler); ok {
		return true
	}
	_, ok := v.(encoding.TextMarshaler)
	return ok
}

// marshal reports json.Marshal(v), treating a panic like an error.
func marshal(v any) (raw []byte, ok bool) {
	defer func() {
		if recover() != nil {
			raw, ok = nil, false
		}
	}()
	raw, err := json.Marshal(v)
	return raw, err == nil
}

const (
	maxAttrDepth = 32
	maxAttrNodes = 4096
)

// addAttr resolves one slog attr into dst, flattening groups into nested maps.
func addAttr(dst map[string]any, attr log.Attr) {
	budget := maxAttrNodes
	addAttrDepth(dst, attr, 0, &budget)
}

func addAttrDepth(dst map[string]any, attr log.Attr, depth int, budget *int) {
	*budget--
	if depth > maxAttrDepth || *budget < 0 {
		key := attr.Key
		if key == "" {
			key = "attr_error"
		}
		dst[key] = fmt.Sprintf("<unformattable %T: cyclic or deeper than %d levels>", attr.Value.Any(), maxAttrDepth)
		return
	}
	value := attr.Value.Resolve()
	if value.Kind() == slog.KindGroup {
		group := value.Group()
		if attr.Key == "" {
			for _, ga := range group {
				addAttrDepth(dst, ga, depth+1, budget)
			}
			return
		}
		nested := make(map[string]any, len(group))
		for _, ga := range group {
			addAttrDepth(nested, ga, depth+1, budget)
		}
		if len(nested) > 0 {
			dst[attr.Key] = nested
		}
		return
	}
	if attr.Key == "" {
		return
	}
	if value.Kind() == slog.KindString {
		dst[attr.Key] = capture(value.String())
		return
	}
	dst[attr.Key] = renderValue(value.Any())
}

// LevelString renders a log.Level as its lowercase name.
func LevelString(level log.Level) string {
	switch level {
	case log.LevelDebug:
		return "debug"
	case log.LevelInfo:
		return "info"
	case log.LevelWarn:
		return "warn"
	case log.LevelError:
		return "error"
	default:
		return "unknown"
	}
}

// ParseLevel converts a level name to a log.Level. Unknown or empty input
// reports ok=false with LevelDebug (the permissive default for filters).
func ParseLevel(s string) (log.Level, bool) {
	switch s {
	case "debug":
		return log.LevelDebug, true
	case "info":
		return log.LevelInfo, true
	case "warn", "warning":
		return log.LevelWarn, true
	case "error":
		return log.LevelError, true
	default:
		return log.LevelDebug, false
	}
}

func clampLevel(level log.Level) log.Level {
	return min(max(level, log.LevelDebug), log.LevelError)
}

func joinName(base, next string) string {
	switch {
	case base == "":
		return next
	case next == "":
		return base
	default:
		return base + "." + next
	}
}
