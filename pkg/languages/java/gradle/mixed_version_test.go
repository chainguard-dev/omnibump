package gradle

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

const mixedLog4jCore = "org.apache.logging.log4j:log4j-core"

// TestGradle_Update_MixedVersionSites covers a module declared at two versions
// in different subprojects. Only the site older than the request is raised,
// and the site already at a newer version is left alone.
func TestGradle_Update_MixedVersionSites(t *testing.T) {
	tests := []struct {
		name       string
		version    string
		wantCore   string
		wantLegacy string
		wantPin    string
	}{{
		name:       "request between the declared versions",
		version:    "2.24.0",
		wantCore:   `log4j-core:2.24.0"`,
		wantLegacy: `log4j-core:2.25.3"`,
		wantPin:    "2.25.3",
	}, {
		name:       "request above both declared versions",
		version:    "2.25.4",
		wantCore:   `log4j-core:2.25.4"`,
		wantLegacy: `log4j-core:2.25.4"`,
		wantPin:    "2.25.4",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyFixture(t, "mixed-version-style")
			cfg := &languages.UpdateConfig{
				RootDir:      dir,
				Dependencies: []languages.Dependency{{Name: mixedLog4jCore, Version: tt.version}},
			}
			updateAndValidate(t, cfg)

			if got := readFile(t, filepath.Join(dir, "core", "build.gradle")); !strings.Contains(got, tt.wantCore) {
				t.Errorf("core/build.gradle does not contain %q:\n%s", tt.wantCore, got)
			}
			if got := readFile(t, filepath.Join(dir, "legacy", "build.gradle")); !strings.Contains(got, tt.wantLegacy) {
				t.Errorf("legacy/build.gradle does not contain %q:\n%s", tt.wantLegacy, got)
			}
			if got := managedPins(t, dir)[mixedLog4jCore]; got != tt.wantPin {
				t.Errorf("%s pin: got = %q, want = %q", mixedLog4jCore, got, tt.wantPin)
			}
		})
	}
}

// TestGradle_Validate_SiteBelowRequestFails checks that Validate fails while
// one declared site is still older than the request, even though another site
// is newer.
func TestGradle_Validate_SiteBelowRequestFails(t *testing.T) {
	cfg := &languages.UpdateConfig{
		RootDir:      copyFixture(t, "mixed-version-style"),
		Dependencies: []languages.Dependency{{Name: mixedLog4jCore, Version: "2.24.0"}},
	}
	if err := (&Gradle{}).Validate(t.Context(), cfg); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Validate() error = %v, want %v", err, ErrValidationFailed)
	}
}

// TestGradle_Update_EarlierPinNeverLowered covers a force pin written by an
// earlier omnibump run for a module the build does not declare. A later run
// must not lower it.
func TestGradle_Update_EarlierPinNeverLowered(t *testing.T) {
	const jacksonCore = "com.fasterxml.jackson.core:jackson-core"
	tests := []struct {
		name    string
		first   string
		second  string
		wantPin string
	}{{
		name:    "earlier pin newer than the later request is kept",
		first:   "2.22.4",
		second:  "2.22.1",
		wantPin: "2.22.4",
	}, {
		name:    "earlier pin older than the later request is raised",
		first:   "2.22.1",
		second:  "2.22.4",
		wantPin: "2.22.4",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyFixture(t, "kayenta-style")
			updateAndValidate(t, &languages.UpdateConfig{
				RootDir:      dir,
				Dependencies: []languages.Dependency{{Name: jacksonCore, Version: tt.first}},
			})
			updateAndValidate(t, &languages.UpdateConfig{
				RootDir:      dir,
				Dependencies: []languages.Dependency{{Name: jacksonCore, Version: tt.second}},
			})

			if got := managedPins(t, dir)[jacksonCore]; got != tt.wantPin {
				t.Errorf("%s pin: got = %q, want = %q", jacksonCore, got, tt.wantPin)
			}
		})
	}
}

// TestKeepsSite checks the per-site comparison with real version strings,
// including a netty-tcnative value carrying a classifier.
func TestKeepsSite(t *testing.T) {
	tests := []struct {
		name    string
		current string
		version string
		want    bool
	}{
		{name: "same version", current: "4.1.125.Final", version: "4.1.125.Final", want: true},
		{name: "site newer than request", current: "4.1.125.Final", version: "4.1.118.Final", want: true},
		{name: "site older than request", current: "2.17.1", version: "2.24.0", want: false},
		{name: "classifier ignored", current: "2.0.61.Final:linux-x86_64", version: "2.0.61.Final", want: true},
		{name: "classifier does not hide older site", current: "2.0.61.Final:linux-x86_64", version: "2.0.70.Final", want: false},
		{name: "empty site is older", current: "", version: "2.0.70.Final", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := keepsSite(tt.current, tt.version); got != tt.want {
				t.Errorf("keepsSite(%q, %q) = %v, want %v", tt.current, tt.version, got, tt.want)
			}
		})
	}
}
