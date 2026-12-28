/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gradle

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
	"github.com/chainguard-dev/omnibump/pkg/languages/java/internal/mavenversion"
)

// managedPins returns the omnibump-managed force pins in the settings script
// the updater writes them to, or nil when the project has none.
func managedPins(t *testing.T, dir string) map[string]string {
	t.Helper()
	model, err := buildProjectModel(t.Context(), dir)
	if err != nil {
		t.Fatalf("buildProjectModel() error = %v", err)
	}
	settings := model.rootSettingsFile()
	if settings == nil {
		return nil
	}
	return settings.ManagedCoordinates()
}

// TestGradle_Update_DowngradeSkipped requests versions older than the ones
// each fixture declares. The declared version must stay, and no force pin may
// be written for it: a force pin at the older version would lower it on every
// subproject classpath. Upgrades requested alongside a downgrade must still
// be applied, and Validate must accept the newer value the build keeps.
func TestGradle_Update_DowngradeSkipped(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		deps    []languages.Dependency
		// wantContains maps a fixture file to text it must contain afterwards.
		wantContains map[string][]string
		// wantNoLowerPin lists modules that must not be force-pinned.
		wantNoLowerPin []string
	}{{
		name:           "literal declaration",
		fixture:        "kayenta-style",
		deps:           []languages.Dependency{{Name: "com.netflix.kayenta:kayenta-core", Version: "0.9.0"}},
		wantContains:   map[string][]string{"build.gradle": {`"com.netflix.kayenta:kayenta-core:1.0.0"`}},
		wantNoLowerPin: []string{"com.netflix.kayenta:kayenta-core"},
	}, {
		name:           "catalog version.ref",
		fixture:        "opensearch-style",
		deps:           []languages.Dependency{{Name: "org.apache.logging.log4j:log4j-core", Version: "2.25.1"}},
		wantContains:   map[string][]string{"gradle/libs.versions.toml": {`log4j                   = "2.25.3"`}},
		wantNoLowerPin: []string{"org.apache.logging.log4j:log4j-core"},
	}, {
		name:           "catalog inline version",
		fixture:        "opensearch-style",
		deps:           []languages.Dependency{{Name: "com.squareup.okio:okio", Version: "3.2.0"}},
		wantContains:   map[string][]string{"gradle/libs.versions.toml": {`version = "3.4.0"`}},
		wantNoLowerPin: []string{"com.squareup.okio:okio"},
	}, {
		name:           "gradle.properties variable",
		fixture:        "sonarqube-style",
		deps:           []languages.Dependency{{Name: "io.netty:netty-handler", Version: "4.1.118.Final"}},
		wantContains:   map[string][]string{"gradle.properties": {"nettyVersion=4.1.125.Final"}},
		wantNoLowerPin: []string{"io.netty:netty-handler"},
	}, {
		name:    "upgrade applied next to a skipped downgrade",
		fixture: "opensearch-style",
		deps: []languages.Dependency{
			{Name: "org.apache.logging.log4j:log4j-core", Version: "2.25.1"},
			{Name: "com.squareup.okio:okio", Version: "3.9.1"},
		},
		wantContains: map[string][]string{"gradle/libs.versions.toml": {
			`log4j                   = "2.25.3"`,
			`version = "3.9.1"`,
		}},
		wantNoLowerPin: []string{"org.apache.logging.log4j:log4j-core"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyFixture(t, tt.fixture)
			cfg := &languages.UpdateConfig{RootDir: dir, Dependencies: tt.deps}
			updateAndValidate(t, cfg)

			for file, wants := range tt.wantContains {
				got := readFile(t, filepath.Join(dir, file))
				for _, want := range wants {
					if !strings.Contains(got, want) {
						t.Errorf("%s does not contain %q:\n%s", file, want, got)
					}
				}
			}
			pins := managedPins(t, dir)
			for _, module := range tt.wantNoLowerPin {
				version, pinned := pins[module]
				if !pinned {
					continue
				}
				for _, d := range tt.deps {
					if d.Name == module && !mavenversion.AtLeast(version, d.Version) {
						t.Errorf("%s force-pinned to %s, below the requested %s", module, version, d.Version)
					}
				}
			}
		})
	}
}
