package gradle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// A managed pin an earlier run left below the request is raised to the highest
// version the project declares, instead of staying in place and winning on
// every classpath. The declared newer site is not lowered.
func TestGradle_Update_StalePinRaisedToDeclared(t *testing.T) {
	const jacksonCore = "com.fasterxml.jackson.core:jackson-core"
	dir := t.TempDir()
	files := map[string]string{
		"settings.gradle": "rootProject.name = 'repro'\ninclude 'core'\n\n" +
			"// omnibump:resolutionStrategy:begin\ngradle.beforeProject { project ->\n" +
			"    project.configurations.configureEach { configuration ->\n" +
			"        if (configuration.name ==~ /.*([Cc]ompileClasspath|[Rr]untimeClasspath)/) {\n" +
			"            configuration.resolutionStrategy.force '" + jacksonCore + ":2.10.0'\n" +
			"        }\n    }\n}\n// omnibump:resolutionStrategy:end\n",
		"core/build.gradle": "dependencies {\n    implementation \"" + jacksonCore + ":2.25.4\"\n}\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	g := &Gradle{}
	cfg := &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: jacksonCore, Version: "2.22.1"}},
	}
	if err := g.Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if err := g.Validate(t.Context(), cfg); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if got := managedPins(t, dir)[jacksonCore]; got != "2.25.4" {
		t.Errorf("%s pin: got = %q, want = %q", jacksonCore, got, "2.25.4")
	}
	if got := readFile(t, filepath.Join(dir, "core", "build.gradle")); got != files["core/build.gradle"] {
		t.Errorf("core/build.gradle changed although it is already newer than the request:\n%s", got)
	}
}
