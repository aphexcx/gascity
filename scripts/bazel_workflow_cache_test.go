package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const bazelCacheStepName = "Give bazel a cache folder this job can write"

// bazelCacheStep returns the script of the bazel-test workflow's cache step,
// after checking that no earlier step of the job starts bazel.
func bazelCacheStep(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "bazel-test.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("workflow YAML: %v", err)
	}
	startsBazel := regexp.MustCompile(`(?m)^\s*(bazel|make bazel-sync)\b`)
	for _, step := range doc.Jobs["bazel"].Steps {
		if step.Name == bazelCacheStepName {
			return step.Run
		}
		if startsBazel.MatchString(step.Run) {
			t.Fatalf("step %q starts bazel before the job has a step %q", step.Name, bazelCacheStepName)
		}
	}
	t.Fatalf("the bazel job has no step %q", bazelCacheStepName)
	return ""
}

// runBazelCacheStep runs the step as GitHub does (bash -e) and returns its exit
// code, its output and the home rc file it left, empty when there is none.
func runBazelCacheStep(t *testing.T, runnerTemp string) (code int, output, rc string) {
	t.Helper()
	home := t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "RUNNER_TEMP=" + runnerTemp}
	code, output = runBounded(t, home, env, "", "bash", "-e", "-c", bazelCacheStep(t))
	written, err := os.ReadFile(filepath.Join(home, ".bazelrc"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return code, output, string(written)
}

func TestBazelWorkflowKeepsTheCacheInTheRunnersTempFolder(t *testing.T) {
	runnerTemp := t.TempDir()
	code, out, rc := runBazelCacheStep(t, runnerTemp)
	if code != 0 {
		t.Fatalf("cache step: exit %d\n%s", code, out)
	}
	cache := filepath.Join(runnerTemp, "bazel-cache")
	if want := "startup --output_user_root=" + cache + "\n"; rc != want {
		t.Errorf("home .bazelrc = %q, want %q", rc, want)
	}
	left, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("the write check left %v in the cache folder", left)
	}
}

func TestBazelWorkflowStopsWithoutAWritableCacheFolder(t *testing.T) {
	for _, tc := range []struct {
		name string
		// block makes the cache folder unusable.
		block func(t *testing.T, cache string)
	}{
		{"cannot be made", func(t *testing.T, cache string) {
			if err := os.WriteFile(cache, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"cannot be written", func(t *testing.T, cache string) {
			if os.Geteuid() == 0 {
				t.Skip("root writes into a closed folder")
			}
			if err := os.Mkdir(cache, 0o500); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runnerTemp := t.TempDir()
			cache := filepath.Join(runnerTemp, "bazel-cache")
			tc.block(t, cache)
			code, out, rc := runBazelCacheStep(t, runnerTemp)
			if code == 0 {
				t.Errorf("the step passed without a cache folder it can write\n%s", out)
			}
			if want := "::error::bazel has no cache folder it can write: " + cache; !strings.Contains(out, want) {
				t.Errorf("output = %q, want a line %q", out, want)
			}
			if rc != "" {
				t.Errorf("home .bazelrc = %q, want none", rc)
			}
		})
	}
}
