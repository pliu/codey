// Package textutil holds tiny string helpers shared across packages.
package textutil

// Truncate caps s at n bytes, replacing the tail with "..." when it was cut.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 3 {
		return s[:n]
	}
	return s[:n-3] + "..."
}

// ShortSHA abbreviates a commit SHA to 7 characters for logs and prompts.
func ShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
