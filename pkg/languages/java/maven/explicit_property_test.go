package maven

import (
	"path/filepath"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// TestMaven_Validate_ExplicitPropertyDowngradeSkippedPasses requests a lower
// value for an explicit property that the TomEE POM sets higher. The request is
// skipped with a warning, and Validate must accept the skip, so that
// --fail-on-unapplied-pins does not fail on a request that was deliberately held.
func TestMaven_Validate_ExplicitPropertyDowngradeSkippedPasses(t *testing.T) {
	dir := copyTomeePom(t)
	cfg := &languages.UpdateConfig{
		RootDir:    dir,
		Properties: map[string]string{"version.activemq": "6.2.7"},
	}
	updateAndValidate(t, cfg)
	if got := readPomProperty(t, dir, "version.activemq"); got != "6.3.3" {
		t.Errorf("version.activemq = %q, want the upstream value 6.3.3", got)
	}
}

// TestMaven_Update_ExplicitPropertyHoldsFamilyBack requests a lower explicit
// version for version.jackson along with pins for two jackson artifacts. The
// explicit value is skipped, so the undeclared jackson-core must be held back
// rather than pinned to the older version.
func TestMaven_Update_ExplicitPropertyHoldsFamilyBack(t *testing.T) {
	dir := copyTomeePom(t)
	cfg := &languages.UpdateConfig{
		RootDir:    dir,
		Properties: map[string]string{"version.jackson": "2.21.7"},
		Dependencies: []languages.Dependency{
			mavenDep("com.fasterxml.jackson.core", "jackson-databind", "2.21.7", ""),
			mavenDep("com.fasterxml.jackson.core", "jackson-core", "2.21.7", ""),
		},
	}
	if err := (&Maven{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	project := parsePomIn(t, dir)
	if got, ok := managedVersion(project, "com.fasterxml.jackson.core:jackson-core"); ok && got == "2.21.7" {
		t.Errorf("jackson-core was pinned to 2.21.7 although its family was held back")
	}
	if got := readPomProperty(t, dir, "version.jackson"); got != "2.22.4" {
		t.Errorf("version.jackson = %q, want the upstream value 2.22.4", got)
	}
}

// TestMaven_Update_PropertyChainNotLowered reads a property that refers to
// another property. A request older than the value the chain resolves to must
// be skipped rather than written over the reference.
func TestMaven_Update_PropertyChainNotLowered(t *testing.T) {
	const pom = `<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>example</groupId>
  <artifactId>demo</artifactId>
  <version>1.0</version>
  <properties>
    <version.jackson>2.22.4</version.jackson>
    <jackson-databind.version>${version.jackson}</jackson-databind.version>
  </properties>
  <dependencies>
    <dependency>
      <groupId>com.fasterxml.jackson.core</groupId>
      <artifactId>jackson-databind</artifactId>
      <version>${jackson-databind.version}</version>
    </dependency>
  </dependencies>
</project>
`
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pom.xml"), pom)
	cfg := &languages.UpdateConfig{
		RootDir: dir,
		Dependencies: []languages.Dependency{
			mavenDep("com.fasterxml.jackson.core", "jackson-databind", "2.21.7", ""),
		},
	}
	if err := (&Maven{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got := readPomProperty(t, dir, "jackson-databind.version"); got != "${version.jackson}" {
		t.Errorf("jackson-databind.version = %q, want the reference kept", got)
	}
	if got := readPomProperty(t, dir, "version.jackson"); got != "2.22.4" {
		t.Errorf("version.jackson = %q, want 2.22.4", got)
	}
}
