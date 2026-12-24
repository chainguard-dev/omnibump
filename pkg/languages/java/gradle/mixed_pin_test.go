package gradle

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// TestGradle_Update_DeclaredSiteBelowEarlierPin covers a module declared in a
// subproject at an older version while the settings file already carries a
// newer managed pin from an earlier run. The later, older request raises the
// declared site and leaves the pin alone.
func TestGradle_Update_DeclaredSiteBelowEarlierPin(t *testing.T) {
	const jacksonCore = "com.fasterxml.jackson.core:jackson-core"
	dir := copyFixture(t, "mixed-version-pin-style")

	updateAndValidate(t, &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: jacksonCore, Version: "2.22.1"}},
	})

	if got := readFile(t, filepath.Join(dir, "core", "build.gradle")); !strings.Contains(got, `jackson-core:2.22.1"`) {
		t.Errorf("core/build.gradle does not contain the raised declaration:\n%s", got)
	}
	if got := managedPins(t, dir)[jacksonCore]; got != "2.25.4" {
		t.Errorf("%s pin: got = %q, want = %q", jacksonCore, got, "2.25.4")
	}
}
