package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// minRedisPasswordLen keeps a short, guessable password off Redis. Redis isn't
// published, so this is a second guard behind the network.
const minRedisPasswordLen = 16

var (
	ErrMissingSetting   = errors.New("is required")
	ErrBadAddress       = errors.New("must be host:port with a port from 1 to 65535")
	ErrBadUpstream      = errors.New("must be an http or https URL with a host and no path, query, fragment or login")
	ErrSamePort         = errors.New("LISTEN_ADDR and ADMIN_ADDR must use different ports")
	ErrBadRedisPassword = fmt.Errorf("must be at least %d characters", minRedisPasswordLen)
)

// Addresses says where the proxy listens and what it talks to. These come from
// environment variables because they differ between a PC and Docker, while the
// limits in the rules file don't. None has a default: a wrong guess would send
// traffic somewhere unexpected without any error.
type Addresses struct {
	Listen   string
	Admin    string
	Redis    string
	Upstream *url.URL
	// The password is only held inside this function, so printing Addresses
	// can't show it.
	redisPassword func() string
}

func LoadAddresses() (Addresses, error) {
	return loadAddresses(os.Getenv)
}

func loadAddresses(getenv func(string) string) (Addresses, error) {
	var errs []error
	get := func(name string) string {
		v := getenv(name)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s %w", name, ErrMissingSetting))
		}
		return v
	}
	a := Addresses{
		Listen: get("LISTEN_ADDR"),
		Admin:  get("ADMIN_ADDR"),
		Redis:  get("REDIS_ADDR"),
	}
	rawUpstream := get("UPSTREAM_URL")
	password, err := secret(getenv, "REDIS_PASSWORD")
	switch {
	case err != nil:
		errs = append(errs, err)
	case password == "":
		errs = append(errs, fmt.Errorf("REDIS_PASSWORD %w", ErrMissingSetting))
	}
	if len(errs) > 0 {
		return Addresses{}, errors.Join(errs...)
	}

	listenPort, err := checkAddr(a.Listen, false)
	if err != nil {
		errs = append(errs, fmt.Errorf("LISTEN_ADDR %q %w", a.Listen, err))
	}
	adminPort, err := checkAddr(a.Admin, false)
	if err != nil {
		errs = append(errs, fmt.Errorf("ADMIN_ADDR %q %w", a.Admin, err))
	}
	if listenPort != 0 && listenPort == adminPort {
		errs = append(errs, ErrSamePort)
	}
	if _, err := checkAddr(a.Redis, true); err != nil {
		errs = append(errs, fmt.Errorf("REDIS_ADDR %q %w", a.Redis, err))
	}
	// The value isn't quoted back because it could hold a login.
	if a.Upstream, err = parseUpstream(rawUpstream); err != nil {
		errs = append(errs, fmt.Errorf("UPSTREAM_URL %w", err))
	}
	if len(password) < minRedisPasswordLen {
		errs = append(errs, fmt.Errorf("REDIS_PASSWORD %w", ErrBadRedisPassword))
	}
	if err := errors.Join(errs...); err != nil {
		return Addresses{}, err
	}
	a.redisPassword = func() string { return password }
	return a, nil
}

// LoadListenAddresses reads LISTEN_ADDR and ADMIN_ADDR on their own, for the
// health command, which shouldn't need Redis or any secret.
func LoadListenAddresses() (listen, admin string, err error) {
	return loadListenAddresses(os.Getenv)
}

func loadListenAddresses(getenv func(string) string) (listen, admin string, err error) {
	var errs []error
	get := func(name string) string {
		v := getenv(name)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s %w", name, ErrMissingSetting))
		} else if _, err := checkAddr(v, false); err != nil {
			errs = append(errs, fmt.Errorf("%s %q %w", name, v, err))
		}
		return v
	}
	listen, admin = get("LISTEN_ADDR"), get("ADMIN_ADDR")
	if err := errors.Join(errs...); err != nil {
		return "", "", err
	}
	return listen, admin, nil
}

// RedisOptions are the go-redis settings for REDIS_ADDR and REDIS_PASSWORD
// (or REDIS_PASSWORD_FILE).
func (a Addresses) RedisOptions() *redis.Options {
	return &redis.Options{
		Addr:     a.Redis,
		Password: a.redisPassword(),
		// Without this go-redis ignores the context's deadline on network
		// reads and writes, so a stalled Redis would hold each request for
		// go-redis's 3s default instead of redis_timeout.
		ContextTimeoutEnabled: true,
	}
}

// checkAddr checks host:port and returns the port. An empty host means every
// interface, which is fine to listen on but not to connect to.
func checkAddr(addr string, needHost bool) (uint64, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (needHost && host == "") {
		return 0, ErrBadAddress
	}
	// ParseUint, unlike Atoi, refuses signs such as "+80".
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return 0, ErrBadAddress
	}
	return n, nil
}

// parseUpstream only accepts a bare http or https origin. A path or query
// would change every forwarded request, and a login would be sent to
// shortlink with each one.
func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, ErrBadUpstream
	}
	if p := u.EscapedPath(); p != "" && p != "/" {
		return nil, ErrBadUpstream
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, ErrBadUpstream
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return nil, ErrBadUpstream
		}
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}
