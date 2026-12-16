package maven

import (
	"path/filepath"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// An explicit property that refers to another property is a downgrade when the
// chain resolves to a newer value, so it must be skipped rather than written
// over the reference, and Validate must accept the skip.
func TestMaven_Update_ExplicitPropertyChainSkippedPasses(t *testing.T) {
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
		RootDir:    dir,
		Properties: map[string]string{"jackson-databind.version": "2.21.7"},
	}
	updateAndValidate(t, cfg)
	if got := readPomProperty(t, dir, "jackson-databind.version"); got != "${version.jackson}" {
		t.Errorf("jackson-databind.version = %q, want the reference kept", got)
	}
	if got := readPomProperty(t, dir, "version.jackson"); got != "2.22.4" {
		t.Errorf("version.jackson = %q, want 2.22.4", got)
	}
}

// A scope-only entry with no version must not be held back with a versioned
// downgrade in the same group, so the provided-scope entry is still written.
func TestPatchProject_VersionlessPatchNotHeldBack(t *testing.T) {
	dir := copyTomeePom(t)
	project := parsePomIn(t, dir)
	patches := []Patch{
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.21.7"},
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-core", Version: "", Scope: "provided"},
	}

	out, err := PatchProject(t.Context(), project, patches, map[string]string{"version.jackson": "2.21.7"})
	if err != nil {
		t.Fatalf("PatchProject() error = %v", err)
	}
	if _, ok := managedVersion(out, "com.fasterxml.jackson.core:jackson-core"); !ok {
		t.Errorf("jackson-core provided-scope entry was not written")
	}
}
