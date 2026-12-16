package gradle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// A force line left in a build script by an older omnibump is still updated in
// place, and Validate passes. Each form below is one an older run could write.
func TestGradle_Update_LegacyForceInBuildScript(t *testing.T) {
	tests := []struct {
		name     string
		file     string
		build    string
		settings string
		want     string
	}{
		{
			name:     "groovy with marker comments",
			file:     "build.gradle",
			build:    "// omnibump:resolutionStrategy:begin\nconfigurations.all {\n    resolutionStrategy.force 'a.b:c:1.0'\n}\n// omnibump:resolutionStrategy:end\n\ndependencies {\n    implementation 'x.y:z:1.0'\n}\n",
			settings: "rootProject.name = 'repro'\n",
			want:     "force 'a.b:c:1.2'",
		},
		{
			name:     "groovy without marker comments",
			file:     "build.gradle",
			build:    "configurations.all {\n    resolutionStrategy.force 'a.b:c:1.0'\n}\n\ndependencies {\n    implementation 'x.y:z:1.0'\n}\n",
			settings: "rootProject.name = 'repro'\n",
			want:     "force 'a.b:c:1.2'",
		},
		{
			name:     "kotlin dsl with marker comments",
			file:     "build.gradle.kts",
			build:    "// omnibump:resolutionStrategy:begin\nconfigurations.all {\n    resolutionStrategy.force(\"a.b:c:1.0\")\n}\n// omnibump:resolutionStrategy:end\n\ndependencies {\n    implementation(\"x.y:z:1.0\")\n}\n",
			settings: "rootProject.name = \"repro\"\n",
			want:     "force(\"a.b:c:1.2\")",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			settingsName := "settings.gradle"
			if strings.HasSuffix(tt.file, ".kts") {
				settingsName = "settings.gradle.kts"
			}
			writeTestFile(t, filepath.Join(dir, settingsName), tt.settings)
			writeTestFile(t, filepath.Join(dir, tt.file), tt.build)

			cfg := &languages.UpdateConfig{
				RootDir:      dir,
				Dependencies: []languages.Dependency{{Name: "a.b:c", Version: "1.2"}},
			}
			if err := (&Gradle{}).Update(t.Context(), cfg); err != nil {
				t.Fatalf("Update() error = %v", err)
			}
			if err := (&Gradle{}).Validate(t.Context(), cfg); err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, tt.file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), tt.want) {
				t.Errorf("%s does not contain %q:\n%s", tt.file, tt.want, got)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
