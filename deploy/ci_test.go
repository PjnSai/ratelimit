package deploy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

type workflow struct {
	Jobs map[string]struct {
		Uses  string `yaml:"uses"`
		Steps []struct {
			Uses string `yaml:"uses"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

var pinned = regexp.MustCompile(`^[\w./-]+@[0-9a-f]{40}$`)

// ADR-50: a tag can be moved to other code, a commit can't. Dependabot reads
// the version from the comment.
func TestActionsArePinnedByCommit(t *testing.T) {
	files, err := filepath.Glob("../.github/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found, error %v", err)
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.Contains(strings.ReplaceAll(text, "runs-on: ubuntu-latest", ""), "latest") {
			t.Errorf("%s uses a latest version of something", path)
		}

		var w workflow
		loadYAML(t, path, &w)
		var uses []string
		for _, job := range w.Jobs {
			if job.Uses != "" {
				uses = append(uses, job.Uses)
			}
			for _, step := range job.Steps {
				if step.Uses != "" {
					uses = append(uses, step.Uses)
				}
			}
		}
		if len(uses) == 0 {
			t.Errorf("%s: no actions found", path)
		}
		for _, u := range uses {
			if !pinned.MatchString(u) {
				t.Errorf("%s: %s isn't pinned to a commit", path, u)
			} else if !strings.Contains(text, u+" # v") {
				t.Errorf("%s: %s has no version comment", path, u)
			}
		}
	}
}

// ADR-52: the tools CI runs are third-party code too, and Dependabot only
// updates them if it's told about their folder.
func TestToolsArePinnedAndKeptUpToDate(t *testing.T) {
	var c compose
	loadYAML(t, "../tools/compose.yml", &c)
	pinnedImage := regexp.MustCompile(`^[\w./-]+:v?\d+\.\d+\.\d+(-\w+)?@sha256:[0-9a-f]{64}$`)
	for _, name := range []string{"gitleaks", "golangci-lint", "k6", "syft", "trivy"} {
		if _, ok := c.Services[name]; !ok {
			t.Errorf("tools/compose.yml has no %s service", name)
		}
	}
	for name, s := range c.Services {
		if !pinnedImage.MatchString(s.Image) {
			t.Errorf("%s: image %q isn't pinned by version and digest", name, s.Image)
		}
		if !s.ReadOnly || s.Privileged || !slices.Equal(s.CapDrop, []string{"ALL"}) {
			t.Errorf("%s: container isn't locked down", name)
		}
		for _, v := range s.Volumes {
			if strings.Contains(v.Value, "docker.sock") {
				t.Errorf("%s can control Docker", name)
			}
		}
	}

	var d struct {
		Updates []struct {
			Ecosystem   string   `yaml:"package-ecosystem"`
			Directories []string `yaml:"directories"`
		} `yaml:"updates"`
	}
	loadYAML(t, "../.github/dependabot.yml", &d)
	watched := map[string][]string{}
	for _, u := range d.Updates {
		watched[u.Ecosystem] = u.Directories
	}
	for _, ecosystem := range []string{"gomod", "docker-compose"} {
		for _, dir := range []string{"/", "/tools"} {
			if !slices.Contains(watched[ecosystem], dir) {
				t.Errorf("Dependabot doesn't check %s for %s", dir, ecosystem)
			}
		}
	}
}

// checkExceptions returns what's wrong with a Trivy ignore file. Trivy itself
// accepts entries with no reason and no end date.
func checkExceptions(data []byte) error {
	var sections map[string][]struct {
		ID        string `yaml:"id"`
		Statement string `yaml:"statement"`
		ExpiredAt string `yaml:"expired_at"`
	}
	if err := yaml.Unmarshal(data, &sections); err != nil {
		return err
	}
	var errs []error
	for section, entries := range sections {
		for i, e := range entries {
			where := fmt.Sprintf("%s entry %d (%s)", section, i+1, e.ID)
			if e.ID == "" {
				errs = append(errs, fmt.Errorf("%s: no id", where))
			}
			if strings.TrimSpace(e.Statement) == "" {
				errs = append(errs, fmt.Errorf("%s: no statement", where))
			}
			if _, err := time.Parse(time.DateOnly, e.ExpiredAt); err != nil {
				errs = append(errs, fmt.Errorf("%s: expired_at: %w", where, err))
			}
		}
	}
	return errors.Join(errs...)
}

// ADR-51.
func TestScanExceptionsHaveAReasonAndAnEnd(t *testing.T) {
	data, err := os.ReadFile("../.trivyignore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkExceptions(data); err != nil {
		t.Error(err)
	}
}

func TestCheckExceptions(t *testing.T) {
	const good = "vulnerabilities:\n  - id: CVE-1\n    statement: waiting for an image\n    expired_at: 2026-01-31\n"
	if err := checkExceptions([]byte(good)); err != nil {
		t.Errorf("good entry refused: %v", err)
	}
	for name, bad := range map[string]string{
		"no id":           strings.Replace(good, "id: CVE-1", "id:", 1),
		"no statement":    strings.Replace(good, "    statement: waiting for an image\n", "", 1),
		"empty statement": strings.Replace(good, "waiting for an image", `" "`, 1),
		"no end date":     strings.Replace(good, "    expired_at: 2026-01-31\n", "", 1),
		"not a date":      strings.Replace(good, "2026-01-31", "soon", 1),
		"other section":   strings.Replace(good, "vulnerabilities:", "secrets:", 1) + "  - id: x\n",
	} {
		if err := checkExceptions([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
