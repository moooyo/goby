package diagnostics

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

const (
	maxDiagnosticAttrs = 64
	maxDiagnosticDepth = 6
	maxInspectedAttrs  = 128
)

var (
	errDiagnosticEncoding  = errors.New("diagnostic record encoding failed")
	errDiagnosticFallback  = errors.New("diagnostic fallback handler failed")
	errDiagnosticRecursion = errors.New("recursive diagnostic logging rejected")
	buildVersionPattern    = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-(dev|alpha|beta|rc)(\.(0|[1-9][0-9]{0,5}))?)?(\+[0-9a-f]{7,40})?$`)
	progressValuePattern   = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
	progressHashPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type diagnosticContextKey struct{}
type diagnosticAsyncAccessKey struct{}

// WithAsyncAccessLog marks a successful 2xx HTTP request completion record so
// diagnosticHandler enqueues it onto Store's bounded writer without stalling
// HTTP/1.1 keep-alive connections on a per-request log fsync. Errors, aborts,
// and state-change events remain strictly synchronous and durable.
func WithAsyncAccessLog(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, diagnosticAsyncAccessKey{}, true)
}

type diagnosticBinding struct {
	depth int
	attrs []slog.Attr
}

type diagnosticHandler struct {
	store    *Store
	fallback slog.Handler
	bindings []diagnosticBinding
	groups   []string
	bound    int
	blocked  bool
}

// NewHandler sanitizes records before both persistence and fallback output.
// A configured store enables Info and higher levels; other levels follow the
// fallback's policy. Enabled records go to both outputs, and a store failure
// does not prevent safe fallback output.
func NewHandler(store *Store, fallback slog.Handler) slog.Handler {
	return &diagnosticHandler{store: store, fallback: fallback}
}

func (h *diagnosticHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(diagnosticContextKey{}) != nil {
		return false
	}
	return h.store != nil && level >= slog.LevelInfo || fallbackEnabled(h.fallback, context.WithValue(ctx, diagnosticContextKey{}, true), level)
}

func (h *diagnosticHandler) Handle(ctx context.Context, record slog.Record) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(diagnosticContextKey{}) != nil {
		return errDiagnosticRecursion
	}
	safe, line, err := h.encode(ctx, record)
	if err != nil {
		return err
	}
	var storeErr error
	if h.store != nil {
		if ctx.Value(diagnosticAsyncAccessKey{}) != nil && record.Level == slog.LevelInfo && record.Message == "request completed" {
			h.store.enqueueAsyncRecord(line)
		} else {
			storeErr = h.store.appendRecord(ctx, line)
		}
	}
	var fallbackErr error
	if h.fallback != nil {
		fallbackErr = handleDiagnosticFallback(h.fallback, context.WithValue(ctx, diagnosticContextKey{}, true), safe)
	}
	return errors.Join(storeErr, fallbackErr)
}

// Both durable logging and best-effort subtitle settlements use this private
// encoder. Only its allowlisted JSON can enter the writer queue.
func (h *diagnosticHandler) encode(ctx context.Context, record slog.Record) (slog.Record, []byte, error) {
	spec := diagnosticEventFor(record.Message)
	levels := make([][]slog.Attr, len(h.groups)+1)
	budget := maxDiagnosticAttrs
	for _, binding := range h.bindings {
		levels[binding.depth] = append(levels[binding.depth], filterDiagnosticAttrs(binding.attrs, spec, &budget)...)
	}
	if !h.blocked && budget > 0 {
		attrs := make([]slog.Attr, 0, min(record.NumAttrs(), maxInspectedAttrs))
		record.Attrs(func(attr slog.Attr) bool {
			attrs = append(attrs, attr)
			return len(attrs) < maxInspectedAttrs
		})
		freezeBudget := budget
		frozen := freezeDiagnosticAttrs(attrs, len(h.groups), &freezeBudget)
		levels[len(h.groups)] = append(levels[len(h.groups)], filterDiagnosticAttrs(frozen, spec, &budget)...)
	}
	for depth := len(h.groups); depth > 0; depth-- {
		if len(levels[depth]) > 0 {
			levels[depth-1] = append(levels[depth-1], slog.GroupAttrs(h.groups[depth-1], levels[depth]...))
		}
	}
	stamp := record.Time.UTC()
	if stamp.Year() < 0 || stamp.Year() > 9999 {
		stamp = time.Time{}
	}
	attrs := levels[0]
	var safe slog.Record
	var line []byte
	for {
		if spec.name == "transcode.progress.invalid" {
			attrs = filterDiagnosticProgressContext(attrs)
		}
		// A zero program counter prevents a fallback with AddSource from
		// disclosing an arbitrary source path supplied by a caller.
		safe = slog.NewRecord(stamp, record.Level, spec.message, 0)
		safe.AddAttrs(slog.String("event", spec.name))
		safe.AddAttrs(attrs...)
		var buffer bytes.Buffer
		if err := slog.NewJSONHandler(&buffer, nil).Handle(ctx, safe); err != nil {
			return slog.Record{}, nil, errDiagnosticEncoding
		}
		if buffer.Len() <= MaxRecordBytes {
			line = buffer.Bytes()
			break
		}
		if len(attrs) == 0 {
			return slog.Record{}, nil, errDiagnosticEncoding
		}
		attrs = attrs[:len(attrs)-1]
	}
	return safe, line, nil
}

func (h *diagnosticHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h.blocked || h.bound >= maxDiagnosticAttrs {
		return h
	}
	budget := maxDiagnosticAttrs - h.bound
	frozen := freezeDiagnosticAttrs(attrs, len(h.groups), &budget)
	if len(frozen) == 0 {
		return h
	}
	copy := *h
	copy.bindings = append(append([]diagnosticBinding(nil), h.bindings...), diagnosticBinding{len(h.groups), frozen})
	copy.bound = maxDiagnosticAttrs - budget
	return &copy
}

func (h *diagnosticHandler) WithGroup(name string) slog.Handler {
	if name == "" || h.blocked {
		return h
	}
	copy := *h
	if !diagnosticGroupAllowed(name) || len(h.groups) >= maxDiagnosticDepth {
		copy.blocked = true
		return &copy
	}
	copy.groups = append(append([]string(nil), h.groups...), name)
	return &copy
}

func fallbackEnabled(handler slog.Handler, ctx context.Context, level slog.Level) (enabled bool) {
	if handler == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			enabled = false
		}
	}()
	return handler.Enabled(ctx, level)
}

func handleDiagnosticFallback(handler slog.Handler, ctx context.Context, record slog.Record) (err error) {
	defer func() {
		if recover() != nil {
			err = errDiagnosticFallback
		}
	}()
	if !handler.Enabled(ctx, record.Level) {
		return nil
	}
	return handler.Handle(ctx, record)
}

// Values are frozen at binding time. In particular, no LogValuer, Stringer,
// error formatting method, or arbitrary Any value is retained for later use.
func freezeDiagnosticAttrs(attrs []slog.Attr, depth int, budget *int) []slog.Attr {
	result := make([]slog.Attr, 0, min(len(attrs), *budget))
	for index, attr := range attrs {
		if *budget <= 0 || index >= maxInspectedAttrs {
			break
		}
		if len(attr.Key) > 32 {
			continue
		}
		if attr.Value.Kind() == slog.KindGroup {
			if depth >= maxDiagnosticDepth || attr.Key != "" && !diagnosticGroupAllowed(attr.Key) {
				continue
			}
			*budget--
			children := freezeDiagnosticAttrs(attr.Value.Group(), depth+1, budget)
			if len(children) > 0 {
				if attr.Key == "" {
					result = append(result, children...)
				} else {
					result = append(result, slog.GroupAttrs(attr.Key, children...))
				}
			}
			continue
		}
		if safe, ok := freezeDiagnosticValue(attr); ok {
			result = append(result, safe)
			*budget--
		}
	}
	return result
}

func filterDiagnosticAttrs(attrs []slog.Attr, spec diagnosticEvent, budget *int) []slog.Attr {
	var result []slog.Attr
	for _, attr := range attrs {
		if *budget <= 0 {
			break
		}
		if attr.Value.Kind() == slog.KindGroup {
			*budget--
			if children := filterDiagnosticAttrs(attr.Value.Group(), spec, budget); len(children) > 0 {
				result = append(result, slog.GroupAttrs(attr.Key, children...))
			}
		} else if spec.fields[attr.Key] {
			if attr.Key == "error_class" {
				allowed := diagnosticErrorClassAllowed(attr.Value.String())
				switch spec.name {
				case "transcode.progress.invalid":
					allowed = diagnosticProgressErrorClassAllowed(attr.Value.String())
				case "playback.operation.failed":
					allowed = allowed || diagnosticPlaybackErrorClassAllowed(attr.Value.String())
				}
				if !allowed {
					continue
				}
			}
			result = append(result, attr)
			*budget--
		}
	}
	return result
}

// Values and prior snapshots require unambiguous context at the same group level.
func filterDiagnosticProgressContext(attrs []slog.Attr) []slog.Attr {
	var fieldCount, truncatedCount, previousCount int
	var knownField, truncated, previousKnown bool
	for _, attr := range attrs {
		switch attr.Key {
		case "field":
			fieldCount++
			knownField = diagnosticProgressFieldAllowed(attr.Value.String())
		case "truncated":
			truncatedCount++
			truncated = attr.Value.Bool()
		case "previous_known":
			previousCount++
			previousKnown = attr.Value.Bool()
		}
	}
	var result []slog.Attr
	for _, attr := range attrs {
		if attr.Value.Kind() == slog.KindGroup {
			if children := filterDiagnosticProgressContext(attr.Value.Group()); len(children) > 0 {
				result = append(result, slog.GroupAttrs(attr.Key, children...))
			}
			continue
		}
		switch attr.Key {
		case "safe_value":
			if fieldCount != 1 || !knownField || truncatedCount != 1 || truncated {
				continue
			}
		case "output_ticks", "bytes", "ended":
			if previousCount != 1 || !previousKnown {
				continue
			}
		}
		result = append(result, attr)
	}
	return result
}

func diagnosticGroupAllowed(name string) bool {
	switch name {
	case "request", "http", "server", "transcode", "task", "library", "identity", "diagnostics", "context", "operation":
		return true
	}
	return false
}

func freezeDiagnosticValue(attr slog.Attr) (slog.Attr, bool) {
	key, value := attr.Key, attr.Value
	switch key {
	case "actor_id", "user_id", "session_id", "actor_credential_id", "library_id", "job_id", "item_id", "task_id", "run_id", "trigger_id", "request_id":
		if value.Kind() == slog.KindString && diagnosticIDAllowed(value.String()) {
			return slog.String(key, strings.ToLower(value.String())), true
		}
	case "device_id", "application_key_id", "revision":
		return diagnosticInteger(attr, 1, 1<<63-1)
	case "revoked_login_count", "bytes", "scanned", "added", "updated":
		return diagnosticInteger(attr, 0, 1<<63-1)
	case "output_ticks":
		return diagnosticInteger(attr, 0, 1<<63-1)
	case "line_bytes":
		return diagnosticInteger(attr, 0, 4097)
	case "captured_bytes":
		return diagnosticInteger(attr, 0, 4096)
	case "duration_ms", "queue_ms", "source_ms", "read_setup_ms", "read_admission_ms", "subtitle_slot_ms", "process_admission_ms",
		"ffmpeg_wall_ms", "descriptor_stat_ms", "read_cleanup_ms", "validate_ms", "revalidate_ms", "publish_ms",
		"subtitle_precheck_ms", "subtitle_window_ms", "subtitle_source_ms", "subtitle_cache_ms", "subtitle_parse_ms", "subtitle_render_ms", "subtitle_revalidate_ms",
		"subtitle_ready_before_ms", "subtitle_ready_after_ms":
		return diagnosticInteger(attr, 0, int64((7*24*time.Hour)/time.Millisecond))
	case "subtitle_attempt_id":
		if value.Kind() == slog.KindString && len(value.String()) == 32 && diagnosticIDAllowed(value.String()) {
			return slog.String(key, strings.ToLower(value.String())), true
		}
	case "subtitle_lookup":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "queued", "joined", "hit", "disk_hit", "backoff", "not_admitted", "inline":
				return slog.String(key, value.String()), true
			}
		}
	case "subtitle_tracks":
		return diagnosticInteger(attr, 0, 4096)
	case "subtitle_read":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "ready", "preparing", "busy", "cancelled", "failed":
				return slog.String(key, value.String()), true
			}
		}
	case "subtitle_outcome":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "ready", "backoff", "failed", "expired", "cancelled", "yielded", "source_retired", "shutdown", "retirement_unknown", "worker_unavailable":
				return slog.String(key, value.String()), true
			}
		}
	case "status":
		return diagnosticInteger(attr, 100, 599)
	case "exit_code":
		return diagnosticInteger(attr, -1, 255)
	case "administrator", "force_probe", "cancelled", "truncated", "previous_known", "ended", "wait_delay", "subtitle_fallback_single":
		if value.Kind() == slog.KindBool {
			return slog.Bool(key, value.Bool()), true
		}
	case "error":
		if value.Kind() == slog.KindAny {
			if err, ok := value.Any().(error); ok {
				return slog.String("error_class", ErrorClass(err)), true
			}
		}
	case "error_class":
		if value.Kind() == slog.KindString && (diagnosticErrorClassAllowed(value.String()) || diagnosticProgressErrorClassAllowed(value.String()) || diagnosticPlaybackErrorClassAllowed(value.String())) {
			return slog.String(key, value.String()), true
		}
	case "job_failure":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "cache_unavailable", "cache_space", "cache_quota", "job_quota", "hardware_unavailable", "persistence", "runtime_timeout", "startup_timeout", "progress_timeout", "invalid_output", "process_start", "process_progress", "unsupported", "source_unavailable", "process_failed", "cancelled", "session_cancelled", "source_replaced", "idle_timeout", "manager_closed":
				return slog.String(key, value.String()), true
			}
		}
	case "playback_stage":
		if value.Kind() == slog.KindString && diagnosticPlaybackStageAllowed(value.String()) {
			return slog.String(key, value.String()), true
		}
	case "hls_error_code":
		if value.Kind() == slog.KindString && (value.String() == "conversion_unavailable" || value.String() == "hls_unavailable") {
			return slog.String(key, value.String()), true
		}
	case "phase":
		if value.Kind() == slog.KindString && (value.String() == "Write" || value.String() == "finish") {
			return slog.String(key, value.String()), true
		}
	case "reason":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "missing_separator", "line_too_long", "invalid_time", "time_limit", "invalid_size", "negative_size", "invalid_state":
				return slog.String(key, value.String()), true
			}
		}
	case "field":
		if value.Kind() == slog.KindString && (value.String() == "unknown" || diagnosticProgressFieldAllowed(value.String())) {
			return slog.String(key, value.String()), true
		}
	case "line_sha256":
		if value.Kind() == slog.KindString && len(value.String()) == 64 && progressHashPattern.MatchString(value.String()) {
			return slog.String(key, value.String()), true
		}
	case "safe_value":
		if value.Kind() == slog.KindString && len(value.String()) <= 64 {
			text := value.String()
			if text == "continue" || text == "end" || text == "N/A" || progressValuePattern.MatchString(text) {
				return slog.String(key, text), true
			}
		}
	case "wait_error_class":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "none", "exit", "context_canceled", "context_deadline", "wait_delay", "other":
				return slog.String(key, value.String()), true
			}
		}
	case "method":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE":
				return slog.String(key, value.String()), true
			}
		}
	case "outcome":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "completed", "cancelled", "aborted":
				return slog.String(key, value.String()), true
			}
		}
	case "route":
		if value.Kind() == slog.KindString {
			if len(value.String()) <= 128 && diagnosticRoutes[value.String()] {
				return slog.String(key, value.String()), true
			}
			return slog.String(key, "unmatched"), true
		}
	case "version":
		if value.Kind() == slog.KindString && len(value.String()) <= 64 && buildVersionPattern.MatchString(value.String()) {
			return slog.String(key, value.String()), true
		}
	case "database":
		if value.Kind() == slog.KindString && value.String() == "postgresql" {
			return slog.String(key, "postgresql"), true
		}
	case "kind":
		if value.Kind() == slog.KindString && (value.String() == "admin" || value.String() == "emby") {
			return slog.String(key, value.String()), true
		}
	case "action":
		if value.Kind() == slog.KindString && (value.String() == "update_user" || value.String() == "reset_user_password") {
			return slog.String(key, value.String()), true
		}
	case "mode":
		if value.Kind() == slog.KindString {
			switch value.String() {
			case "audio", "video", "remux", "hls":
				return slog.String(key, value.String()), true
			}
		}
	}
	return slog.Attr{}, false
}

func diagnosticInteger(attr slog.Attr, minimum, maximum int64) (slog.Attr, bool) {
	var number int64
	switch attr.Value.Kind() {
	case slog.KindInt64:
		number = attr.Value.Int64()
	case slog.KindUint64:
		if attr.Value.Uint64() > uint64(maximum) {
			return slog.Attr{}, false
		}
		number = int64(attr.Value.Uint64())
	default:
		return slog.Attr{}, false
	}
	if number < minimum || number > maximum {
		return slog.Attr{}, false
	}
	return slog.Int64(attr.Key, number), true
}

func diagnosticIDAllowed(value string) bool {
	if len(value) != 32 && len(value) != 36 {
		return false
	}
	for index := 0; index < len(value); index++ {
		if len(value) == 36 && (index == 8 || index == 13 || index == 18 || index == 23) {
			if value[index] != '-' {
				return false
			}
			continue
		}
		character := value[index]
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F') {
			return false
		}
	}
	return true
}

func diagnosticErrorClassAllowed(value string) bool {
	switch value {
	case "none", "cancelled", "deadline_exceeded", "eof", "unexpected_eof", "not_found", "permission_denied", "closed", "network_error", "process_exit", "no_space", "connection_refused", "connection_closed", "io_error", "system_error", "unclassified",
		"panic", "database_lease_busy", "database_lease_unavailable", "listener_start_failed", "listener_failed", "address_in_use":
		return true
	}
	return false
}

func diagnosticPlaybackStageAllowed(value string) bool {
	switch value {
	case "subtitle_input", "subtitle_extraction", "subtitle_render", "hls_source", "hls_media_manifest", "hls_subtitle_manifest",
		"hls_runtime", "hls_segment_source", "hls_segment_policy", "hls_segment_timeline", "hls_segment_input",
		"hls_segment_admission", "hls_segment_paused", "hls_segment_read", "hls_segment_reauthorize", "hls_segment_stat",
		"hls_producer_source", "hls_producer_identity", "hls_producer_read_lease", "hls_producer_admission",
		"hls_cache_health", "hls_cache_accounting", "hls_cache_space",
		"hls_job_create", "hls_job_validate", "hls_job_begin", "hls_job_authorize", "hls_job_insert", "hls_job_commit":
		return true
	}
	return false
}

func diagnosticPlaybackErrorClassAllowed(value string) bool {
	switch value {
	case "paused_producer_unavailable", "manifest_limit", "invalid_playlist", "output_unavailable", "producer_failed", "producer_quota", "source_changed", "output_limit", "subtitle_extraction",
		"source_busy", "source_unavailable", "invalid_input", "invalid_admission", "manager_closed", "persistence", "runtime_unavailable",
		"cache_unavailable", "accounting_pending", "accounting_unknown", "invalid_record", "record_unauthorized", "record_conflict",
		"database_conflict", "database_constraint", "database_busy", "database_unavailable", "database_error":
		return true
	}
	return false
}

func diagnosticProgressErrorClassAllowed(value string) bool {
	switch value {
	case "cancelled", "process_start", "process_progress", "unsupported", "source_unavailable", "cache_unavailable", "process_failed":
		return true
	}
	return false
}

func diagnosticProgressFieldAllowed(value string) bool {
	switch value {
	case "frame", "fps", "stream_0_0_q", "bitrate", "total_size", "out_time_us", "out_time_ms", "out_time", "dup_frames", "drop_frames", "speed", "progress":
		return true
	}
	return false
}

type diagnosticEvent struct {
	name    string
	message string
	fields  map[string]bool
}

func diagnosticEventFor(message string) diagnosticEvent {
	if len(message) <= 80 {
		if spec, ok := diagnosticEvents[message]; ok {
			return spec
		}
	}
	return diagnosticEvent{name: "unclassified", message: "unclassified event"}
}

var diagnosticEvents = func() map[string]diagnosticEvent {
	events := make(map[string]diagnosticEvent)
	add := func(name, message string, fields ...string) {
		spec := diagnosticEvent{name: name, message: message, fields: make(map[string]bool, len(fields))}
		for _, field := range fields {
			spec.fields[field] = true
		}
		events[name], events[message] = spec, spec
	}
	add("server.starting", "server starting", "version", "database")
	add("server.listening", "server listening", "version", "database")
	add("server.restarting", "administrator restart rebuilding application generation")
	add("server.stopped", "server stopped", "error_class")
	add("server.shutdown.completed", "server shutdown completed", "duration_ms")
	add("server.shutdown.failed", "background work did not close cleanly", "error_class")
	add("request.completed", "request completed", "request_id", "method", "route", "status", "duration_ms", "bytes", "outcome",
		"subtitle_attempt_id", "subtitle_lookup", "subtitle_read", "subtitle_precheck_ms", "subtitle_window_ms", "subtitle_source_ms", "subtitle_cache_ms",
		"subtitle_parse_ms", "subtitle_render_ms", "subtitle_revalidate_ms", "subtitle_ready_before_ms", "subtitle_ready_after_ms",
		"read_setup_ms", "read_admission_ms", "subtitle_slot_ms", "process_admission_ms", "ffmpeg_wall_ms", "descriptor_stat_ms", "read_cleanup_ms")
	add(subtitlePreparationEvent, "subtitle preparation settled", "request_id", "subtitle_outcome", "duration_ms", "queue_ms", "source_ms",
		"read_setup_ms", "read_admission_ms", "subtitle_slot_ms", "process_admission_ms", "ffmpeg_wall_ms", "descriptor_stat_ms", "read_cleanup_ms",
		"validate_ms", "revalidate_ms", "publish_ms", "subtitle_tracks", "subtitle_fallback_single")
	add("request.panic", "request panic", "request_id")
	add("playback.operation.failed", "playback operation failed", "request_id", "job_id", "job_failure", "playback_stage", "error_class", "hls_error_code", "status")
	add("activity.retention.retry", "activity retention will retry", "error_class")
	add("task.scheduling.retry", "Task scheduling will retry; scheduler readiness is unavailable", "error_class")
	add("task.coordination.retry", "Task coordination will retry", "error_class")
	add("task.analysis_admission.deferred", "Analysis admission exceeded its SQL budget; retry deferred", "task_id", "trigger_id")
	add("administrator.setup.completed", "administrator setup completed", "user_id")
	add("user.created", "user created", "actor_id", "user_id", "administrator")
	add("administrator.device.updated", "administrator device options updated", "actor_id", "device_id")
	add("administrator.device.removed", "administrator device removed", "actor_id", "device_id", "revoked_login_count")
	add("administrator.metadata.updated", "administrator metadata mutation", "actor_id", "item_id", "revision")
	add("administrator.session.revoked", "administrator session revocation", "actor_id", "user_id", "session_id", "kind")
	add("administrator.user.updated", "administrator user mutation", "actor_id", "user_id", "action")
	add("application_key.created", "application key created", "actor_credential_id", "application_key_id")
	add("application_key.revealed", "application key revealed", "actor_credential_id", "application_key_id")
	add("application_key.revoked", "application key revoked", "application_key_id")
	add("compatibility.device.updated", "compatibility device options updated", "actor_credential_id", "device_id")
	add("compatibility.device.removed", "compatibility device removed", "actor_credential_id", "device_id", "revoked_login_count")
	add("library.created", "library created", "actor_id", "library_id")
	add("library.removed", "library removed", "actor_id", "library_id")
	add("library.scan.requested", "library scan requested", "actor_id", "library_id", "job_id", "force_probe")
	add("library.initial_scan.failed", "created library initial scan unavailable", "actor_id", "library_id", "error_class")
	add("library.scan.finalization.retry", "Retrying scan job finalization", "job_id", "error_class")
	for _, operation := range []string{"task", "settings", "identity", "library", "compatibility configuration", "compatibility task"} {
		add(strings.ReplaceAll(operation, " ", ".")+".operation.failed", operation+" operation failed", "request_id", "error_class")
	}
	add("transcode.completed", "transcode completed", "job_id", "request_id", "item_id", "duration_ms", "bytes", "mode", "exit_code", "cancelled")
	add("transcode.failed", "transcode failed", "job_id", "request_id", "item_id", "duration_ms", "mode", "exit_code", "cancelled", "error_class")
	add("transcode.producer.failed", "transcode producer failed", "job_id", "job_failure")
	add("transcode.progress.invalid", "transcode progress rejected", "job_id", "error_class", "phase", "reason", "field",
		"line_bytes", "captured_bytes", "truncated", "line_sha256", "safe_value", "previous_known", "output_ticks", "bytes", "ended",
		"wait_delay", "wait_error_class", "exit_code")
	return events
}()

// Every entry is a route registration literal or a fixed middleware category.
// Unknown patterns are reduced to "unmatched" instead of exposing URL data.
var diagnosticRoutes = func() map[string]bool {
	routes := make(map[string]bool)
	for _, pattern := range strings.Split(strings.TrimSpace(`
unmatched
websocket
cors
/
/admin/
/admin/v1/
/emby/
DELETE /admin/v1/items/{id}/images/Backdrop/local-lock
DELETE /admin/v1/libraries/{id}
DELETE /admin/v1/session
DELETE /emby/Auth/Keys/{Key}
DELETE /emby/Devices
DELETE /emby/ScheduledTasks/Running/{id}
DELETE /emby/Videos/ActiveEncodings
GET /{$}
GET /admin
GET /admin/v1/activity
GET /admin/v1/api-keys
GET /admin/v1/bootstrap
GET /admin/v1/capabilities
GET /admin/v1/devices
GET /admin/v1/items/{id}/images/Backdrop/local-lock
GET /admin/v1/items/{id}/metadata
GET /admin/v1/jobs
GET /admin/v1/libraries
GET /admin/v1/libraries/{id}/items
GET /admin/v1/logs
GET /admin/v1/logs/{name}/download
GET /admin/v1/logs/{name}/lines
GET /admin/v1/overview
GET /admin/v1/session
GET /admin/v1/sessions
GET /admin/v1/settings
GET /admin/v1/storage/roots
GET /admin/v1/task-runs/{id}
GET /admin/v1/tasks
GET /admin/v1/tasks/{id}
GET /admin/v1/tasks/{id}/runs
GET /admin/v1/users
GET /admin/v1/users/{id}
GET /emby/Auth/Keys
GET /emby/Devices
GET /emby/Devices/Info
GET /emby/Devices/Options
GET /emby/Items
GET /emby/Items/{Id}/Images
GET /emby/Items/{Id}/Images/{Type}
GET /emby/Items/{Id}/Images/{Type}/{Index}
GET /emby/Items/{Id}/PlaybackInfo
GET /emby/Library/VirtualFolders/Query
GET /emby/ScheduledTasks
GET /emby/ScheduledTasks/{id}
GET /emby/Sessions
GET /emby/Shows/{Id}/Episodes
GET /emby/Shows/{Id}/Seasons
GET /emby/Shows/NextUp
GET /emby/System/ActivityLog/Entries
GET /emby/System/Configuration
GET /emby/System/Configuration/{key}
GET /emby/System/Info
GET /emby/System/Info/Public
GET /emby/System/Logs/Query
GET /emby/System/Logs/{name}
GET /emby/System/Logs/{name}/Lines
GET /emby/System/Ping
GET /emby/Users
GET /emby/Users/{Id}
GET /emby/Users/{UserId}/Items
GET /emby/Users/{UserId}/Items/{Id}
GET /emby/Users/{UserId}/Items/Latest
GET /emby/Users/{UserId}/Items/Resume
GET /emby/Users/{UserId}/Items/Root
GET /emby/Users/{UserId}/Views
GET /emby/Users/Public
GET /emby/Users/Query
GET /emby/Videos/{Id}/live_subtitles.m3u8
GET /emby/Videos/{Id}/subtitles.m3u8
GET /healthz
GET /readyz
POST /admin/v1/api-keys
POST /admin/v1/api-keys/{id}/reveal
POST /admin/v1/api-keys/{id}/revoke
POST /admin/v1/bootstrap
POST /admin/v1/devices/{id}/delete
POST /admin/v1/devices/{id}/options
POST /admin/v1/items/{id}/images/Backdrop/local-lock
POST /admin/v1/items/{id}/images/Backdrop/reread-local
POST /admin/v1/items/{id}/metadata/reread-local-nfo
POST /admin/v1/jobs/{id}/cancel
POST /admin/v1/libraries
POST /admin/v1/libraries/{id}/scan
POST /admin/v1/libraries/{id}/series-nfo-audit
POST /admin/v1/session
POST /admin/v1/sessions/{id}/revoke
POST /admin/v1/settings/reset
POST /admin/v1/task-runs/{id}/cancel
POST /admin/v1/tasks/{id}/runs
POST /admin/v1/tasks/{id}/triggers/preview
POST /admin/v1/users
POST /admin/v1/users/{id}/password
POST /emby/Auth/Keys
POST /emby/Auth/Keys/{Key}/Delete
POST /emby/Devices/Delete
POST /emby/Devices/Options
POST /emby/Items/{Id}/PlaybackInfo
POST /emby/Library/Refresh
POST /emby/Library/VirtualFolders
POST /emby/Library/VirtualFolders/Delete
POST /emby/ScheduledTasks/{path...}
POST /emby/ScheduledTasks/Running/{id}
POST /emby/ScheduledTasks/Running/{id}/Delete
POST /emby/Sessions/{Id}/Command
POST /emby/Sessions/{Id}/Command/{Command}
POST /emby/Sessions/{Id}/Playing
POST /emby/Sessions/{Id}/Playing/{Command}
POST /emby/Sessions/Capabilities
POST /emby/Sessions/Capabilities/Full
POST /emby/Sessions/Logout
POST /emby/Sessions/Playing/Ping
POST /emby/System/Configuration
POST /emby/System/Configuration/{key}
POST /emby/System/Configuration/Partial
POST /emby/System/Ping
POST /emby/Users/{Id}/Authenticate
POST /emby/Users/AuthenticateByName
POST /emby/Videos/ActiveEncodings/Delete
POST /emby/Videos/{Id}/hls2/{PlaylistId}/startup-recovery/{AttemptId}
PUT /admin/v1/items/{id}/metadata
PUT /admin/v1/settings
PUT /admin/v1/tasks/{id}/triggers
PUT /admin/v1/users/{id}
`), "\n") {
		routes[pattern] = true
	}
	for _, base := range []string{"/emby/Videos", "/emby/videos", "/Videos", "/videos", "/emby/Audio", "/emby/audio", "/Audio", "/audio"} {
		routes["GET "+base+"/{Id}/stream"] = true
		routes["GET "+base+"/{Id}/{StreamFileName}"] = true
	}
	for _, resource := range []string{"Videos", "Items"} {
		base := "GET /emby/" + resource + "/{Id}/{MediaSourceId}/Subtitles/{Index}/"
		routes[base+"{SubtitleFileName}"] = true
		routes[base+"{StartPositionTicks}/{SubtitleFileName}"] = true
	}
	for _, resource := range []string{"Genres", "Tags", "Studios", "Persons"} {
		routes["GET /emby/"+resource] = true
		if resource != "Tags" {
			routes["GET /emby/"+resource+"/{Name}"] = true
		}
	}
	for _, resource := range []string{"Videos", "Audio"} {
		base := "GET /emby/" + resource + "/{Id}/"
		for _, suffix := range []string{"master.m3u8", "main.m3u8", "hls1/{PlaylistId}/{SegmentFile}", "hls2/{PlaylistId}/{Artifact}"} {
			routes[base+suffix] = true
		}
	}
	for _, suffix := range []string{"", "/Progress", "/Stopped"} {
		routes["POST /emby/Sessions/Playing"+suffix] = true
	}
	for _, action := range []string{"PlayedItems", "FavoriteItems"} {
		base := "/emby/Users/{UserId}/" + action + "/{Id}"
		routes["POST "+base], routes["DELETE "+base], routes["POST "+base+"/Delete"] = true, true, true
	}
	return routes
}()
