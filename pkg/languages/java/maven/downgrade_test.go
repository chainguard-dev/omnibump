/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package maven

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/gopom"
	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// tomeeFixture is the real apache/tomee 10.3.0 root POM. Its
// <dependencyManagement> declares activemq-broker and activemq-client as
// ${version.activemq} (6.3.3), tomcat-catalina as ${tomcat.version}
// (10.1.61), jackson-databind as ${version.jackson} (2.22.4) and neethi with
// a literal 3.2.4.
const tomeeFixture = "tomee-10.3.0.pom.xml"

// copyTomeePom copies the TomEE fixture to pom.xml in a fresh directory and
// returns that directory.
func copyTomeePom(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", tomeeFixture))
	if err != nil {
		t.Fatalf("failed to read fixture %s: %v", tomeeFixture, err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pom.xml"), string(content))
	return dir
}

// parsePomIn parses dir/pom.xml.
func parsePomIn(t *testing.T, dir string) *gopom.Project {
	t.Helper()
	project, err := ParsePom(filepath.Join(dir, "pom.xml"))
	if err != nil {
		t.Fatalf("ParsePom() error = %v", err)
	}
	return project
}

// readPomProperty returns a property value from dir/pom.xml.
func readPomProperty(t *testing.T, dir, name string) string {
	t.Helper()
	return parsePomIn(t, dir).Properties.Entries[name]
}

// updateAndValidate runs Update followed by Validate and fails the test on
// any error.
func updateAndValidate(t *testing.T, cfg *languages.UpdateConfig) {
	t.Helper()
	if err := (&Maven{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if err := (&Maven{}).Validate(t.Context(), cfg); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

// mavenDep builds the Dependency the config loader produces for a
// groupId@artifactId@version[@scope] entry.
func mavenDep(groupID, artifactID, version, scope string) languages.Dependency {
	return languages.Dependency{
		Name:    groupID + ":" + artifactID,
		Version: version,
		Scope:   scope,
		Metadata: map[string]any{
			"groupId":    groupID,
			"artifactId": artifactID,
		},
	}
}

// managedVersion returns the raw <version> of coordinate ("groupId:artifactId")
// in the project's <dependencyManagement>, and whether the entry exists.
func managedVersion(project *gopom.Project, coordinate string) (string, bool) {
	if project.DependencyManagement == nil || project.DependencyManagement.Dependencies == nil {
		return "", false
	}
	groupID, artifactID, _ := strings.Cut(coordinate, ":")
	for _, dep := range *project.DependencyManagement.Dependencies {
		if dep.GroupID == groupID && dep.ArtifactID == artifactID {
			return dep.Version, true
		}
	}
	return "", false
}

// TestMaven_Update_DowngradeSkipped runs CVE pins that were set for an older
// TomEE release against the real 10.3.0 root POM. Each request is older than
// the version upstream already declares, so the POM must keep upstream's
// version rather than lower it. Upgrades requested alongside a downgrade must
// still be applied, and Validate must accept the newer value the POM keeps.
func TestMaven_Update_DowngradeSkipped(t *testing.T) {
	tests := []struct {
		name           string
		deps           []languages.Dependency
		wantProperties map[string]string
		wantManaged    map[string]string
	}{{
		// An activemq pin that outlived upstream's move to 6.3.3.
		name: "property shared by two artifacts",
		deps: []languages.Dependency{
			mavenDep("org.apache.activemq", "activemq-broker", "6.2.7", ""),
			mavenDep("org.apache.activemq", "activemq-client", "6.2.7", ""),
		},
		wantProperties: map[string]string{"version.activemq": "6.3.3"},
	}, {
		name:           "property referenced by one artifact",
		deps:           []languages.Dependency{mavenDep("org.apache.tomcat", "tomcat-catalina", "10.1.59", "")},
		wantProperties: map[string]string{"tomcat.version": "10.1.61"},
	}, {
		name:           "property for a version family",
		deps:           []languages.Dependency{mavenDep("com.fasterxml.jackson.core", "jackson-databind", "2.21.7", "")},
		wantProperties: map[string]string{"version.jackson": "2.22.4"},
	}, {
		name:        "literal managed version",
		deps:        []languages.Dependency{mavenDep("org.apache.neethi", "neethi", "3.2.2", "")},
		wantManaged: map[string]string{"org.apache.neethi:neethi": "3.2.4"},
	}, {
		name: "upgrade applied next to a skipped downgrade",
		deps: []languages.Dependency{
			mavenDep("org.apache.tomcat", "tomcat-catalina", "10.1.62", ""),
			mavenDep("org.apache.neethi", "neethi", "3.2.2", ""),
		},
		wantProperties: map[string]string{"tomcat.version": "10.1.62"},
		wantManaged:    map[string]string{"org.apache.neethi:neethi": "3.2.4"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyTomeePom(t)
			cfg := &languages.UpdateConfig{RootDir: dir, Dependencies: tt.deps}
			updateAndValidate(t, cfg)

			project := parsePomIn(t, dir)
			checkProps(t, project, tt.wantProperties)
			for coordinate, want := range tt.wantManaged {
				if got, _ := managedVersion(project, coordinate); got != want {
					t.Errorf("managed %s version: got = %q, want = %q", coordinate, got, want)
				}
			}
		})
	}
}

// TestMaven_Update_DowngradeSkippedInParentPOM covers a module whose
// dependency reads a property its parent POM defines: the parent's value is
// the current version, so an older request must leave it alone.
func TestMaven_Update_DowngradeSkippedInParentPOM(t *testing.T) {
	dir := copyTomeePom(t)
	module := filepath.Join(dir, "tomee", "tomee-webapp")
	writeFile(t, filepath.Join(module, "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>org.apache.tomee</groupId>
    <artifactId>tomee-project</artifactId>
    <version>10.3.0</version>
    <relativePath>../../pom.xml</relativePath>
  </parent>
  <artifactId>tomee-webapp</artifactId>
  <dependencies>
    <dependency>
      <groupId>org.apache.activemq</groupId>
      <artifactId>activemq-broker</artifactId>
      <version>${version.activemq}</version>
    </dependency>
  </dependencies>
</project>
`)

	cfg := &languages.UpdateConfig{
		RootDir:      dir,
		ManifestFile: filepath.Join(module, "pom.xml"),
		Dependencies: []languages.Dependency{mavenDep("org.apache.activemq", "activemq-broker", "6.2.7", "")},
	}
	if err := (&Maven{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got := readPomProperty(t, dir, "version.activemq"); got != "6.3.3" {
		t.Errorf("parent property version.activemq: got = %q, want = %q", got, "6.3.3")
	}
}

// TestMaven_Update_NonVersionPropertyWritten sets a build property that is not
// a version. Its value is compared for equality only, so the requested value
// must be written even though it sorts before the current one, and Validate
// must accept exactly that value.
func TestMaven_Update_NonVersionPropertyWritten(t *testing.T) {
	dir := copyTomeePom(t)
	cfg := &languages.UpdateConfig{
		RootDir:    dir,
		Properties: map[string]string{"project.build.sourceEncoding": "ISO-8859-1"},
	}
	updateAndValidate(t, cfg)
	checkProps(t, parsePomIn(t, dir), map[string]string{"project.build.sourceEncoding": "ISO-8859-1"})
}

// TestMaven_Validate_NonVersionPropertyMismatch checks that an unmodified POM
// does not pass Validate for a different value of a non-version property. The
// POM sets UTF-8, so a request for ISO-8859-1 must fail.
func TestMaven_Validate_NonVersionPropertyMismatch(t *testing.T) {
	dir := copyTomeePom(t)
	cfg := &languages.UpdateConfig{
		RootDir:    dir,
		Properties: map[string]string{"project.build.sourceEncoding": "ISO-8859-1"},
	}
	err := (&Maven{}).Validate(t.Context(), cfg)
	if !errors.Is(err, ErrPropertyValidationFailed) {
		t.Fatalf("Validate() error = %v, want ErrPropertyValidationFailed", err)
	}
}
