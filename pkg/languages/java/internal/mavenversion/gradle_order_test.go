package mavenversion

import "testing"

// Gradle ranks an unrecognized qualifier below the bare release, even when the
// numeric base is written with fewer parts.
func TestGradleIsDowngrade_ReleaseOutranksUnrecognizedQualifier(t *testing.T) {
	tests := []struct {
		name      string
		current   string
		requested string
		want      bool
	}{
		{"preview site, release requested", "4.0.0-preview", "4.0.0", false},
		{"release site, preview requested", "4.0.0", "4.0.0-preview", true},
		{"short base, preview site", "4.0-preview", "4.0.0", false},
		{"preview1 site, beta2 requested", "1.0.0-preview1", "1.0.0-beta2", true},
		{"beta2 site, preview1 requested", "1.0.0-beta2", "1.0.0-preview1", false},
		{"rc site, release requested", "6.1.0-RC1", "6.1.0", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GradleIsDowngrade(tt.current, tt.requested); got != tt.want {
				t.Errorf("GradleIsDowngrade(%q, %q) = %v, want %v", tt.current, tt.requested, got, tt.want)
			}
		})
	}
}

// The Maven functions keep Maven's order, where a qualifier it does not know
// ranks above the release.
func TestIsDowngrade_MavenOrderUnchanged(t *testing.T) {
	if !IsDowngrade("4.0.0-preview", "4.0.0") {
		t.Errorf("IsDowngrade(4.0.0-preview, 4.0.0) = false, want true under Maven order")
	}
}
