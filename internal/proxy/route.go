// Package proxy sits in front of shortlink and limits requests by rule.
package proxy

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/PjnSai/ratelimit/internal/config"
)

var (
	// ErrUncleanPath gets a 400 (SPEC 6.4).
	ErrUncleanPath = errors.New("path is not in clean form")
	// ErrOpsPath gets a 404 (M14).
	ErrOpsPath = errors.New("ops path is not served through the proxy")
)

// opsPaths are shortlink's own ops endpoints. Anything at or below them is
// refused for every method.
var opsPaths = []string{"/metrics", "/healthz", "/readyz"}

// shortCodeLength matches shortlink's codes: 7 base62 characters.
const shortCodeLength = 7

// Route returns the rule a request falls under, checked in the SPEC 7 order:
// clean path, ops block, then the rules from most to least specific.
func Route(method string, u *url.URL) (string, error) {
	if !isClean(u) {
		return "", ErrUncleanPath
	}
	if isOpsPath(u.Path) {
		return "", ErrOpsPath
	}
	return matchRule(method, u.Path), nil
}

// isClean refuses paths that Go's router on shortlink would read differently
// from the decoded path matched here: doubled slashes, "." or ".." segments
// (plain or percent-encoded) and encoded slashes. Otherwise a strict rule
// could be dodged with a disguised path.
func isClean(u *url.URL) bool {
	raw := u.EscapedPath()
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "//") {
		return false
	}
	if strings.Contains(strings.ToLower(raw), "%2f") {
		return false
	}
	// The decoded path also catches %2e%2e, which the raw path hides.
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isOpsPath(p string) bool {
	for _, ops := range opsPaths {
		if under(p, ops) {
			return true
		}
	}
	return false
}

func matchRule(method, p string) string {
	switch {
	case method == http.MethodPost && p == "/api/v1/admin/login":
		return config.RuleAdminLogin
	case under(p, "/api/v1/admin"):
		return config.RuleAdmin
	case method == http.MethodPost && p == "/api/v1/links":
		return config.RuleCreate
	case under(p, "/api/v1/manage"):
		return config.RuleManage
	case (method == http.MethodGet || method == http.MethodHead) && isShortCode(p):
		return config.RuleRedirect
	default:
		return config.RuleDefault
	}
}

// under reports whether p is dir itself or anything below it, so
// /api/v1/administrator doesn't count as being under /api/v1/admin.
func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func isShortCode(p string) bool {
	code, ok := strings.CutPrefix(p, "/")
	if !ok || len(code) != shortCodeLength {
		return false
	}
	for _, c := range []byte(code) {
		if !isBase62(c) {
			return false
		}
	}
	return true
}

func isBase62(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
