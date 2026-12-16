package gradle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// A classifier kept in a gradle.properties version must survive a bump, or the
// build swaps a platform-specific jar for the plain one.
func TestGradle_Update_PropertiesKeepClassifier(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"settings.gradle":   "rootProject.name = 'repro'\n",
		"gradle.properties": "tcnativeLinux=2.0.61.Final:linux-x86_64\n",
		"build.gradle":      "dependencies {\n    implementation \"io.netty:netty-tcnative-boringssl-static:$tcnativeLinux\"\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: "io.netty:netty-tcnative-boringssl-static", Version: "2.0.70.Final"}},
	}
	if err := (&Gradle{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got := readFile(t, filepath.Join(dir, "gradle.properties")); !strings.Contains(got, "tcnativeLinux=2.0.70.Final:linux-x86_64") {
		t.Errorf("gradle.properties lost the classifier:\n%s", got)
	}
}
