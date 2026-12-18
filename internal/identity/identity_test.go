package identity

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strings"
	"testing"
)

// Bytes 0x00 to 0x1f. The expected keys in TestKeyKnownValues were worked out
// separately with Python's hmac module.
const testSecret = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func newRequest(remoteAddr string, forwardedFor ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = remoteAddr
	for _, v := range forwardedFor {
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

func newHasher(t *testing.T, secret string) *Hasher {
	t.Helper()
	h, err := NewHasher(secret)
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	return h
}

func key(t *testing.T, h *Hasher, ip string) string {
	t.Helper()
	k, err := h.Key(netip.MustParseAddr(ip))
	if err != nil {
		t.Fatalf("Key(%s): %v", ip, err)
	}
	return k
}

func TestClientIPHopsZeroUsesTheConnection(t *testing.T) {
	tests := []struct {
		remote string
		want   string
	}{
		{"203.0.113.7:5000", "203.0.113.7"},
		{"[2001:db8::1]:5000", "2001:db8::1"},
		{"[::ffff:203.0.113.7]:5000", "203.0.113.7"},
		{"[fe80::1%eth0]:5000", "fe80::1"},
	}
	for _, tt := range tests {
		t.Run(tt.remote, func(t *testing.T) {
			// A forwarded header must be ignored when no proxy is trusted.
			got, err := ClientIP(newRequest(tt.remote, "198.51.100.9"), 0)
			if err != nil {
				t.Fatalf("ClientIP: %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestClientIPHopsZeroRefusesBadRemoteAddr(t *testing.T) {
	for _, remote := range []string{"", "nonsense", "203.0.113.7", "203.0.113.7:"} {
		if _, err := ClientIP(newRequest(remote), 0); !errors.Is(err, ErrNoClientIP) {
			t.Errorf("RemoteAddr %q: error = %v, want %v", remote, err, ErrNoClientIP)
		}
	}
}

func TestClientIPHopsOneTakesTheRightmostEntry(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		{"single entry", []string{"203.0.113.7"}, "203.0.113.7"},
		{"spoofed entry on the left", []string{"1.1.1.1, 203.0.113.7"}, "203.0.113.7"},
		{"several spoofed entries", []string{"10.0.0.1,1.1.1.1 ,  203.0.113.7"}, "203.0.113.7"},
		{"spoofed header line before NGINX's", []string{"1.1.1.1", "9.9.9.9, 203.0.113.7"}, "203.0.113.7"},
		{"IPv6", []string{"2001:db8::1"}, "2001:db8::1"},
		{"IPv4-mapped IPv6", []string{"::ffff:203.0.113.7"}, "203.0.113.7"},
		{"padding around the entry", []string{"  203.0.113.7  "}, "203.0.113.7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The connection address belongs to NGINX and must not be used.
			got, err := ClientIP(newRequest("172.18.0.5:40000", tt.lines...), 1)
			if err != nil {
				t.Fatalf("ClientIP: %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestClientIPHopsOneRefusesMissingOrBadHeader(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
	}{
		{"no header", nil},
		{"empty value", []string{""}},
		{"word", []string{"unknown"}},
		{"with a port", []string{"203.0.113.7:80"}},
		{"IPv6 in brackets", []string{"[2001:db8::1]"}},
		{"IPv6 with a zone", []string{"fe80::1%eth0"}},
		{"trailing comma", []string{"203.0.113.7,"}},
		{"leading zero", []string{"203.0.113.07"}},
		{"valid entry left of a bad one", []string{"203.0.113.7, garbage"}},
		{"valid line before a bad one", []string{"203.0.113.7", "garbage"}},
		{"CIDR", []string{"203.0.113.0/24"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ClientIP(newRequest("172.18.0.5:40000", tt.lines...), 1)
			if !errors.Is(err, ErrNoClientIP) {
				t.Errorf("error = %v, want %v", err, ErrNoClientIP)
			}
		})
	}
}

func TestClientIPRefusesUnsupportedHops(t *testing.T) {
	for _, hops := range []int{-1, 2} {
		if _, err := ClientIP(newRequest("203.0.113.7:5000", "203.0.113.7"), hops); !errors.Is(err, ErrBadHops) {
			t.Errorf("hops %d: error = %v, want %v", hops, err, ErrBadHops)
		}
	}
}

func TestGroup(t *testing.T) {
	tests := []struct{ ip, want string }{
		{"203.0.113.7", "203.0.113.7"},
		{"::ffff:203.0.113.7", "203.0.113.7"},
		{"2001:db8:1:2:aaaa:bbbb:cccc:dddd", "2001:db8:1:2::/64"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"fe80::1%eth0", "fe80::/64"},
	}
	for _, tt := range tests {
		if got := group(netip.MustParseAddr(tt.ip)); got != tt.want {
			t.Errorf("group(%s) = %s, want %s", tt.ip, got, tt.want)
		}
	}
}

func TestKeyKnownValues(t *testing.T) {
	h := newHasher(t, testSecret)
	tests := []struct{ ip, want string }{
		{"203.0.113.7", "9df8158b5794e6e827f0d42e6fcc4669"},
		{"2001:db8:1:2::1", "eff9a80eae6b1c15f5a7e6c5ecd2435f"},
	}
	for _, tt := range tests {
		if got := key(t, h, tt.ip); got != tt.want {
			t.Errorf("Key(%s) = %s, want %s", tt.ip, got, tt.want)
		}
	}
}

func TestKeyIsHexOnly(t *testing.T) {
	h := newHasher(t, testSecret)
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, ip := range []string{"203.0.113.7", "2001:db8::1", "::ffff:198.51.100.1", "0.0.0.0", "::"} {
		k := key(t, h, ip)
		if !hex32.MatchString(k) {
			t.Errorf("Key(%s) = %q, want 32 lowercase hex characters", ip, k)
		}
		if strings.Contains(k, ip) {
			t.Errorf("Key(%s) = %q contains the address", ip, k)
		}
	}
}

func TestKeyGroupsIPv6By64(t *testing.T) {
	h := newHasher(t, testSecret)
	a := key(t, h, "2001:db8:1:2::1")
	if b := key(t, h, "2001:db8:1:2:ffff:ffff:ffff:ffff"); a != b {
		t.Errorf("same /64 gave different keys: %s and %s", a, b)
	}
	if c := key(t, h, "2001:db8:1:3::1"); a == c {
		t.Errorf("neighbouring /64s share key %s", a)
	}
}

func TestKeySeparatesIPv4Addresses(t *testing.T) {
	h := newHasher(t, testSecret)
	if a, b := key(t, h, "203.0.113.7"), key(t, h, "203.0.113.8"); a == b {
		t.Errorf("neighbouring IPv4 addresses share key %s", a)
	}
}

func TestKeyTreatsIPv4MappedAsIPv4(t *testing.T) {
	h := newHasher(t, testSecret)
	if a, b := key(t, h, "203.0.113.7"), key(t, h, "::ffff:203.0.113.7"); a != b {
		t.Errorf("IPv4 %s and IPv4-mapped %s differ", a, b)
	}
}

func TestKeyChangesWithTheSecret(t *testing.T) {
	other := strings.Repeat("ab", MinSecretBytes)
	a := key(t, newHasher(t, testSecret), "203.0.113.7")
	if b := key(t, newHasher(t, other), "203.0.113.7"); a == b {
		t.Errorf("two secrets gave the same key %s", a)
	}
}

func TestKeyRefusesZeroAddress(t *testing.T) {
	if _, err := newHasher(t, testSecret).Key(netip.Addr{}); !errors.Is(err, ErrNoClientIP) {
		t.Errorf("error = %v, want %v", err, ErrNoClientIP)
	}
}

func TestNewHasherAcceptsLongerAndUppercaseSecrets(t *testing.T) {
	for _, s := range []string{strings.ToUpper(testSecret), testSecret + "ff"} {
		if _, err := NewHasher(s); err != nil {
			t.Errorf("NewHasher(%d hex chars): %v", len(s), err)
		}
	}
}

func TestNewHasherRefusesWeakOrMalformedSecrets(t *testing.T) {
	tests := []struct{ name, secret string }{
		{"empty", ""},
		{"env file placeholder", "change-me"},
		{"31 bytes", testSecret[:62]},
		{"odd length", testSecret + "f"},
		{"not hex", "g" + testSecret[1:]},
		{"spaces", " " + testSecret},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewHasher(tt.secret)
			if !errors.Is(err, ErrBadSecret) {
				t.Fatalf("error = %v, want %v", err, ErrBadSecret)
			}
			// hex's own error would quote the bad character, which is part
			// of the secret.
			if strings.Contains(err.Error(), "'") || (tt.secret != "" && strings.Contains(err.Error(), tt.secret)) {
				t.Errorf("error %q shows part of the secret", err)
			}
		})
	}
}

func TestHasherNeverPrintsTheSecret(t *testing.T) {
	secret := strings.Repeat("ab", MinSecretBytes) // 0xab is 171
	h := newHasher(t, secret)
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%x"} {
		for _, v := range []any{h, *h} {
			out := fmt.Sprintf(format, v)
			if strings.Contains(out, secret) || strings.Contains(out, "171 171") || strings.Contains(out, "\xab\xab") {
				t.Errorf("Sprintf(%q) = %q shows the secret", format, out)
			}
		}
	}
}
