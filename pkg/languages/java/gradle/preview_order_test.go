package gradle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// Gradle ranks 4.0.0-preview below 4.0.0, so a request for the release replaces
// a site on the pre-release instead of treating it as newer.
func TestGradle_Update_ReleaseReplacesPreview(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"settings.gradle":   "rootProject.name = 'repro'\ninclude 'core'\n",
		"core/build.gradle": "dependencies {\n    implementation \"org.example:lib:4.0.0-preview\"\n}\n",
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
		Dependencies: []languages.Dependency{{Name: "org.example:lib", Version: "4.0.0"}},
	}
	if err := g.Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if err := g.Validate(t.Context(), cfg); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if got := readFile(t, filepath.Join(dir, "core", "build.gradle")); !strings.Contains(got, "lib:4.0.0\"") {
		t.Errorf("core/build.gradle kept the pre-release:\n%s", got)
	}
}
