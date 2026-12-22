package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const testRedisPassword = "redis-password-for-tests"

func validAddrEnv() map[string]string {
	return map[string]string{
		"LISTEN_ADDR":    ":8080",
		"ADMIN_ADDR":     "127.0.0.1:9090",
		"REDIS_ADDR":     "redis:6379",
		"UPSTREAM_URL":   "http://shortlink:8530",
		"REDIS_PASSWORD": testRedisPassword,
	}
}

func addrEnvWith(changes map[string]string) func(string) string {
	env := validAddrEnv()
	for k, v := range changes {
		env[k] = v
	}
	return fakeEnv(env)
}

func TestLoadAddresses(t *testing.T) {
	a, err := loadAddresses(fakeEnv(validAddrEnv()))
	if err != nil {
		t.Fatalf("loadAddresses: %v", err)
	}
	if a.Listen != ":8080" || a.Admin != "127.0.0.1:9090" || a.Redis != "redis:6379" {
		t.Errorf("addresses = %q, %q, %q", a.Listen, a.Admin, a.Redis)
	}
	if got := a.Upstream.String(); got != "http://shortlink:8530" {
		t.Errorf("Upstream = %q, want http://shortlink:8530", got)
	}
}

func TestLoadAddressesNeedsEverySetting(t *testing.T) {
	for name := range validAddrEnv() {
		t.Run(name, func(t *testing.T) {
			_, err := loadAddresses(addrEnvWith(map[string]string{name: ""}))
			if !errors.Is(err, ErrMissingSetting) || !strings.Contains(err.Error(), name) {
				t.Fatalf("error = %v, want %s %v", err, name, ErrMissingSetting)
			}
		})
	}
}

func TestLoadAddressesRefusesBadAddresses(t *testing.T) {
	bad := []string{"8080", ":0", ":65536", ":+80", ":-1", ":http", "host:", "[::1]", "a:b:c"}
	for _, name := range []string{"LISTEN_ADDR", "ADMIN_ADDR", "REDIS_ADDR"} {
		for _, v := range bad {
			_, err := loadAddresses(addrEnvWith(map[string]string{name: v}))
			if !errors.Is(err, ErrBadAddress) || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: error = %v, want %v", name, v, err, ErrBadAddress)
			}
		}
	}
}

func TestLoadAddressesAcceptsListenerForms(t *testing.T) {
	for _, v := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "127.0.0.1:8540", "localhost:8080"} {
		if _, err := loadAddresses(addrEnvWith(map[string]string{"LISTEN_ADDR": v})); err != nil {
			t.Errorf("LISTEN_ADDR=%q: %v", v, err)
		}
	}
}

func TestLoadAddressesRedisNeedsAHost(t *testing.T) {
	_, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_ADDR": ":6379"}))
	if !errors.Is(err, ErrBadAddress) {
		t.Fatalf("error = %v, want %v", err, ErrBadAddress)
	}
	for _, v := range []string{"127.0.0.1:6379", "[::1]:6379", "redis:6379"} {
		if _, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_ADDR": v})); err != nil {
			t.Errorf("REDIS_ADDR=%q: %v", v, err)
		}
	}
}

func TestLoadAddressesRefusesSharedPort(t *testing.T) {
	for _, admin := range []string{":8080", "127.0.0.1:8080", "127.0.0.1:08080"} {
		_, err := loadAddresses(addrEnvWith(map[string]string{"ADMIN_ADDR": admin}))
		if !errors.Is(err, ErrSamePort) {
			t.Errorf("ADMIN_ADDR=%q: error = %v, want %v", admin, err, ErrSamePort)
		}
	}
}

func TestLoadAddressesRefusesBadUpstream(t *testing.T) {
	bad := []string{
		"shortlink:8530",
		"ftp://shortlink",
		"http://",
		"http://:8530",
		"//shortlink:8530",
		"http:shortlink",
		"javascript:alert(1)",
		"http://shortlink/api",
		"http://shortlink/%2F",
		"http://shortlink?x=1",
		"http://shortlink?",
		"http://shortlink#top",
		"http://shortlink:0",
		"http://shortlink:65536",
		"http://user:pass@shortlink",
	}
	for _, v := range bad {
		_, err := loadAddresses(addrEnvWith(map[string]string{"UPSTREAM_URL": v}))
		if !errors.Is(err, ErrBadUpstream) {
			t.Errorf("UPSTREAM_URL=%q: error = %v, want %v", v, err, ErrBadUpstream)
		}
	}
}

func TestLoadAddressesAcceptsUpstreamForms(t *testing.T) {
	tests := map[string]string{
		"http://shortlink:8530":     "http://shortlink:8530",
		"http://shortlink:8530/":    "http://shortlink:8530",
		"https://shortlink.example": "https://shortlink.example",
		"HTTP://whoami":             "http://whoami",
		"http://[::1]:8530":         "http://[::1]:8530",
	}
	for in, want := range tests {
		a, err := loadAddresses(addrEnvWith(map[string]string{"UPSTREAM_URL": in}))
		if err != nil {
			t.Errorf("UPSTREAM_URL=%q: %v", in, err)
			continue
		}
		if got := a.Upstream.String(); got != want {
			t.Errorf("UPSTREAM_URL=%q gives %q, want %q", in, got, want)
		}
	}
}

func TestUpstreamErrorNeverShowsALogin(t *testing.T) {
	_, err := loadAddresses(addrEnvWith(map[string]string{"UPSTREAM_URL": "http://admin:hunter2-login@shortlink"}))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error = %v, want an error without the login", err)
	}
}

func TestLoadAddressesRefusesShortRedisPassword(t *testing.T) {
	for _, pw := range []string{"change-me", "fifteen-chars15"} {
		_, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD": pw}))
		if !errors.Is(err, ErrBadRedisPassword) {
			t.Fatalf("%d characters: error = %v, want %v", len(pw), err, ErrBadRedisPassword)
		}
		if strings.Contains(err.Error(), pw) {
			t.Errorf("error shows the password: %v", err)
		}
	}
	if _, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD": "sixteen-chars-16"})); err != nil {
		t.Errorf("16 characters: %v", err)
	}
}

func TestLoadAddressesReportsEveryProblem(t *testing.T) {
	_, err := loadAddresses(addrEnvWith(map[string]string{"LISTEN_ADDR": "8080", "UPSTREAM_URL": "ftp://x", "REDIS_PASSWORD": "short"}))
	for _, want := range []error{ErrBadAddress, ErrBadUpstream, ErrBadRedisPassword} {
		if !errors.Is(err, want) {
			t.Errorf("error %v does not include %v", err, want)
		}
	}
}

func TestAddressesNeverPrintTheRedisPassword(t *testing.T) {
	a, err := loadAddresses(fakeEnv(validAddrEnv()))
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{a, &a} {
			if out := fmt.Sprintf(format, v); strings.Contains(out, testRedisPassword) {
				t.Errorf("Sprintf(%q) shows the password", format)
			}
		}
	}
}

func TestRedisOptions(t *testing.T) {
	a, err := loadAddresses(fakeEnv(validAddrEnv()))
	if err != nil {
		t.Fatal(err)
	}
	opts := a.RedisOptions()
	if opts.Addr != "redis:6379" || opts.Password != testRedisPassword {
		t.Errorf("Addr %q, password set %v; want redis:6379 and the password", opts.Addr, opts.Password == testRedisPassword)
	}
	if !opts.ContextTimeoutEnabled {
		t.Error("ContextTimeoutEnabled is off, so redis_timeout wouldn't apply to network reads")
	}
}

func TestLoadListenAddresses(t *testing.T) {
	listen, admin, err := loadListenAddresses(fakeEnv(map[string]string{"LISTEN_ADDR": ":8080", "ADMIN_ADDR": "127.0.0.1:9090"}))
	if err != nil || listen != ":8080" || admin != "127.0.0.1:9090" {
		t.Errorf("got %q, %q, %v without the other settings", listen, admin, err)
	}
}

func TestLoadListenAddressesRefusesBadValues(t *testing.T) {
	for _, name := range []string{"LISTEN_ADDR", "ADMIN_ADDR"} {
		for v, want := range map[string]error{"": ErrMissingSetting, "8080": ErrBadAddress, ":0": ErrBadAddress} {
			_, _, err := loadListenAddresses(addrEnvWith(map[string]string{name: v}))
			if !errors.Is(err, want) || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: error = %v, want %v", name, v, err, want)
			}
		}
	}
}
