// Package deploy checks docker-compose.yml and the NGINX config against the
// spec, so an edit that weakens one of them fails without starting the stack.
package deploy

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

type service struct {
	Image       string            `yaml:"image"`
	User        string            `yaml:"user"`
	Entrypoint  []string          `yaml:"entrypoint"`
	Environment map[string]string `yaml:"environment"`
	Networks    []string          `yaml:"networks"`
	Ports       []string          `yaml:"ports"`
	ReadOnly    bool              `yaml:"read_only"`
	CapAdd      []string          `yaml:"cap_add"`
	CapDrop     []string          `yaml:"cap_drop"`
	SecurityOpt []string          `yaml:"security_opt"`
	Privileged  bool              `yaml:"privileged"`
	StopGrace   time.Duration     `yaml:"stop_grace_period"`
	Volumes     []yaml.Node       `yaml:"volumes"`
	DependsOn   map[string]struct {
		Condition string `yaml:"condition"`
	} `yaml:"depends_on"`
	Healthcheck struct {
		Test    []string      `yaml:"test"`
		Timeout time.Duration `yaml:"timeout"`
	} `yaml:"healthcheck"`
	Logging struct {
		Options map[string]string `yaml:"options"`
	} `yaml:"logging"`
}

type compose struct {
	Services map[string]service `yaml:"services"`
	Networks map[string]struct {
		Internal bool `yaml:"internal"`
		External bool `yaml:"external"`
	} `yaml:"networks"`
}

func loadYAML(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func loadCompose(t *testing.T) compose {
	t.Helper()
	var c compose
	loadYAML(t, "../docker-compose.yml", &c)
	for _, name := range []string{"redis", "ratelimit-1", "ratelimit-2", "nginx", "whoami"} {
		if _, ok := c.Services[name]; !ok {
			t.Fatalf("docker-compose.yml has no %s service", name)
		}
	}
	return c
}

// ADR-35, ADR-41.
func TestEveryContainerIsLockedDown(t *testing.T) {
	for name, s := range loadCompose(t).Services {
		if !s.ReadOnly {
			t.Errorf("%s: filesystem isn't read-only", name)
		}
		if !slices.Equal(s.CapDrop, []string{"ALL"}) || len(s.CapAdd) > 0 || s.Privileged {
			t.Errorf("%s: cap_drop %v, cap_add %v, privileged %v; want every capability dropped", name, s.CapDrop, s.CapAdd, s.Privileged)
		}
		if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: no-new-privileges isn't set", name)
		}
	}
}

func TestImagesArePinnedByDigest(t *testing.T) {
	for name, s := range loadCompose(t).Services {
		if s.Image == "ratelimit:local" {
			continue
		}
		if !strings.Contains(s.Image, "@sha256:") {
			t.Errorf("%s: image %q isn't pinned by digest", name, s.Image)
		}
	}
}

// Anything else published would be a way round the limiter (SPEC 6.3,
// protection 3).
func TestOnlyExpectedPortsArePublished(t *testing.T) {
	want := map[string][]string{
		"nginx":       {"127.0.0.1:8540:8080"},
		"ratelimit-1": {"127.0.0.1:9541:9090"},
		"ratelimit-2": {"127.0.0.1:9542:9090"},
	}
	for name, s := range loadCompose(t).Services {
		if !slices.Equal(s.Ports, want[name]) {
			t.Errorf("%s publishes %v, want %v", name, s.Ports, want[name])
		}
	}
}

// ADR-39: NGINX can't reach Redis or the upstream.
func TestNetworksKeepServicesApart(t *testing.T) {
	c := loadCompose(t)
	want := map[string][]string{
		"nginx":       {"ratelimit"},
		"ratelimit-1": {"edge", "ratelimit", "redis"},
		"ratelimit-2": {"edge", "ratelimit", "redis"},
		"redis":       {"redis"},
		"whoami":      {"edge"},
	}
	for name, s := range c.Services {
		if got := slices.Sorted(slices.Values(s.Networks)); !slices.Equal(got, want[name]) {
			t.Errorf("%s is on %v, want %v", name, got, want[name])
		}
	}
	if !c.Networks["redis"].Internal {
		t.Error("the redis network isn't internal")
	}
	if !c.Networks["edge"].External {
		t.Error("the edge network isn't external")
	}
}

// ADR-42.
func TestNginxWaitsForHealthyInstances(t *testing.T) {
	c := loadCompose(t)
	for _, name := range []string{"ratelimit-1", "ratelimit-2"} {
		if got := c.Services["nginx"].DependsOn[name].Condition; got != "service_healthy" {
			t.Errorf("nginx waits for %s to be %q, want service_healthy", name, got)
		}
		hc := c.Services[name].Healthcheck
		if !slices.Equal(hc.Test, []string{"CMD", "/app/ratelimit", "health"}) {
			t.Errorf("%s health check runs %v", name, hc.Test)
		}
		// ratelimit health gives up after 2s.
		if hc.Timeout <= 2*time.Second {
			t.Errorf("%s health check timeout is %v, want more than 2s", name, hc.Timeout)
		}
	}
}

func TestNginxContainer(t *testing.T) {
	n := loadCompose(t).Services["nginx"]
	if n.User != "101:101" {
		t.Errorf("nginx runs as %q, want 101:101", n.User)
	}
	if !slices.Equal(n.Entrypoint, []string{"nginx", "-e", "stderr", "-g", "daemon off;"}) {
		t.Errorf("entrypoint = %q", n.Entrypoint)
	}
	if n.Logging.Options["max-size"] == "" || n.Logging.Options["max-file"] == "" {
		t.Error("nginx's log files have no size cap")
	}
}

// ADR-38: a value other than off or refused names a file that isn't there, and
// Docker must stop instead of making an empty folder in its place.
func TestLogIPSettingFailsSafe(t *testing.T) {
	type mount struct {
		Source   string `yaml:"source"`
		Target   string `yaml:"target"`
		ReadOnly bool   `yaml:"read_only"`
		Bind     struct {
			CreateHostPath *bool `yaml:"create_host_path"`
		} `yaml:"bind"`
	}
	var found bool
	for _, v := range loadCompose(t).Services["nginx"].Volumes {
		if v.Kind != yaml.MappingNode {
			continue
		}
		var m mount
		if err := v.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if m.Target != "/etc/nginx/log-ip.conf" {
			continue
		}
		found = true
		if want := "./deploy/nginx/log-ip-${NGINX_LOG_IP:-off}.conf"; m.Source != want {
			t.Errorf("source = %q, want %q", m.Source, want)
		}
		if !m.ReadOnly {
			t.Error("mounted writable")
		}
		if m.Bind.CreateHostPath == nil || *m.Bind.CreateHostPath {
			t.Error("create_host_path isn't false")
		}
	}
	if !found {
		t.Error("nothing is mounted at /etc/nginx/log-ip.conf")
	}
}

// ADR-58: the k6 rules and overrides are only for throwaway copies.
func TestNormalStackUsesNothingFromK6(t *testing.T) {
	data, err := os.ReadFile("../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "k6") {
		t.Error("docker-compose.yml mentions k6")
	}
}
