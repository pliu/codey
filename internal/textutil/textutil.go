// Package textutil holds tiny string helpers shared across packages.
package textutil

import "unicode/utf8"

// Truncate caps s at n bytes, replacing the tail with "..." when it was cut.
// The cut never splits a UTF-8 rune, so the result is valid UTF-8 whenever s is.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 3 {
		return cutAtRuneBoundary(s, n)
	}
	return cutAtRuneBoundary(s, n-3) + "..."
}

// cutAtRuneBoundary returns at most the first n bytes of s, backing up as
// needed so a multi-byte rune is dropped whole rather than split. The caller
// guarantees n < len(s).
func cutAtRuneBoundary(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ShortSHA abbreviates a commit SHA to 7 characters for logs and prompts.
func ShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
