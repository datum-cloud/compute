package util

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUserAgent(t *testing.T) {
	orig := Version
	t.Cleanup(func() { Version = orig })

	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	for version, want := range map[string]string{
		"v0.8.2":               "datumctl-compute/v0.8.2",
		"v0.8.0-dev.9+abc_def": "datumctl-compute/v0.8.0-dev.9+abc_def",
		"v0.8.2 (dirty)/x":     "datumctl-compute/v0.8.2dirtyx",
		"":                     "datumctl-compute/dev",
		" / ":                  "datumctl-compute/dev",
	} {
		Version = version
		if got := UserAgent(); got != want+platform {
			t.Errorf("UserAgent() with version %q = %q, want %q", version, got, want+platform)
		}
	}
}

func TestRESTConfigSetsUserAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credentials helper is a shell script")
	}
	helper := filepath.Join(t.TempDir(), "datumctl")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho token\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATUM_API_HOST", "api.example.test")
	t.Setenv("DATUM_CREDENTIALS_HELPER", helper)
	t.Setenv("DATUM_SESSION", "")

	cfg, err := restConfig(func(apiHost string) string { return "https://" + apiHost })
	if err != nil {
		t.Fatalf("restConfig: %v", err)
	}
	if cfg.UserAgent != UserAgent() {
		t.Errorf("UserAgent = %q, want %q", cfg.UserAgent, UserAgent())
	}
}
