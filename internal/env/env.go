// Package env provides helpers for manipulating process environment slices.
package env

import (
	"runtime"
	"slices"
	"strings"
)

// KeysEqual compares environment-variable names using the current platform's
// case-sensitivity rules.
func KeysEqual(a, b string) bool {
	return envKeyEqual(runtime.GOOS == "windows", a, b)
}

// Merge returns a copy of base with entries replaced or appended from
// overrides. Variable names are compared case-insensitively on Windows and
// case-sensitively elsewhere.
func Merge(base, overrides []string) []string {
	return merge(runtime.GOOS == "windows", base, overrides)
}

func merge(isWindows bool, base, overrides []string) []string {
	out := slices.Clone(base)
	for _, kv := range overrides {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq || key == "" {
			continue
		}
		out = slices.DeleteFunc(out, func(existing string) bool {
			existingKey, _, ok := strings.Cut(existing, "=")
			return ok && existingKey != "" && envKeyEqual(isWindows, existingKey, key)
		})
		out = append(out, kv)
	}
	return out
}

func envKeyEqual(isWindows bool, a, b string) bool {
	if isWindows {
		return strings.EqualFold(a, b)
	}
	return a == b
}
