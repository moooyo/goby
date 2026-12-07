package storagepaths

import (
	"errors"
	"path"
	"path/filepath"
	"strings"
)

const (
	// MaxPathBytes bounds accepted path lengths across storage validation.
	MaxPathBytes = 4096
	// MaxEntryNameBytes matches the POSIX NAME_MAX byte limit for a single path component.
	MaxEntryNameBytes = 255
	// DefaultMaxRelativeComponents bounds nested component counts for root-relative paths.
	DefaultMaxRelativeComponents = 129
)

// ErrLinkTargetBudget indicates a symlink target exceeded length or NUL-byte limits.
var ErrLinkTargetBudget = errors.New("symlink target exceeds observation budget")

// Within reports whether child is equal to or contained beneath parent.
func Within(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// Overlap reports whether either path contains the other (including equality).
func Overlap(a, b string) bool {
	return Within(a, b) || Within(b, a)
}

// HasTraversal reports whether path contains any ".." component under either
// forward-slash or backslash separators.
func HasTraversal(p string) bool {
	for _, component := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if component == ".." {
			return true
		}
	}
	return false
}

// ValidAbsoluteMediaPath checks whether p is a bounded, NUL-free absolute path
// with non-whitespace content and no parent-directory traversal components.
func ValidAbsoluteMediaPath(p string) bool {
	return strings.TrimSpace(p) != "" && len(p) <= MaxPathBytes && !strings.ContainsRune(p, '\x00') &&
		filepath.IsAbs(p) && !HasTraversal(p)
}

// ValidStorageDirectoryPath checks whether p is an exact canonical absolute
// directory path suitable for committed library storage registrations.
func ValidStorageDirectoryPath(p string) bool {
	return p != "" && len(p) <= MaxPathBytes && filepath.IsAbs(p) && filepath.Clean(p) == p &&
		!strings.ContainsRune(p, '\x00') && !HasTraversal(p)
}

// NormalizeRootRelative converts legacy empty relative paths at an anchor root
// to ".", while leaving all other relative paths untouched.
func NormalizeRootRelative(registeredPath, allowedPath, relativePath string) string {
	if relativePath == "" && registeredPath == allowedPath {
		return "."
	}
	return relativePath
}

// ValidMediaSourceRelative reports whether p is a non-empty local relative path
// without traversal components, backslashes, or NUL bytes.
func ValidMediaSourceRelative(p string) bool {
	return p != "" && filepath.IsLocal(p) && !HasTraversal(p) && !strings.ContainsAny(p, "\\\x00")
}

// ValidLibraryRootRelative reports whether p is a non-empty local relative path
// for Linux root components (where backslashes are literal characters) without
// traversal components or NUL bytes.
func ValidLibraryRootRelative(p string) bool {
	return p != "" && filepath.IsLocal(p) && !HasTraversal(p) && !strings.ContainsRune(p, '\x00')
}

// ValidEntryName reports whether name is a safe single relative path component
// without slashes, backslashes, or NUL bytes.
func ValidEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= MaxEntryNameBytes &&
		!strings.ContainsAny(name, "/\\\x00")
}

// ValidRawName reports whether name is a valid raw POSIX directory entry name
// (allowing literal backslashes on Linux, excluding "/", ".", "..", and NUL).
func ValidRawName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= MaxEntryNameBytes &&
		!strings.ContainsAny(name, "/\x00")
}

// CanonicalRelative validates and slash-normalizes a root-relative path.
// When allowRoot is true, "." is accepted. Component count is bounded by
// maxComponents (or DefaultMaxRelativeComponents when <= 0).
func CanonicalRelative(relative string, allowRoot bool, maxComponents int) (string, bool) {
	if maxComponents <= 0 {
		maxComponents = DefaultMaxRelativeComponents
	}
	if relative == "" || len(relative) > MaxPathBytes || strings.ContainsRune(relative, '\x00') ||
		filepath.IsAbs(relative) {
		return "", false
	}
	relative = filepath.ToSlash(relative)
	if relative == "." {
		return relative, allowRoot
	}
	if strings.Contains(relative, "\\") || strings.HasPrefix(relative, "/") || path.Clean(relative) != relative {
		return "", false
	}
	remaining, components := relative, 0
	for remaining != "" {
		components++
		component, rest, _ := strings.Cut(remaining, "/")
		if components > maxComponents || !ValidEntryName(component) {
			return "", false
		}
		remaining = rest
	}
	return relative, true
}

// SymlinkResolution captures the pure path result of evaluating one symlink
// target relative to an approved root anchor.
type SymlinkResolution struct {
	// Relative is the cleaned anchor-relative path when Inside is true.
	Relative string
	// Redirected is the combined absolute target path when Inside is false.
	Redirected string
	// Inside reports whether the target remained inside allowedPath.
	Inside bool
}

// ResolveSymlinkTarget resolves a symlink target encountered at linkName beneath
// allowedPath against the remaining unwalked path components. It performs pure
// path arithmetic without touching the filesystem.
func ResolveSymlinkTarget(allowedPath, linkName, target string, pending []string) (SymlinkResolution, error) {
	if len(target) > MaxPathBytes || strings.ContainsRune(target, '\x00') {
		return SymlinkResolution{}, ErrLinkTargetBudget
	}
	var err error
	if filepath.IsAbs(target) {
		if !Within(allowedPath, target) {
			redirected := filepath.Join(append([]string{target}, pending...)...)
			return SymlinkResolution{Redirected: redirected, Inside: false}, nil
		}
		target, err = filepath.Rel(allowedPath, target)
	} else {
		target = filepath.Join(filepath.Dir(linkName), target)
	}
	target = filepath.Clean(target)
	if err != nil || len(target) > MaxPathBytes || filepath.IsAbs(target) || HasTraversal(target) {
		redirected := filepath.Join(append([]string{filepath.Join(allowedPath, target)}, pending...)...)
		return SymlinkResolution{Redirected: redirected, Inside: false}, nil
	}
	return SymlinkResolution{Relative: target, Inside: true}, nil
}

// RelocatePath rebases currentPath from oldRoot to newRoot when currentPath is
// contained within oldRoot. It returns the rebased cleaned path and true, or
// ("", false) when currentPath is not within oldRoot.
func RelocatePath(oldRoot, newRoot, currentPath string) (string, bool) {
	cleanOld := filepath.Clean(oldRoot)
	cleanNew := filepath.Clean(newRoot)
	cleanCur := filepath.Clean(currentPath)
	if !Within(cleanOld, cleanCur) {
		return "", false
	}
	rel, err := filepath.Rel(cleanOld, cleanCur)
	if err != nil {
		return "", false
	}
	if rel == "." {
		return cleanNew, true
	}
	return filepath.Join(cleanNew, rel), true
}
