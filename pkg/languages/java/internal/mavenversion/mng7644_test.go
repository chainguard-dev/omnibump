package mavenversion

import "testing"

// Maven treats ".X" like "-X" for a string qualifier X, so a dotted milestone
// or release candidate does not jump ahead of the hyphenated one that follows
// it (MNG-7644). Getting this wrong lets the downgrade guard block real
// upgrades and allow real downgrades.
func TestDotQualifierRanksLikeHyphen(t *testing.T) {
	for _, q := range []string{"abc", "alpha", "a", "beta", "b", "def", "milestone", "m", "RC"} {
		t.Run(q, func(t *testing.T) {
			dotted, hyphen := "1.0.0."+q+"1", "1.0.0-"+q+"2"
			if !IsDowngrade(hyphen, dotted) {
				t.Errorf("IsDowngrade(%q, %q) = false, want true", hyphen, dotted)
			}
			if IsDowngrade(dotted, hyphen) {
				t.Errorf("IsDowngrade(%q, %q) = true, want false", dotted, hyphen)
			}
		})
	}
	for _, pair := range [][2]string{
		{"1.0.RC1", "1.0-RC1"},
		{"2.0.0.M7", "2.0.0-M7"},
		{"6.0.0.CR1", "6.0.0-CR1"},
	} {
		t.Run(pair[0]+"=="+pair[1], func(t *testing.T) {
			if IsDowngrade(pair[0], pair[1]) || IsDowngrade(pair[1], pair[0]) {
				t.Errorf("%q and %q should compare equal", pair[0], pair[1])
			}
		})
	}
}
