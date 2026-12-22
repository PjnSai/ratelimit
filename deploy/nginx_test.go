package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// directive is one NGINX setting with the blocks it sits in, for example
// "http server location /".
type directive struct {
	in   string
	name string
	args []string
}

func (d directive) String() string {
	return strings.TrimSpace(d.name + " " + strings.Join(d.args, " "))
}

var nginxToken = regexp.MustCompile(`#[^\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[{};]|(?:\\.|[^\s{};\\])+|\s+`)

// parseNginx reads just enough of NGINX's syntax for these files. Comments are
// dropped, so a commented-out setting doesn't count.
func parseNginx(t *testing.T, path string) []directive {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var (
		out    []directive
		blocks []string
		words  []string
	)
	for _, tok := range nginxToken.FindAllString(string(data), -1) {
		switch {
		case tok[0] == '#' || strings.TrimSpace(tok) == "":
		case tok == "{":
			blocks = append(blocks, strings.Join(words, " "))
			words = nil
		case tok == "}":
			if len(blocks) == 0 || len(words) > 0 {
				t.Fatalf("%s: unexpected } after %q", path, words)
			}
			blocks = blocks[:len(blocks)-1]
		case tok == ";":
			if len(words) == 0 {
				t.Fatalf("%s: empty setting", path)
			}
			out = append(out, directive{strings.Join(blocks, " "), words[0], words[1:]})
			words = nil
		default:
			if tok[0] == '"' || tok[0] == '\'' {
				tok = tok[1 : len(tok)-1]
			}
			words = append(words, tok)
		}
	}
	if len(blocks) > 0 || len(words) > 0 {
		t.Fatalf("%s: ends inside %q %q", path, blocks, words)
	}
	return out
}

const (
	inProxy    = "http server location /"
	inServer   = "http server"
	inUpstream = "http upstream limiters"
)

func nginxConf(t *testing.T) []directive {
	t.Helper()
	return parseNginx(t, "nginx/nginx.conf")
}

// all returns every setting with this name, wherever it is.
func all(conf []directive, name string) []directive {
	var out []directive
	for _, d := range conf {
		if d.name == name {
			out = append(out, d)
		}
	}
	return out
}

// only returns the arguments of a setting that must appear once in the whole
// file, in the given block. A second one elsewhere could override it.
func only(t *testing.T, conf []directive, in, name string) []string {
	t.Helper()
	found := all(conf, name)
	if len(found) != 1 || found[0].in != in {
		t.Fatalf("%s: found %d (%+v), want one in %q", name, len(found), found, in)
	}
	return found[0].args
}

func duration(t *testing.T, conf []directive, in, name string) time.Duration {
	t.Helper()
	args := only(t, conf, in, name)
	d, err := time.ParseDuration(args[0])
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return d
}

type rules struct {
	Defaults struct {
		MaxBodyBytes int `yaml:"max_body_bytes"`
		Server       struct {
			IdleTimeout time.Duration `yaml:"idle_timeout"`
		} `yaml:"server"`
		Upstream struct {
			DialTimeout           time.Duration `yaml:"dial_timeout"`
			ResponseHeaderTimeout time.Duration `yaml:"response_header_timeout"`
		} `yaml:"upstream"`
	} `yaml:"defaults"`
}

// SPEC 6.3, protection 1.
func TestNginxReplacesForwardedFor(t *testing.T) {
	var got []string
	for _, d := range all(nginxConf(t), "proxy_set_header") {
		if strings.EqualFold(d.args[0], "X-Forwarded-For") {
			got = append(got, d.in+": "+d.String())
		}
	}
	want := []string{inProxy + ": proxy_set_header X-Forwarded-For $remote_addr"}
	if !slices.Equal(got, want) {
		t.Errorf("X-Forwarded-For is set by %q, want %q", got, want)
	}
}

// With a path on proxy_pass NGINX would send a cleaned-up one, and the limiter
// couldn't refuse disguised paths (SPEC 6.4).
func TestNginxPassesThePathUnchanged(t *testing.T) {
	conf := nginxConf(t)
	if got := only(t, conf, inProxy, "proxy_pass"); !slices.Equal(got, []string{"http://limiters"}) {
		t.Errorf("proxy_pass %q, want http://limiters with no path", got)
	}
	if got := all(conf, "rewrite"); len(got) > 0 {
		t.Errorf("rewrite rules change the path: %v", got)
	}
}

// ADR-38. The allowed variables are listed, so a new field has to be looked at
// here before it can be logged.
func TestNginxLogHoldsNoClientDetails(t *testing.T) {
	conf := nginxConf(t)
	if got := only(t, conf, "http", "access_log"); !slices.Equal(got, []string{"/dev/stdout", "requests"}) {
		t.Errorf("access_log %q", got)
	}
	format := only(t, conf, "http", "log_format")
	if len(format) < 3 || format[0] != "requests" || format[1] != "escape=json" {
		t.Fatalf("log_format starts with %q, want requests escape=json", format[:min(2, len(format))])
	}
	allowed := []string{"$time_iso8601", "$status", "$request_time", "$request_type",
		"$upstream_addr", "$upstream_status", "$request_id", "$logged_ip"}
	for _, v := range regexp.MustCompile(`\$\{?\w+\}?`).FindAllString(strings.Join(format[2:], ""), -1) {
		if !slices.Contains(allowed, v) {
			t.Errorf("the log includes %s", v)
		}
	}
}

// The log's request type may only be one of these words, never part of the
// path.
func TestNginxRequestTypeIsAFixedWord(t *testing.T) {
	var kinds []string
	for _, d := range nginxConf(t) {
		if strings.HasSuffix(d.in, " $request_type") {
			kinds = append(kinds, d.args...)
		}
	}
	slices.Sort(kinds)
	if want := []string{"admin", "create", "manage", "other", "redirect"}; !slices.Equal(kinds, want) {
		t.Errorf("request types = %q, want %q", kinds, want)
	}
}

// NGINX's lower error levels quote the client's IP and the full path.
func TestNginxErrorLogIsStartupOnly(t *testing.T) {
	if got := only(t, nginxConf(t), "", "error_log"); !slices.Equal(got, []string{"stderr", "emerg"}) {
		t.Errorf("error_log %q, want stderr emerg", got)
	}
}

func TestLogIPFiles(t *testing.T) {
	want := map[string][]string{
		"nginx/log-ip-off.conf":     {"default "},
		"nginx/log-ip-refused.conf": {"default ", "429 $remote_addr"},
	}
	files, err := filepath.Glob("nginx/log-ip-*.conf")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(want) {
		t.Errorf("found %q, want only off and refused", files)
	}
	for path, lines := range want {
		var got []string
		for _, d := range parseNginx(t, path) {
			if d.in != "map $status $logged_ip" {
				t.Errorf("%s: %q is outside the map", path, d)
			}
			got = append(got, d.name+" "+strings.Join(d.args, " "))
		}
		if !slices.Equal(got, lines) {
			t.Errorf("%s: %q, want %q", path, got, lines)
		}
	}
}

// ADR-40: a 502 from the limiter means the upstream is down, so trying the
// other instance would only spend a second token.
func TestNginxRetriesOnlyUnreachableInstances(t *testing.T) {
	conf := nginxConf(t)
	if got := only(t, conf, inProxy, "proxy_next_upstream"); !slices.Equal(got, []string{"error", "timeout"}) {
		t.Errorf("proxy_next_upstream %q, want error timeout", got)
	}
	if got := only(t, conf, inProxy, "proxy_next_upstream_tries"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("proxy_next_upstream_tries %q, want 2", got)
	}
}

func TestNginxSharesRequestsBetweenBothInstances(t *testing.T) {
	conf := nginxConf(t)
	var got []string
	for _, d := range all(conf, "server") {
		got = append(got, d.in+": "+d.String())
	}
	var want []string
	for i := 1; i <= 2; i++ {
		want = append(want, fmt.Sprintf("%s: server ratelimit-%d:8080 resolve max_fails=1 fail_timeout=5s", inUpstream, i))
	}
	if !slices.Equal(got, want) {
		t.Errorf("servers = %q, want %q", got, want)
	}
	// resolve does nothing useful without a short valid time: Docker's own
	// answers are good for 10 minutes.
	if got := only(t, conf, "http", "resolver"); !slices.Contains(got, "valid=5s") {
		t.Errorf("resolver %q, want valid=5s", got)
	}
}

func TestNginxLimitsMatchTheRulesFile(t *testing.T) {
	var r rules
	loadYAML(t, "../config/rules.yaml", &r)
	conf := nginxConf(t)

	want := fmt.Sprintf("%dk", r.Defaults.MaxBodyBytes/1024)
	for _, name := range []string{"client_max_body_size", "client_body_buffer_size"} {
		if got := only(t, conf, inServer, name); got[0] != want {
			t.Errorf("%s %s, want %s like max_body_bytes", name, got[0], want)
		}
	}
	// The limiter has to give up first, so the client gets its 504.
	if got := duration(t, conf, inProxy, "proxy_read_timeout"); got <= r.Defaults.Upstream.DialTimeout+r.Defaults.Upstream.ResponseHeaderTimeout {
		t.Errorf("proxy_read_timeout %v isn't longer than dial_timeout %v plus response_header_timeout %v",
			got, r.Defaults.Upstream.DialTimeout, r.Defaults.Upstream.ResponseHeaderTimeout)
	}
	// SPEC 6.6: a stuck instance holds a request this long, so it stays short.
	if got := duration(t, conf, inProxy, "proxy_read_timeout"); got > 6*time.Second {
		t.Errorf("proxy_read_timeout %v, want at most 6s", got)
	}
	for _, d := range all(conf, "keepalive_timeout") {
		if d.in != inUpstream {
			continue
		}
		got, err := time.ParseDuration(d.args[0])
		if err != nil || got >= r.Defaults.Server.IdleTimeout {
			t.Errorf("upstream keepalive_timeout %v (%v), want less than idle_timeout %v", got, err, r.Defaults.Server.IdleTimeout)
		}
		return
	}
	t.Error("the upstream block has no keepalive_timeout")
}

// Slow clients are cut off here, before they reach the limiter.
func TestNginxCutsOffSlowClients(t *testing.T) {
	conf := nginxConf(t)
	for _, name := range []string{"client_header_timeout", "client_body_timeout", "send_timeout"} {
		if got := duration(t, conf, inServer, name); got <= 0 || got > 10*time.Second {
			t.Errorf("%s = %v, want up to 10s", name, got)
		}
	}
}

// SPEC 6.2: NGINX's own errors look like the limiter's and don't show its
// version.
func TestNginxErrorsUseTheLimitersBodies(t *testing.T) {
	conf := nginxConf(t)
	if got := only(t, conf, "http", "server_tokens"); got[0] != "off" {
		t.Errorf("server_tokens %s, want off", got[0])
	}
	bodies := map[string]string{}
	for _, d := range conf {
		if d.in == "http map $status $error_body" {
			bodies[d.name] = strings.Join(d.args, " ")
		}
	}
	for status, want := range map[string]string{
		"default": `{"error":"bad_request"}\n`,
		"404":     `{"error":"not_found"}\n`,
		"413":     `{"error":"too_large"}\n`,
		"500":     `{"error":"unavailable"}\n`,
		"502":     `{"error":"bad_gateway"}\n`,
		"504":     `{"error":"gateway_timeout"}\n`,
	} {
		if bodies[status] != want {
			t.Errorf("body for %s = %q, want %q", status, bodies[status], want)
		}
	}

	handled := map[string]string{}
	for _, d := range all(conf, "error_page") {
		target := d.args[len(d.args)-1]
		for _, status := range d.args[:len(d.args)-1] {
			handled[status] = target
		}
	}
	for _, status := range []string{"400", "404", "405", "413", "414", "494", "500", "501", "502", "504", "505"} {
		if handled[status] == "" {
			t.Errorf("%s gets NGINX's own HTML page", status)
		}
	}
	for _, target := range []string{"@error", "= /nginx-error"} {
		in := inServer + " location " + target
		var got []string
		for _, d := range conf {
			if d.in == in {
				got = append(got, d.String())
			}
		}
		for _, want := range []string{
			"default_type application/json",
			"add_header X-Content-Type-Options nosniff always",
			"add_header Cache-Control no-store always",
			"return 200 $error_body",
		} {
			if !slices.Contains(got, want) {
				t.Errorf("location %s has no %q", target, want)
			}
		}
	}
	// On, this would replace the limiter's 429 and 503 bodies.
	if got := all(conf, "proxy_intercept_errors"); len(got) > 0 {
		t.Errorf("found %v", got)
	}
}

// Request bodies can hold login details, so they stay in memory.
func TestNginxWritesOnlyToTmp(t *testing.T) {
	conf := nginxConf(t)
	for in, names := range map[string][]string{
		"":     {"pid"},
		"http": {"client_body_temp_path", "proxy_temp_path", "fastcgi_temp_path", "uwsgi_temp_path", "scgi_temp_path"},
	} {
		for _, name := range names {
			if got := only(t, conf, in, name); !strings.HasPrefix(got[0], "/tmp/") {
				t.Errorf("%s %s, want somewhere under /tmp", name, got[0])
			}
		}
	}
	if got := only(t, conf, inProxy, "proxy_max_temp_file_size"); got[0] != "0" {
		t.Errorf("proxy_max_temp_file_size %s, want 0", got[0])
	}
}
