// Package identity works out which client a request came from and turns that
// into a key that doesn't contain the IP address.
package identity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"net/netip"
	"strings"
)

// MinSecretBytes is the shortest HMAC secret accepted. It matches the size of
// the SHA-256 output, so the secret is never the weak point.
const MinSecretBytes = 32

var (
	ErrNoClientIP = errors.New("client IP missing or invalid")
	ErrBadHops    = errors.New("trusted hops must be 0 or 1")
	ErrBadSecret  = fmt.Errorf("must be at least %d random bytes written as hex", MinSecretBytes)
)

// ClientIP returns the caller's address. With hops 0 it's the connection's
// own address. With hops 1 one proxy (NGINX) sits in front, and the caller is
// the rightmost X-Forwarded-For entry because that's the one NGINX wrote.
// Anything further left came from the client and is ignored.
func ClientIP(r *http.Request, hops int) (netip.Addr, error) {
	switch hops {
	case 0:
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return netip.Addr{}, ErrNoClientIP
		}
		return ap.Addr().WithZone("").Unmap(), nil
	case 1:
		return lastForwardedFor(r.Header.Values("X-Forwarded-For"))
	default:
		return netip.Addr{}, ErrBadHops
	}
}

// lastForwardedFor takes the rightmost entry across every X-Forwarded-For
// line. If that entry isn't a plain IP the request is refused rather than
// falling back to an entry further left, which the client could have written.
func lastForwardedFor(lines []string) (netip.Addr, error) {
	if len(lines) == 0 {
		return netip.Addr{}, ErrNoClientIP
	}
	last := lines[len(lines)-1]
	if i := strings.LastIndexByte(last, ','); i >= 0 {
		last = last[i+1:]
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(last))
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, ErrNoClientIP
	}
	return addr.Unmap(), nil
}

// group gives every address that should share a bucket the same string: an
// IPv4 address on its own, or the /64 an IPv6 address is in, because one home
// or server is normally given a whole /64 and could otherwise rotate through it.
func group(addr netip.Addr) string {
	addr = addr.WithZone("").Unmap()
	if addr.Is4() {
		return addr.String()
	}
	p, _ := addr.Prefix(64) // can't fail: 64 bits is in range for IPv6
	return p.String()
}

// Hasher turns a client address into the 32 hex characters used in Redis
// keys (SPEC 6.1). Only the HMAC leaves this package, never the address.
type Hasher struct {
	// The secret is only held inside this function, so printing or logging a
	// Hasher can't show it.
	newMAC func() hash.Hash
}

// NewHasher takes the secret as hex, the form it has in the env file.
func NewHasher(hexSecret string) (*Hasher, error) {
	secret, err := hex.DecodeString(hexSecret)
	// The decode error quotes the bad character, which is part of the
	// secret, so it isn't passed on.
	if err != nil || len(secret) < MinSecretBytes {
		return nil, ErrBadSecret
	}
	return &Hasher{newMAC: func() hash.Hash { return hmac.New(sha256.New, secret) }}, nil
}

// Key returns the first 128 bits of HMAC-SHA256 over the address's group,
// as lowercase hex.
func (h *Hasher) Key(addr netip.Addr) (string, error) {
	if !addr.IsValid() {
		return "", ErrNoClientIP
	}
	mac := h.newMAC()
	mac.Write([]byte(group(addr)))
	return hex.EncodeToString(mac.Sum(nil)[:16]), nil
}
