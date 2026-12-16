package gradle

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// TestGradle_Update_OpenSearchRealMixedSites runs against verbatim OpenSearch
// build files (see testdata/opensearch-real/README.md). okhttp is declared at
// 4.11.0 in telemetry-otel and 5.5.1 in hdfs-fixture, so a 4.12.0 request
// raises only the older site. The managed pin is set to 5.5.1, the highest
// declared version, so the plugin's classpath moves to okhttp 5.
func TestGradle_Update_OpenSearchRealMixedSites(t *testing.T) {
	const okhttp = "com.squareup.okhttp3:okhttp"
	dir := copyFixture(t, "opensearch-real")

	updateAndValidate(t, &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: okhttp, Version: "4.12.0"}},
	})

	telemetry := readFile(t, filepath.Join(dir, "plugins", "telemetry-otel", "build.gradle"))
	if !strings.Contains(telemetry, `okhttp:4.12.0"`) || strings.Contains(telemetry, `okhttp:4.11.0"`) {
		t.Errorf("plugins/telemetry-otel/build.gradle was not raised to 4.12.0:\n%s", telemetry)
	}
	hdfs := readFile(t, filepath.Join(dir, "test", "fixtures", "hdfs-fixture", "build.gradle"))
	if !strings.Contains(hdfs, `okhttp:5.5.1"`) {
		t.Errorf("test/fixtures/hdfs-fixture/build.gradle should keep okhttp 5.5.1:\n%s", hdfs)
	}
	if pin := managedPins(t, dir)[okhttp]; pin != "5.5.1" {
		t.Errorf("%s managed pin = %q, want the highest declared version 5.5.1", okhttp, pin)
	}
}
