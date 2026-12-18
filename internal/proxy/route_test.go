package proxy

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/PjnSai/ratelimit/internal/config"
)

// requestURL parses a request target the way Go's server does, so raw and
// decoded paths are set exactly as they would be for a real request.
func requestURL(t *testing.T, target string) *url.URL {
	t.Helper()
	u, err := url.ParseRequestURI(target)
	if err != nil {
		t.Fatalf("ParseRequestURI(%q): %v", target, err)
	}
	return u
}

var allMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

var ruleTests = []struct {
	method, target, want string
}{
	{"POST", "/api/v1/admin/login", config.RuleAdminLogin},
	{"POST", "/api/v1/admin/log%69n", config.RuleAdminLogin},
	{"POST", "/api/v1/admin/login?next=/", config.RuleAdminLogin},
	{"GET", "/api/v1/admin/login", config.RuleAdmin},
	{"POST", "/api/v1/admin/login/", config.RuleAdmin},
	{"POST", "/api/v1/admin/login/extra", config.RuleAdmin},
	{"GET", "/api/v1/admin", config.RuleAdmin},
	{"GET", "/api/v1/admin/", config.RuleAdmin},
	{"GET", "/api/v1/admin/links", config.RuleAdmin},
	{"DELETE", "/api/v1/admin/links/aZ09bcd", config.RuleAdmin},
	{"POST", "/api/v1/admin/logout", config.RuleAdmin},
	{"POST", "/api/v1/links", config.RuleCreate},
	{"GET", "/api/v1/links", config.RuleDefault},
	{"POST", "/api/v1/links/", config.RuleDefault},
	{"POST", "/api/v1/links/aZ09bcd", config.RuleDefault},
	{"GET", "/api/v1/manage", config.RuleManage},
	{"GET", "/api/v1/manage/aZ09bcd", config.RuleManage},
	{"PATCH", "/api/v1/manage/aZ09bcd", config.RuleManage},
	{"DELETE", "/api/v1/manage/aZ09bcd", config.RuleManage},
	{"GET", "/aZ09bcd", config.RuleRedirect},
	{"HEAD", "/aZ09bcd", config.RuleRedirect},
	{"GET", "/aZ09bcd?utm=x", config.RuleRedirect},
	{"GET", "/aZ09bc%64", config.RuleRedirect},
	{"GET", "/privacy", config.RuleRedirect}, // 7 letters, see SPEC 7 notes
	{"POST", "/aZ09bcd", config.RuleDefault},
	{"DELETE", "/aZ09bcd", config.RuleDefault},
	{"GET", "/aZ09bc", config.RuleDefault},
	{"GET", "/aZ09bcde", config.RuleDefault},
	{"GET", "/aZ09bcd/", config.RuleDefault},
	{"GET", "/aZ0-bcd", config.RuleDefault},
	{"GET", "/aZ0%C3%A9cd", config.RuleDefault},
	{"GET", "/", config.RuleDefault},
	{"GET", "/api/v1/administrator", config.RuleDefault},
	{"GET", "/api/v1/manager", config.RuleDefault},
	{"POST", "/api/v1/linksx", config.RuleDefault},
	{"GET", "/API/v1/admin", config.RuleDefault},
	{"post", "/api/v1/admin/login", config.RuleAdmin},
	{"GET", "/api/v1/admin/a.b", config.RuleAdmin},
	{"GET", "/...", config.RuleDefault},
	{"GET", "/.well-known/security.txt", config.RuleDefault},
	{"GET", "/metricsx", config.RuleDefault},
}

func TestRouteMatchesRules(t *testing.T) {
	for _, tt := range ruleTests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			got, err := Route(tt.method, requestURL(t, tt.target))
			if err != nil {
				t.Fatalf("Route: %v", err)
			}
			if got != tt.want {
				t.Errorf("rule = %q, want %q", got, tt.want)
			}
		})
	}
}

// Every rule the config accepts must be reachable, and Route must never
// return a name the config doesn't know.
func TestRouteCoversEveryKnownRule(t *testing.T) {
	seen := map[string]bool{}
	for _, tt := range ruleTests {
		got, err := Route(tt.method, requestURL(t, tt.target))
		if err != nil {
			t.Fatalf("%s %s: %v", tt.method, tt.target, err)
		}
		seen[got] = true
	}
	known := config.KnownRules()
	for _, name := range known {
		if !seen[name] {
			t.Errorf("no request in the table reaches rule %q", name)
		}
	}
	for name := range seen {
		if !slices.Contains(known, name) {
			t.Errorf("Route returned %q, which the config doesn't know", name)
		}
	}
}

func TestRouteRefusesUncleanPaths(t *testing.T) {
	targets := []string{
		"//",
		"//aZ09bcd",
		"/api/v1//admin/login",
		"/api/v1/admin/login//",
		"/api/v1/admin/./login",
		"/api/v1/x/../admin/login",
		"/api/v1/admin/login/.",
		"/api/v1/admin/login/..",
		"/.",
		"/..",
		"/api/v1/%2e%2e/admin/login",
		"/api/v1/%2E/admin/login",
		"/api/v1/admin/%2e/login",
		"/api/v1%2Fadmin/login",
		"/api/v1%2fadmin/login",
		"/api/v1/admin%2flogin",
		"/%2F",
		"*",
	}
	for _, target := range targets {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
			t.Run(method+" "+target, func(t *testing.T) {
				rule, err := Route(method, requestURL(t, target))
				if !errors.Is(err, ErrUncleanPath) {
					t.Errorf("rule %q, error %v, want %v", rule, err, ErrUncleanPath)
				}
			})
		}
	}
}

func TestRouteRefusesEmptyPath(t *testing.T) {
	if _, err := Route(http.MethodGet, &url.URL{}); !errors.Is(err, ErrUncleanPath) {
		t.Errorf("error = %v, want %v", err, ErrUncleanPath)
	}
}

func TestRouteBlocksOpsPathsForEveryMethod(t *testing.T) {
	targets := []string{
		"/metrics", "/healthz", "/readyz",
		"/metrics/", "/healthz/live", "/readyz?full=1",
		"/metr%69cs", "/heal%74hz",
	}
	for _, target := range targets {
		for _, method := range allMethods {
			t.Run(method+" "+target, func(t *testing.T) {
				rule, err := Route(method, requestURL(t, target))
				if !errors.Is(err, ErrOpsPath) {
					t.Errorf("rule %q, error %v, want %v", rule, err, ErrOpsPath)
				}
			})
		}
	}
}

// The clean-path check runs before the ops block, so a disguised ops path
// gets a 400, not a 404 or a forward.
func TestRouteChecksPathBeforeOpsBlock(t *testing.T) {
	if _, err := Route(http.MethodGet, requestURL(t, "/x/../metrics")); !errors.Is(err, ErrUncleanPath) {
		t.Errorf("error = %v, want %v", err, ErrUncleanPath)
	}
}
