package providerext

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

var (
	// ErrInvalidTemplate indicates malformed placeholder syntax, unknown placeholders,
	// or forbidden control characters/CRLF injection.
	ErrInvalidTemplate = errors.New("invalid template")

	// ErrUndeclaredSecret indicates a template referenced a secret that was not
	// declared in the manifest or not provided by the operator.
	ErrUndeclaredSecret = errors.New("undeclared or missing secret")
)

var allowedVarPlaceholders = map[string]struct{}{
	"query":       {},
	"year":        {},
	"external_id": {},
	"lang":        {},
}

type templateToken struct {
	isPlaceholder bool
	literal       string
	varName       string
	secretName    string
}

func parseTemplate(tpl string) ([]templateToken, error) {
	if hasControlChar(tpl) {
		return nil, fmt.Errorf("%w: template contains control characters", ErrInvalidTemplate)
	}
	var tokens []templateToken
	rest := tpl
	for len(rest) > 0 {
		openIdx := strings.Index(rest, "{{")
		closeIdx := strings.Index(rest, "}}")
		if closeIdx >= 0 && (openIdx < 0 || closeIdx < openIdx) {
			return nil, fmt.Errorf("%w: unexpected closing braces '}}'", ErrInvalidTemplate)
		}
		if openIdx < 0 {
			tokens = append(tokens, templateToken{literal: rest})
			break
		}
		if openIdx > 0 {
			tokens = append(tokens, templateToken{literal: rest[:openIdx]})
		}
		afterOpen := rest[openIdx+2:]
		endIdx := strings.Index(afterOpen, "}}")
		if endIdx < 0 {
			return nil, fmt.Errorf("%w: unclosed placeholder '{{'", ErrInvalidTemplate)
		}
		expr := afterOpen[:endIdx]
		if strings.Contains(expr, "{{") || strings.Contains(expr, "{") || strings.Contains(expr, "}") {
			return nil, fmt.Errorf("%w: malformed placeholder %q", ErrInvalidTemplate, expr)
		}
		tok, err := parsePlaceholderExpr(expr)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, tok)
		rest = afterOpen[endIdx+2:]
	}
	return tokens, nil
}

func parsePlaceholderExpr(expr string) (templateToken, error) {
	if expr == "" {
		return templateToken{}, fmt.Errorf("%w: empty placeholder", ErrInvalidTemplate)
	}
	if strings.HasPrefix(expr, "secret:") {
		secretName := strings.TrimPrefix(expr, "secret:")
		if !isValidSecretName(secretName) {
			return templateToken{}, fmt.Errorf("%w: invalid secret placeholder %q", ErrInvalidTemplate, expr)
		}
		return templateToken{isPlaceholder: true, secretName: secretName}, nil
	}
	if _, ok := allowedVarPlaceholders[expr]; ok {
		return templateToken{isPlaceholder: true, varName: expr}, nil
	}
	return templateToken{}, fmt.Errorf("%w: unknown placeholder %q", ErrInvalidTemplate, expr)
}

func validateTemplatePlaceholders(tpl string, declaredSecrets map[string]struct{}) error {
	tokens, err := parseTemplate(tpl)
	if err != nil {
		return err
	}
	for _, tok := range tokens {
		if tok.isPlaceholder && tok.secretName != "" {
			if _, ok := declaredSecrets[tok.secretName]; !ok {
				return fmt.Errorf("%w: secret %q is not declared in manifest", ErrUndeclaredSecret, tok.secretName)
			}
		}
	}
	return nil
}

// ExpandPathTemplate expands supported placeholders in an HTTP path template,
// escaping every substituted value with url.PathEscape and rejecting path
// traversal segments, undeclared secrets, unknown placeholders, and control chars.
func ExpandPathTemplate(tpl string, vars map[string]string, secrets map[string]string) (string, error) {
	if !strings.HasPrefix(tpl, "/") {
		return "", fmt.Errorf("%w: path template must start with '/'", ErrInvalidTemplate)
	}
	if strings.ContainsAny(tpl, " \t?#\\") {
		return "", fmt.Errorf("%w: path template contains forbidden characters", ErrInvalidTemplate)
	}
	tokens, err := parseTemplate(tpl)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.Grow(len(tpl) + 32)
	for _, tok := range tokens {
		if !tok.isPlaceholder {
			b.WriteString(tok.literal)
			continue
		}
		val, err := resolveTokenValue(tok, vars, secrets)
		if err != nil {
			return "", err
		}
		if val == "." || val == ".." {
			return "", fmt.Errorf("%w: path traversal value is forbidden", ErrInvalidTemplate)
		}
		b.WriteString(url.PathEscape(val))
	}

	expanded := b.String()
	if !strings.HasPrefix(expanded, "/") {
		return "", fmt.Errorf("%w: expanded path must start with '/'", ErrInvalidTemplate)
	}
	for _, seg := range strings.Split(expanded[1:], "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: expanded path contains traversal segment", ErrInvalidTemplate)
		}
	}
	return expanded, nil
}

// ExpandValueTemplate expands supported placeholders in a query parameter or
// HTTP header value template, rejecting unknown placeholders, undeclared/missing
// secrets, and CRLF or control-character injection.
func ExpandValueTemplate(tpl string, vars map[string]string, secrets map[string]string) (string, error) {
	tokens, err := parseTemplate(tpl)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.Grow(len(tpl) + 32)
	for _, tok := range tokens {
		if !tok.isPlaceholder {
			b.WriteString(tok.literal)
			continue
		}
		val, err := resolveTokenValue(tok, vars, secrets)
		if err != nil {
			return "", err
		}
		b.WriteString(val)
	}
	expanded := b.String()
	if hasControlChar(expanded) {
		return "", fmt.Errorf("%w: expanded value contains control characters", ErrInvalidTemplate)
	}
	return expanded, nil
}

func resolveTokenValue(tok templateToken, vars map[string]string, secrets map[string]string) (string, error) {
	var val string
	if tok.secretName != "" {
		v, ok := secrets[tok.secretName]
		if !ok || v == "" {
			return "", fmt.Errorf("%w: secret %q is not provided", ErrUndeclaredSecret, tok.secretName)
		}
		val = v
	} else {
		val = vars[tok.varName]
	}
	if hasControlChar(val) {
		return "", fmt.Errorf("%w: placeholder value contains control characters", ErrInvalidTemplate)
	}
	return val, nil
}

type pathSegmentKind int

const (
	segField pathSegmentKind = iota
	segIndex
	segWildcard
)

type pathSegment struct {
	kind  pathSegmentKind
	field string
	index int
}

// ValidateJSONPath checks that path is syntactically valid and respects length
// (<= 128) and depth (<= 16) limits.
func ValidateJSONPath(path string) error {
	_, err := parseJSONPath(path)
	return err
}

func parseJSONPath(path string) ([]pathSegment, error) {
	if path == "" {
		return nil, errors.New("JSON path must not be empty")
	}
	if len(path) > MaxJSONPathLength {
		return nil, fmt.Errorf("JSON path exceeds %d bytes", MaxJSONPathLength)
	}
	if hasControlChar(path) || strings.ContainsAny(path, " \t") {
		return nil, errors.New("JSON path must not contain whitespace or control characters")
	}

	var segs []pathSegment
	i := 0
	n := len(path)
	expectSegment := true

	for i < n {
		c := path[i]
		if c == '.' {
			if expectSegment || i == n-1 {
				return nil, errors.New("unexpected '.' in JSON path")
			}
			i++
			expectSegment = true
			continue
		}
		if c == ']' {
			return nil, errors.New("unexpected ']' in JSON path")
		}
		if c == '[' {
			if len(segs) > 0 && expectSegment {
				return nil, errors.New("unexpected '[' after '.' in JSON path")
			}
			end := strings.IndexByte(path[i+1:], ']')
			if end < 0 {
				return nil, errors.New("unclosed '[' in JSON path")
			}
			inner := path[i+1 : i+1+end]
			if inner == "" {
				return nil, errors.New("empty bracket expression '[]' in JSON path")
			}
			if inner == "*" {
				segs = append(segs, pathSegment{kind: segWildcard})
			} else {
				if !isAllDigits(inner) {
					return nil, fmt.Errorf("invalid array index %q in JSON path", inner)
				}
				idx, err := strconv.Atoi(inner)
				if err != nil || idx < 0 {
					return nil, fmt.Errorf("array index out of range %q in JSON path", inner)
				}
				segs = append(segs, pathSegment{kind: segIndex, index: idx})
			}
			if len(segs) > MaxJSONPathDepth {
				return nil, fmt.Errorf("JSON path depth exceeds maximum of %d", MaxJSONPathDepth)
			}
			i = i + 1 + end + 1
			expectSegment = false
			if i < n && path[i] != '.' && path[i] != '[' {
				return nil, errors.New("expected '.' or '[' after ']' in JSON path")
			}
			continue
		}

		if !expectSegment {
			return nil, errors.New("missing '.' separator in JSON path")
		}
		start := i
		for i < n && path[i] != '.' && path[i] != '[' && path[i] != ']' {
			i++
		}
		field := path[start:i]
		if field == "" {
			return nil, errors.New("empty field segment in JSON path")
		}
		segs = append(segs, pathSegment{kind: segField, field: field})
		if len(segs) > MaxJSONPathDepth {
			return nil, fmt.Errorf("JSON path depth exceeds maximum of %d", MaxJSONPathDepth)
		}
		expectSegment = false
	}

	if len(segs) == 0 || expectSegment {
		return nil, errors.New("incomplete JSON path")
	}
	return segs, nil
}

func resolveJSONPath(doc any, path string) ([]any, bool) {
	if doc == nil || path == "" {
		return nil, false
	}
	segs, err := parseJSONPath(path)
	if err != nil {
		return nil, false
	}

	current := []any{doc}
	usedWildcard := false

	for _, seg := range segs {
		if len(current) == 0 {
			return nil, usedWildcard
		}
		next := make([]any, 0, min(len(current), MaxJSONPathItems))
		switch seg.kind {
		case segField:
			for _, node := range current {
				m, ok := node.(map[string]any)
				if !ok {
					continue
				}
				v, exists := m[seg.field]
				if !exists {
					continue
				}
				next = append(next, v)
				if len(next) >= MaxJSONPathItems {
					break
				}
			}
		case segIndex:
			for _, node := range current {
				arr, ok := node.([]any)
				if !ok || seg.index >= len(arr) {
					continue
				}
				next = append(next, arr[seg.index])
				if len(next) >= MaxJSONPathItems {
					break
				}
			}
		case segWildcard:
			usedWildcard = true
			for _, node := range current {
				arr, ok := node.([]any)
				if !ok {
					continue
				}
				for _, item := range arr {
					next = append(next, item)
					if len(next) >= MaxJSONPathItems {
						break
					}
				}
				if len(next) >= MaxJSONPathItems {
					break
				}
			}
		}
		current = next
	}
	return current, usedWildcard
}

// ExtractString extracts the first scalar value at path as a string.
func ExtractString(doc any, path string) string {
	vals, _ := resolveJSONPath(doc, path)
	for _, v := range vals {
		if s, ok := scalarToString(v); ok {
			return s
		}
	}
	return ""
}

// ExtractStringSlice extracts up to MaxJSONPathItems (64) scalar strings matched by path.
func ExtractStringSlice(doc any, path string) []string {
	vals, _ := resolveJSONPath(doc, path)
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(vals), MaxJSONPathItems))
	appendScalar := func(v any) {
		if len(out) >= MaxJSONPathItems {
			return
		}
		if s, ok := scalarToString(v); ok && s != "" {
			out = append(out, s)
		}
	}
	for _, v := range vals {
		if len(out) >= MaxJSONPathItems {
			break
		}
		if arr, ok := v.([]any); ok {
			for _, item := range arr {
				appendScalar(item)
				if len(out) >= MaxJSONPathItems {
					break
				}
			}
			continue
		}
		appendScalar(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ExtractFloat extracts the first numeric value at path as a finite float64.
func ExtractFloat(doc any, path string) (float64, bool) {
	vals, _ := resolveJSONPath(doc, path)
	for _, v := range vals {
		if f, ok := valueToFloat(v); ok {
			return f, true
		}
	}
	return 0, false
}

// ExtractInt extracts the first integer value at path as an int.
func ExtractInt(doc any, path string) (int, bool) {
	vals, _ := resolveJSONPath(doc, path)
	for _, v := range vals {
		if n, ok := valueToInt(v); ok {
			return n, true
		}
	}
	return 0, false
}

// ExtractArray extracts a bounded array (<= 64 elements) from doc at path.
// If path is empty and doc itself is a []any, doc is returned capped at 64 elements.
func ExtractArray(doc any, path string) []any {
	if doc == nil {
		return nil
	}
	if path == "" {
		arr, ok := doc.([]any)
		if !ok || len(arr) == 0 {
			return nil
		}
		return capAnySlice(arr)
	}
	vals, usedWildcard := resolveJSONPath(doc, path)
	if len(vals) == 0 {
		return nil
	}
	if usedWildcard {
		return capAnySlice(vals)
	}
	if arr, ok := vals[0].([]any); ok && len(arr) > 0 {
		return capAnySlice(arr)
	}
	return nil
}

func capAnySlice(in []any) []any {
	n := min(len(in), MaxJSONPathItems)
	out := make([]any, n)
	copy(out, in[:n])
	return out
}

func scalarToString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "", false
		}
		if math.Trunc(x) == x && x >= math.MinInt64 && x <= math.MaxInt64 {
			return strconv.FormatInt(int64(x), 10), true
		}
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return "", false
	}
}

func valueToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case json.Number:
		f, err := strconv.ParseFloat(x.String(), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func valueToInt(v any) (int, bool) {
	const maxInt = int64(^uint(0) >> 1)
	const minInt = -maxInt - 1

	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		if x < minInt || x > maxInt {
			return 0, false
		}
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, false
		}
		if x < float64(minInt) || x > float64(maxInt) {
			return 0, false
		}
		return int(x), true
	case json.Number:
		if i, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			if i < minInt || i > maxInt {
				return 0, false
			}
			return int(i), true
		}
		f, err := strconv.ParseFloat(x.String(), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		if f < float64(minInt) || f > float64(maxInt) {
			return 0, false
		}
		return int(f), true
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil || i < minInt || i > maxInt {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}
