package gradle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// An earlier run left a managed pin at 1.0. A group-wide rule sets the group to
// 3.0, which is the newest declared version, so the pin is not taken from the
// rule. The request for 2.0 replaces the stale pin, so it cannot win on every
// classpath.
func TestGradle_Update_StaleManagedPinReplacedByRequest(t *testing.T) {
	const coord = "com.example:foo-bar"
	dir := t.TempDir()
	files := map[string]string{
		"settings.gradle": "rootProject.name = 'repro'\n\n" +
			"// omnibump:resolutionStrategy:begin\ngradle.beforeProject { project ->\n" +
			"    project.configurations.configureEach { configuration ->\n" +
			"        if (configuration.name ==~ /.*([Cc]ompileClasspath|[Rr]untimeClasspath)/) {\n" +
			"            configuration.resolutionStrategy.force '" + coord + ":1.0'\n" +
			"        }\n    }\n}\n// omnibump:resolutionStrategy:end\n",
		"build.gradle": "configurations.all {\n    resolutionStrategy {\n" +
			"        eachDependency { DependencyResolveDetails details ->\n" +
			"            if (details.requested.group == 'com.example') {\n" +
			"                details.useVersion '3.0'\n" +
			"            }\n        }\n    }\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: coord, Version: "2.0"}},
	}
	if err := (&Gradle{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got := managedPins(t, dir)[coord]; got != "2.0" {
		t.Errorf("%s managed pin = %q, want the request 2.0", coord, got)
	}
}
