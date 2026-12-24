/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package rust

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages/rust/revdep"
	"github.com/stretchr/testify/require"
)

// stubIndex serves canned index records per crate.
func stubIndex(records map[string][]revdep.IndexVersion) indexFetch {
	return func(_ context.Context, name string) ([]revdep.IndexVersion, error) {
		v, ok := records[name]
		if !ok {
			return nil, revdep.ErrNotFound
		}
		return v, nil
	}
}

func Test_findPrerequisites(t *testing.T) {
	syntaxVersions := []revdep.IndexVersion{
		{Name: "regex-syntax", Vers: "0.8.11"},
		{Name: "regex-syntax", Vers: "0.8.12"},
		{Name: "regex-syntax", Vers: "0.8.13"},
		{Name: "regex-syntax", Vers: "0.9.0"},
	}
	automata := func(syntaxReq string, optional bool) []revdep.IndexVersion {
		return []revdep.IndexVersion{
			{Name: "regex-automata", Vers: "0.4.18", Deps: []revdep.IndexDep{{Name: "regex-syntax", Req: "^0.8.5", Optional: optional}}},
			{Name: "regex-automata", Vers: "0.4.19", Deps: []revdep.IndexDep{
				{Name: "regex-syntax", Req: syntaxReq, Optional: optional},
				{Name: "regex-test", Req: "^0.1.0", Kind: "dev"},
			}},
		}
	}
	lockWith := func(syntax string, active bool) []CargoPackage {
		a := CargoPackage{Name: "regex-automata", Version: "0.4.18", Source: "registry"}
		if active {
			a.Dependencies = []string{"regex-syntax@" + syntax}
		}
		return []CargoPackage{
			{Name: "demo", Version: "0.1.0", Dependencies: []string{"regex-automata@0.4.18", "regex-syntax@" + syntax}},
			a,
			{Name: "regex-syntax", Version: syntax, Source: "registry"},
			{Name: "regex-test", Version: "0.1.0", Source: "registry"},
		}
	}

	tests := []struct {
		name    string
		index   map[string][]revdep.IndexVersion
		locked  []CargoPackage
		to      string
		want    []prerequisite
		wantErr error
	}{
		{
			name:   "requirement above the locked version raises it to the minimum",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", true), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.11", true),
			to:     "0.4.19",
			want:   []prerequisite{{crate: "regex-syntax", from: "0.8.11", to: "0.8.12", req: "^0.8.12"}},
		},
		{
			name:   "locked version already satisfies the requirement",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", true), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.12", true),
			to:     "0.4.19",
		},
		{
			name:   "optional dependency not activated is ignored",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", true), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.11", false),
			to:     "0.4.19",
		},
		{
			name:   "non-optional dependency counts even if the old entry did not list it",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", false), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.11", false),
			to:     "0.4.19",
			want:   []prerequisite{{crate: "regex-syntax", from: "0.8.11", to: "0.8.12", req: "^0.8.12"}},
		},
		{
			// A new SemVer line is locked alongside the old one; nothing to raise.
			name:   "requirement on an unlocked line needs nothing",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.9", true), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.11", true),
			to:     "0.4.19",
		},
		{
			name:   "target version missing from the index needs nothing",
			index:  map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", true), "regex-syntax": syntaxVersions},
			locked: lockWith("0.8.11", true),
			to:     "0.4.20",
		},
		{
			name: "yanked minimum is skipped",
			index: map[string][]revdep.IndexVersion{
				"regex-automata": automata("^0.8.12", true),
				"regex-syntax": {
					{Name: "regex-syntax", Vers: "0.8.11"},
					{Name: "regex-syntax", Vers: "0.8.12", Yanked: true},
					{Name: "regex-syntax", Vers: "0.8.13"},
				},
			},
			locked: lockWith("0.8.11", true),
			to:     "0.4.19",
			want:   []prerequisite{{crate: "regex-syntax", from: "0.8.11", to: "0.8.13", req: "^0.8.12"}},
		},
		{
			// A crate listed twice (normal and build) must satisfy both: the stricter
			// requirement wins, not whichever is listed first.
			name: "every requirement for a crate is honored",
			index: map[string][]revdep.IndexVersion{
				"regex-automata": {
					{Name: "regex-automata", Vers: "0.4.18"},
					{Name: "regex-automata", Vers: "0.4.19", Deps: []revdep.IndexDep{
						{Name: "regex-syntax", Req: "^0.8.12"},
						{Name: "regex-syntax", Req: "^0.8.13", Kind: "build"},
					}},
				},
				"regex-syntax": syntaxVersions,
			},
			locked: lockWith("0.8.11", true),
			to:     "0.4.19",
			want:   []prerequisite{{crate: "regex-syntax", from: "0.8.11", to: "0.8.13", req: "^0.8.12, ^0.8.13"}},
		},
		{
			// The old lock entry is gone (an earlier edit re-resolved the lock), so
			// activation is unknown and the optional dependency counts.
			name:  "optional dependency counts when the from entry is missing",
			index: map[string][]revdep.IndexVersion{"regex-automata": automata("^0.8.12", true), "regex-syntax": syntaxVersions},
			locked: []CargoPackage{
				{Name: "regex-automata", Version: "0.4.17", Source: "registry"},
				{Name: "regex-syntax", Version: "0.8.11", Source: "registry"},
			},
			to:   "0.4.19",
			want: []prerequisite{{crate: "regex-syntax", from: "0.8.11", to: "0.8.12", req: "^0.8.12"}},
		},
		{
			// combine 4.6 depends on bytes ^1 and, renamed as bytes_05, on bytes ^0.5.
			// Each local name is its own locked instance: with only bytes 1.x locked,
			// ^1 is satisfied and ^0.5 is a line cargo adds alongside, so nothing is
			// raised and no conflict is reported.
			name: "renamed dependency on another line is its own group",
			index: map[string][]revdep.IndexVersion{
				"regex-automata": {
					{Name: "regex-automata", Vers: "0.4.18"},
					{Name: "regex-automata", Vers: "0.4.19", Deps: []revdep.IndexDep{
						{Name: "bytes", Req: "^1", Optional: true},
						{Name: "bytes_05", Package: "bytes", Req: "^0.5", Optional: true},
					}},
				},
				"bytes": {
					{Name: "bytes", Vers: "0.5.6"},
					{Name: "bytes", Vers: "1.10.1"},
				},
			},
			locked: []CargoPackage{
				{Name: "regex-automata", Version: "0.4.18", Source: "registry", Dependencies: []string{"bytes@1.10.1"}},
				{Name: "bytes", Version: "1.10.1", Source: "registry"},
			},
			to: "0.4.19",
		},
		{
			name: "unsatisfiable requirement is an error",
			index: map[string][]revdep.IndexVersion{
				"regex-automata": automata("^0.8.99", true),
				"regex-syntax":   syntaxVersions,
			},
			locked:  lockWith("0.8.11", true),
			to:      "0.4.19",
			wantErr: ErrNoCompatibleVersion,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findPrerequisites(context.Background(), stubIndex(tt.index), tt.locked, "regex-automata", "0.4.18", tt.to)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// Test_findPrerequisites_heldByLockedVersion covers omnibump#273: a prerequisite
// that the target's locked version rules out at its new version is reported as
// held, so the caller lets it move with the target instead of raising it first.
func Test_findPrerequisites_heldByLockedVersion(t *testing.T) {
	registry := func(name, version string, deps ...string) CargoPackage {
		return CargoPackage{Name: name, Version: version, Source: "registry", Dependencies: deps}
	}
	// serde, serde_core and serde_derive are released together and pin each other
	// exactly. 1.0.229 is yanked, as on crates.io.
	family := map[string][]revdep.IndexVersion{
		"serde": {
			{Name: "serde", Vers: "1.0.228", Deps: []revdep.IndexDep{
				{Name: "serde_core", Req: "=1.0.228"},
				{Name: "serde_derive", Req: "^1", Optional: true},
			}},
			{Name: "serde", Vers: "1.0.229", Yanked: true, Deps: []revdep.IndexDep{
				{Name: "serde_core", Req: "=1.0.229"},
				{Name: "serde_derive", Req: "^1", Optional: true},
			}},
			{Name: "serde", Vers: "1.0.230", Deps: []revdep.IndexDep{
				{Name: "serde_core", Req: "=1.0.230"},
				{Name: "serde_derive", Req: "^1", Optional: true},
			}},
		},
		"serde_core": {
			{Name: "serde_core", Vers: "1.0.228", Deps: []revdep.IndexDep{{Name: "serde_derive", Req: "=1.0.228"}}},
			{Name: "serde_core", Vers: "1.0.229", Yanked: true, Deps: []revdep.IndexDep{{Name: "serde_derive", Req: "=1.0.229"}}},
			{Name: "serde_core", Vers: "1.0.230", Deps: []revdep.IndexDep{{Name: "serde_derive", Req: "=1.0.230"}}},
		},
		"serde_derive": {
			{Name: "serde_derive", Vers: "1.0.228"},
			{Name: "serde_derive", Vers: "1.0.229", Yanked: true},
			{Name: "serde_derive", Vers: "1.0.230"},
		},
	}
	familyLock := []CargoPackage{
		registry("serde", "1.0.228", "serde_core@1.0.228", "serde_derive@1.0.228"),
		registry("serde_core", "1.0.228", "serde_derive@1.0.228"),
		registry("serde_derive", "1.0.228"),
	}
	with := func(base map[string][]revdep.IndexVersion, name string, versions ...revdep.IndexVersion) map[string][]revdep.IndexVersion {
		out := map[string][]revdep.IndexVersion{name: versions}
		for k, v := range base {
			out[k] = v
		}
		return out
	}
	depVersions := []revdep.IndexVersion{
		{Name: "dep", Vers: "1.2.0"},
		{Name: "dep", Vers: "1.4.0"},
		{Name: "dep", Vers: "1.5.0"},
		{Name: "dep", Vers: "1.6.0"},
	}

	tests := []struct {
		name     string
		index    map[string][]revdep.IndexVersion
		locked   []CargoPackage
		crate    string
		from, to string
		want     []prerequisite
	}{
		{
			name:   "exact pin on the top of a family holds the next member",
			index:  family,
			locked: familyLock,
			crate:  "serde", from: "1.0.228", to: "1.0.230",
			want: []prerequisite{{crate: "serde_core", from: "1.0.228", to: "1.0.230", req: "=1.0.230", heldBy: "=1.0.228"}},
		},
		{
			name:   "exact pin further down the family holds the last member",
			index:  family,
			locked: familyLock,
			crate:  "serde_core", from: "1.0.228", to: "1.0.230",
			want: []prerequisite{{crate: "serde_derive", from: "1.0.228", to: "1.0.230", req: "=1.0.230", heldBy: "=1.0.228"}},
		},
		{
			// The crate that brings the family in accepts the new version at its
			// locked version, so the family's top is raised first as usual.
			name: "caret requirement of the locked version does not hold",
			index: with(family, "smithy",
				revdep.IndexVersion{Name: "smithy", Vers: "1.9.0", Deps: []revdep.IndexDep{{Name: "serde", Req: "^1.0.228"}}},
				revdep.IndexVersion{Name: "smithy", Vers: "1.10.0", Deps: []revdep.IndexDep{{Name: "serde", Req: "^1.0.229"}}},
			),
			locked: append([]CargoPackage{registry("smithy", "1.9.0", "serde@1.0.228")}, familyLock...),
			crate:  "smithy", from: "1.9.0", to: "1.10.0",
			want: []prerequisite{{crate: "serde", from: "1.0.228", to: "1.0.230", req: "^1.0.229"}},
		},
		{
			// Not only "=": any requirement of the locked version that excludes the
			// new version holds the dependency (here an upper bound).
			name: "upper bound of the locked version holds",
			index: map[string][]revdep.IndexVersion{
				"app": {
					{Name: "app", Vers: "1.0.0", Deps: []revdep.IndexDep{{Name: "dep", Req: ">=1.2, <1.5"}}},
					{Name: "app", Vers: "1.1.0", Deps: []revdep.IndexDep{{Name: "dep", Req: "^1.5"}}},
				},
				"dep": depVersions,
			},
			locked: []CargoPackage{registry("app", "1.0.0", "dep@1.4.0"), registry("dep", "1.4.0")},
			crate:  "app", from: "1.0.0", to: "1.1.0",
			want: []prerequisite{{crate: "dep", from: "1.4.0", to: "1.5.0", req: "^1.5", heldBy: ">=1.2, <1.5"}},
		},
		{
			// The locked version's exact pin is behind a feature that is off: its
			// lock entry does not list the dependency, so it holds nothing.
			name: "inactive optional requirement of the locked version does not hold",
			index: map[string][]revdep.IndexVersion{
				"app": {
					{Name: "app", Vers: "1.0.0", Deps: []revdep.IndexDep{{Name: "dep", Req: "=1.4.0", Optional: true}}},
					{Name: "app", Vers: "1.1.0", Deps: []revdep.IndexDep{{Name: "dep", Req: "^1.5"}}},
				},
				"dep": depVersions,
			},
			locked: []CargoPackage{registry("app", "1.0.0"), registry("dep", "1.4.0")},
			crate:  "app", from: "1.0.0", to: "1.1.0",
			want: []prerequisite{{crate: "dep", from: "1.4.0", to: "1.5.0", req: "^1.5"}},
		},
		{
			// An earlier edit re-resolved the lock and the "from" version is gone, so
			// nothing is known to hold the dependency.
			name: "version that is no longer locked does not hold",
			index: map[string][]revdep.IndexVersion{
				"app": {
					{Name: "app", Vers: "1.0.0", Deps: []revdep.IndexDep{{Name: "dep", Req: "=1.4.0"}}},
					{Name: "app", Vers: "1.1.0", Deps: []revdep.IndexDep{{Name: "dep", Req: "^1.5"}}},
				},
				"dep": depVersions,
			},
			locked: []CargoPackage{registry("app", "1.0.5", "dep@1.4.0"), registry("dep", "1.4.0")},
			crate:  "app", from: "1.0.0", to: "1.1.0",
			want: []prerequisite{{crate: "dep", from: "1.4.0", to: "1.5.0", req: "^1.5"}},
		},
		{
			// The locked version pins a renamed copy of the crate on another SemVer
			// line. That pin governs the other locked instance, not the one raised.
			name: "exact pin on a renamed instance of another line does not hold",
			index: map[string][]revdep.IndexVersion{
				"app": {
					{Name: "app", Vers: "1.0.0", Deps: []revdep.IndexDep{
						{Name: "dep", Req: "^1.2"},
						{Name: "dep_02", Package: "dep", Req: "=0.2.0"},
					}},
					{Name: "app", Vers: "1.1.0", Deps: []revdep.IndexDep{
						{Name: "dep", Req: "^1.5"},
						{Name: "dep_02", Package: "dep", Req: "=0.2.0"},
					}},
				},
				"dep": append([]revdep.IndexVersion{{Name: "dep", Vers: "0.2.0"}}, depVersions...),
			},
			locked: []CargoPackage{
				registry("app", "1.0.0", "dep@0.2.0", "dep@1.4.0"),
				registry("dep", "0.2.0"),
				registry("dep", "1.4.0"),
			},
			crate: "app", from: "1.0.0", to: "1.1.0",
			want: []prerequisite{{crate: "dep", from: "1.4.0", to: "1.5.0", req: "^1.5"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findPrerequisites(context.Background(), stubIndex(tt.index), tt.locked, tt.crate, tt.from, tt.to)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_requirementExcludes(t *testing.T) {
	tests := []struct {
		req, version string
		want         bool
	}{
		{"=1.0.228", "1.0.230", true},
		{"=1.0.228", "1.0.228", false},
		{"1", "1.0.230", false},
		{"~1.0.228", "1.1.0", true},
		{">=1.2, <1.5", "1.5.0", true},
		// Not known to exclude: nothing to read, or nothing that parses.
		{"", "1.0.230", false},
		{"not a requirement", "1.0.230", false},
		{"=1.0.228", "not a version", false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, requirementExcludes(tt.req, tt.version), "requirementExcludes(%q, %q)", tt.req, tt.version)
	}
}

func Test_prerequisiteSpec(t *testing.T) {
	p := prerequisite{crate: "regex-syntax", from: "0.8.11", to: "0.8.12"}
	tg := parseTarget(p.spec())
	require.Equal(t, target{name: "regex-syntax", version: "0.8.11", hasVersion: true, isPrecise: true, precise: "0.8.12"}, tg)
}

func Test_withVisiting(t *testing.T) {
	ctx := withVisiting(context.Background(), "a")
	ctx2 := withVisiting(ctx, "b")
	require.Equal(t, map[string]bool{"a": true}, visitingFrom(ctx), "the parent context must not see the child's entries")
	require.Equal(t, map[string]bool{"a": true, "b": true}, visitingFrom(ctx2))
}

func Test_indexClientShared(t *testing.T) {
	ctx := withIndexClient(context.Background())
	require.Same(t, indexClientFrom(ctx), indexClientFrom(ctx), "one run must share one index client")
	require.NotSame(t, indexClientFrom(context.Background()), indexClientFrom(context.Background()))
}

// Test_landPrerequisites_skipsInProgress checks the cycle guard: a prerequisite
// that is already being upgraded further up (here, the target of the run) is not
// raised again. No cargo is run: the lock is parsed from disk and the index is a
// stub, and the skipped prerequisite is the only one.
func Test_landPrerequisites_skipsInProgress(t *testing.T) {
	const automataIndex = `{"name":"regex-automata","vers":"0.4.18","deps":[{"name":"regex-syntax","req":"^0.8.5","kind":"normal","optional":false}],"yanked":false}
{"name":"regex-automata","vers":"0.4.19","deps":[{"name":"regex-syntax","req":"^0.8.12","kind":"normal","optional":false}],"yanked":false}
`
	const syntaxIndex = `{"name":"regex-syntax","vers":"0.8.11","deps":[],"yanked":false}
{"name":"regex-syntax","vers":"0.8.12","deps":[],"yanked":false}
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/re/ge/regex-automata":
			_, _ = w.Write([]byte(automataIndex))
		case "/re/ge/regex-syntax":
			_, _ = w.Write([]byte(syntaxIndex))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	orig := cratesIndexBaseURL
	cratesIndexBaseURL = srv.URL
	t.Cleanup(func() { cratesIndexBaseURL = orig })

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Cargo.lock"), `version = 4

[[package]]
name = "regex-automata"
version = "0.4.18"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["regex-syntax"]

[[package]]
name = "regex-syntax"
version = "0.8.11"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)

	ctx := withVisiting(withIndexClient(context.Background()), "regex-syntax")
	landed, broke, err := landPrerequisites(ctx, root, "regex-automata", "0.4.18", "0.4.19")
	require.NoError(t, err)
	require.False(t, landed, "a prerequisite already in progress must not be raised again")
	require.False(t, broke)
}

// serdeFamilyIndex serves index records shaped like the serde family: serde pins
// serde_core exactly, and serde_core pins serde_derive exactly.
func serdeFamilyIndex(t *testing.T) {
	t.Helper()
	records := map[string]string{
		"/se/rd/serde": `{"name":"serde","vers":"1.0.228","deps":[{"name":"serde_core","req":"=1.0.228","kind":"normal","optional":false},{"name":"serde_derive","req":"^1","kind":"normal","optional":true}],"yanked":false}
{"name":"serde","vers":"1.0.230","deps":[{"name":"serde_core","req":"=1.0.230","kind":"normal","optional":false},{"name":"serde_derive","req":"^1","kind":"normal","optional":true}],"yanked":false}
`,
		"/se/rd/serde_core": `{"name":"serde_core","vers":"1.0.228","deps":[{"name":"serde_derive","req":"=1.0.228","kind":"normal","optional":false,"target":"cfg(any())"}],"yanked":false}
{"name":"serde_core","vers":"1.0.230","deps":[{"name":"serde_derive","req":"=1.0.230","kind":"normal","optional":false,"target":"cfg(any())"}],"yanked":false}
`,
		"/se/rd/serde_derive": `{"name":"serde_derive","vers":"1.0.228","deps":[],"yanked":false}
{"name":"serde_derive","vers":"1.0.230","deps":[],"yanked":false}
`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := records[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	orig := cratesIndexBaseURL
	cratesIndexBaseURL = srv.URL
	t.Cleanup(func() { cratesIndexBaseURL = orig })
}

// serdeFamilyLock is a Cargo.lock holding the serde family at 1.0.228 under the
// given local crate.
func serdeFamilyLock(local string) string {
	return `version = 4

[[package]]
name = "` + local + `"
version = "0.1.0"
dependencies = ["serde", "serde_derive"]

[[package]]
name = "serde"
version = "1.0.228"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["serde_core", "serde_derive"]

[[package]]
name = "serde_core"
version = "1.0.228"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["serde_derive"]

[[package]]
name = "serde_derive"
version = "1.0.228"
source = "registry+https://github.com/rust-lang/crates.io-index"
`
}

// Test_landPrerequisites_heldMovesWithTarget checks omnibump#273 without the
// registry: the members of a family that pin each other exactly are not raised
// ahead of the crate that requires them (cargo cannot move serde_derive while the
// locked serde_core pins it), so no `cargo update` runs for them. Landing one
// would need the crates.io registry, which the stub lock cannot reach, so a
// passing run also shows none was attempted. The only cargo call is the offline
// `cargo metadata --no-deps` that lists the workspace manifests.
func Test_landPrerequisites_heldMovesWithTarget(t *testing.T) {
	t.Run("nothing else holds the family", func(t *testing.T) {
		serdeFamilyIndex(t)
		root := t.TempDir()
		const manifest = `[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
serde = { version = "1", features = ["derive"] }
serde_derive = "1"
`
		writeFile(t, filepath.Join(root, "Cargo.toml"), manifest)
		writeFile(t, filepath.Join(root, "src", "lib.rs"), "")
		writeFile(t, filepath.Join(root, "Cargo.lock"), serdeFamilyLock("demo"))

		landed, broke, err := landPrerequisites(withIndexClient(context.Background()), root, "serde", "1.0.228", "1.0.230")
		require.NoError(t, err)
		require.False(t, landed, "the family moves with serde; nothing is landed ahead of it")
		require.False(t, broke)

		got, err := os.ReadFile(filepath.Join(root, "Cargo.toml"))
		require.NoError(t, err)
		require.Equal(t, manifest, string(got), "a requirement that already allows the new version is left alone")
		lock, err := os.ReadFile(filepath.Join(root, "Cargo.lock"))
		require.NoError(t, err)
		require.Equal(t, serdeFamilyLock("demo"), string(lock))
	})

	// A manifest pin on a held member would make serde's own update fail, and
	// nothing else would widen it: the member is not raised through the usual
	// reverse-dependency path. The pin is workspace-inherited so the edit is a
	// plain rewrite of the root manifest (no `cargo add`).
	t.Run("a manifest pin on a held member is widened", func(t *testing.T) {
		serdeFamilyIndex(t)
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "Cargo.toml"), `[workspace]
members = ["member"]
resolver = "2"

[workspace.dependencies]
serde = { version = "1", features = ["derive"] }
# Pinned exactly; review every update.
serde_derive = "=1.0.228"
`)
		writeFile(t, filepath.Join(root, "member", "Cargo.toml"), `[package]
name = "member"
version = "0.1.0"
edition = "2021"

[dependencies]
serde = { workspace = true }
serde_derive = { workspace = true }
`)
		writeFile(t, filepath.Join(root, "member", "src", "lib.rs"), "")
		writeFile(t, filepath.Join(root, "Cargo.lock"), serdeFamilyLock("member"))

		landed, broke, err := landPrerequisites(withIndexClient(context.Background()), root, "serde", "1.0.228", "1.0.230")
		require.NoError(t, err)
		require.True(t, landed, "the manifest changed, so the caller must re-read the project")
		require.False(t, broke)

		got, err := os.ReadFile(filepath.Join(root, "Cargo.toml"))
		require.NoError(t, err)
		require.Contains(t, string(got), `serde_derive = "=1.0.230"`, "the exact pin stays exact, on the version serde 1.0.230 needs")
		require.Contains(t, string(got), `serde = { version = "1", features = ["derive"] }`)
		require.Contains(t, string(got), "# Pinned exactly; review every update.")
	})
}

// Dependency tables for scaffoldSerdeFamily. Both bring in serde_spanned, a second
// dependent of serde_core.
const (
	// serdeDirectDeps uses serde directly, with its derive macros.
	serdeDirectDeps = `serde = { version = "1", features = ["derive"] }
serde_spanned = { version = "1", features = ["serde"] }
`
	// serdeTransitiveDeps reaches serde only through serde_urlencoded.
	serdeTransitiveDeps = `serde_urlencoded = "0.7"
serde_spanned = { version = "1", features = ["serde"] }
`
)

// scaffoldSerdeFamily writes a crate with the given [dependencies] table, locked
// at old releases: serde, serde_core and serde_derive at 1.0.221 (each pins the
// next exactly) and serde_spanned at 1.0.1, the last release that accepts
// serde_core 1.0.221 (1.0.2 requires ^1.0.225). Needs network access.
func scaffoldSerdeFamily(t *testing.T, dependencies string) string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Cargo.toml"), `[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
`+dependencies)
	writeFile(t, filepath.Join(root, "src", "lib.rs"), "")
	generateLockfile(t, root)
	require.NoError(t, runCargoUpdate(ctx, root, []string{"serde_spanned"}, "--precise", "1.0.1"))
	require.NoError(t, runCargoUpdate(ctx, root, []string{"serde"}, "--precise", "1.0.221"))

	base, err := GetCurrentPackages(ctx, root)
	require.NoError(t, err)
	for _, crate := range []string{"serde", "serde_core", "serde_derive"} {
		require.Equal(t, "1.0.221", lockedVersion(base, crate), "fixture: %s", crate)
	}
	require.Equal(t, "1.0.1", lockedVersion(base, "serde_spanned"), "fixture: serde_spanned")
	return root
}

// Test_LockstepFamilyMovesTogether is an end-to-end check of omnibump#273. serde,
// serde_core and serde_derive pin each other exactly, so cargo can only move them
// in one update, started from the top of the family. Raising serde_derive (or
// serde_core) on its own first, as every prerequisite used to be, fails because
// the locked version of its parent still pins the old one. Needs network access.
func Test_LockstepFamilyMovesTogether(t *testing.T) {
	tests := []struct {
		name         string
		dependencies string
		packages     map[string]*Package
		// family is the exact version the three crates must land on, or "" when a
		// floor lets them advance past the request.
		family string
	}{
		{
			// The form a prerequisite is landed in (prerequisite.spec).
			name:         "family pinned precisely",
			dependencies: serdeDirectDeps,
			packages:     map[string]*Package{"serde@1.0.221": {Name: "serde@1.0.221", Version: "1.0.225", Index: 0}},
			family:       "1.0.225",
		},
		{
			name:         "family requested as a floor",
			dependencies: serdeDirectDeps,
			packages:     map[string]*Package{"serde": {Name: "serde", Version: "1.0.225", Index: 0}},
		},
		{
			name:         "member in the middle of the family requested",
			dependencies: serdeDirectDeps,
			packages:     map[string]*Package{"serde_core": {Name: "serde_core", Version: "1.0.225", Index: 0}},
		},
		{
			// serde_spanned 1.0.2 requires serde_core ^1.0.225: the family is reached
			// as a prerequisite, through a crate that only depends on its middle.
			name:         "family raised as a prerequisite",
			dependencies: serdeDirectDeps,
			packages:     map[string]*Package{"serde_spanned": {Name: "serde_spanned", Version: "1.0.2", Index: 0}},
			family:       "1.0.225",
		},
		{
			// No workspace crate depends on serde, so the plan has no boundary to pin
			// and only the floor advance lands it. That advance is a plain `cargo
			// update`, which leaves serde in place: serde_spanned keeps serde_core at
			// its old version, and only the old serde accepts that. The precise pin
			// to the floor (pinToFloor) moves the family.
			name:         "family top that is only a transitive dependency",
			dependencies: serdeTransitiveDeps,
			packages:     map[string]*Package{"serde": {Name: "serde", Version: "1.0.225", Index: 0}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cargoRoot := scaffoldSerdeFamily(t, tt.dependencies)
			manifestPath := filepath.Join(cargoRoot, "Cargo.toml")
			origManifest, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			base, err := GetCurrentPackages(context.Background(), cargoRoot)
			require.NoError(t, err)

			require.NoError(t, DoUpdate(context.Background(), tt.packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

			updated, err := GetCurrentPackages(context.Background(), cargoRoot)
			require.NoError(t, err)
			serde := lockedVersion(updated, "serde")
			if tt.family != "" {
				require.Equal(t, tt.family, serde)
			}
			require.True(t, satisfiesFloor([]string{serde}, "1.0.225"), "serde must reach 1.0.225, got %s", serde)
			require.Equal(t, serde, lockedVersion(updated, "serde_core"), "serde_core moves with serde")
			require.Equal(t, serde, lockedVersion(updated, "serde_derive"), "serde_derive moves with serde")

			if _, ok := tt.packages["serde_spanned"]; ok {
				spanned := lockedVersion(updated, "serde_spanned")
				require.True(t, satisfiesFloor([]string{spanned}, "1.0.2"), "serde_spanned must reach 1.0.2, got %s", spanned)
			}

			manifest, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			require.Equal(t, string(origManifest), string(manifest), "an in-line bump edits no manifest")
		})
	}
}

// Test_LockstepFamilyMemberPinnedInManifest checks that a manifest pin on a
// member of a lockstep family does not stop the family from moving: requesting
// only serde also rewrites the exact serde_derive pin, which serde's own `cargo
// update` could not get past. Needs network access.
func Test_LockstepFamilyMemberPinnedInManifest(t *testing.T) {
	cargoRoot := scaffoldSerdeFamily(t, serdeDirectDeps+`serde_derive = "=1.0.221"
`)
	base, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)

	packages := map[string]*Package{"serde": {Name: "serde", Version: "1.0.225", Index: 0}}
	require.NoError(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

	updated, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)
	for _, crate := range []string{"serde", "serde_core", "serde_derive"} {
		require.Equal(t, "1.0.225", lockedVersion(updated, crate), crate)
	}

	manifest, err := os.ReadFile(filepath.Join(cargoRoot, "Cargo.toml"))
	require.NoError(t, err)
	require.Contains(t, string(manifest), `serde_derive = "=1.0.225"`, "the exact pin stays exact, on the version now locked")
	require.Contains(t, string(manifest), `serde = { version = "1", features = ["derive"] }`)
}

// Test_FloorSurvivesMSRVAwareAdvance checks that a floor request is not undone by
// its own floor advance. The crate declares an old rust-version and opts into the
// MSRV-aware resolver, so a plain `cargo update` prefers serde 1.0.228 (the last
// release whose rust-version it meets) and moves serde back down from the 1.0.230
// the plan had just pinned. Landing the serde family at all is omnibump#273.
// Needs network access.
func Test_FloorSurvivesMSRVAwareAdvance(t *testing.T) {
	cargoRoot := t.TempDir()
	writeFile(t, filepath.Join(cargoRoot, "Cargo.toml"), `[package]
name = "demo"
version = "0.1.0"
edition = "2021"
rust-version = "1.60"
resolver = "3"

[dependencies]
serde = { version = "1", features = ["derive"] }
`)
	writeFile(t, filepath.Join(cargoRoot, "src", "lib.rs"), "")
	generateLockfile(t, cargoRoot)

	base, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)
	require.Equal(t, "1.0.228", lockedVersion(base, "serde"), "fixture: the resolver must hold serde at the last release for Rust 1.60")

	packages := map[string]*Package{"serde": {Name: "serde", Version: "1.0.230", Index: 0}}
	require.NoError(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

	updated, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)
	serde := lockedVersion(updated, "serde")
	require.True(t, satisfiesFloor([]string{serde}, "1.0.230"), "serde must stay at the requested floor, got %s", serde)
	require.Equal(t, serde, lockedVersion(updated, "serde_core"), "serde_core moves with serde")
	require.Equal(t, serde, lockedVersion(updated, "serde_derive"), "serde_derive moves with serde")
}

// scaffoldExactPinnedRegex writes a crate shaped like cg-pcre2: regex-automata and
// regex-syntax both pinned exactly, at versions where regex-automata 0.4.19 needs a
// newer regex-syntax (^0.8.12) than the pin allows. Needs network access.
func scaffoldExactPinnedRegex(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Cargo.toml"), `[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
regex-automata = { version = "=0.4.18", default-features = false, features = ["std", "syntax", "meta"] }
regex-syntax = { version = "=0.8.11", default-features = false, features = ["std"] }
`)
	writeFile(t, filepath.Join(root, "src", "lib.rs"), "")
	generateLockfile(t, root)
	return root
}

// Test_ExactPinnedPrerequisite is an end-to-end check of AUTO-2274 / omnibump#268:
// requesting only regex-automata@0.4.19 must also raise the exactly-pinned
// regex-syntax to the lowest version 0.4.19 accepts, and the result must not
// depend on the order the crates are listed in. Needs network access.
func Test_ExactPinnedPrerequisite(t *testing.T) {
	orders := map[string]map[string]*Package{
		"target only": {
			"regex-automata": {Name: "regex-automata", Version: "0.4.19", Index: 0},
		},
		"target listed before its prerequisite": {
			"regex-automata": {Name: "regex-automata", Version: "0.4.19", Index: 0},
			"regex-syntax":   {Name: "regex-syntax", Version: "0.8.12", Index: 1},
		},
	}
	for name, packages := range orders {
		t.Run(name, func(t *testing.T) {
			cargoRoot := scaffoldExactPinnedRegex(t)
			base, err := GetCurrentPackages(context.Background(), cargoRoot)
			require.NoError(t, err)
			require.Equal(t, "0.4.18", lockedVersion(base, "regex-automata"))
			require.Equal(t, "0.8.11", lockedVersion(base, "regex-syntax"))

			require.NoError(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

			updated, err := GetCurrentPackages(context.Background(), cargoRoot)
			require.NoError(t, err)
			require.Equal(t, "0.4.19", lockedVersion(updated, "regex-automata"))
			require.Equal(t, "0.8.12", lockedVersion(updated, "regex-syntax"), "regex-syntax must land at the minimum regex-automata 0.4.19 accepts")

			// AUTO-2276: the exact pins stay exact, on the versions now locked.
			manifest, err := os.ReadFile(filepath.Join(cargoRoot, "Cargo.toml"))
			require.NoError(t, err)
			require.Contains(t, string(manifest), `regex-automata = { version = "=0.4.19", default-features = false, features = ["std", "syntax", "meta"] }`)
			require.Contains(t, string(manifest), `regex-syntax = { version = "=0.8.12", default-features = false, features = ["std"] }`)
		})
	}
}

// Test_ExactPinnedWorkspaceInherited checks AUTO-2276 for workspace-inherited
// dependencies in the plain-string form: exact pins in the root
// [workspace.dependencies] table are rewritten as exact pins on the versions that
// land, and the lock matches. Needs network access.
func Test_ExactPinnedWorkspaceInherited(t *testing.T) {
	cargoRoot := t.TempDir()
	writeFile(t, filepath.Join(cargoRoot, "Cargo.toml"), `[workspace]
members = ["member"]
resolver = "2"

[workspace.dependencies]
# Pinned exactly; review every update.
regex-automata = "=0.4.18"
regex-syntax = "=0.8.11"
`)
	writeFile(t, filepath.Join(cargoRoot, "member", "Cargo.toml"), `[package]
name = "member"
version = "0.1.0"
edition = "2021"

[dependencies]
regex-automata = { workspace = true }
regex-syntax = { workspace = true }
`)
	writeFile(t, filepath.Join(cargoRoot, "member", "src", "lib.rs"), "")
	generateLockfile(t, cargoRoot)

	base, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)
	packages := map[string]*Package{"regex-automata": {Name: "regex-automata", Version: "0.4.19", Index: 0}}
	require.NoError(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

	root, err := os.ReadFile(filepath.Join(cargoRoot, "Cargo.toml"))
	require.NoError(t, err)
	require.Contains(t, string(root), `regex-automata = "=0.4.19"`)
	require.Contains(t, string(root), `regex-syntax = "=0.8.12"`)
	require.Contains(t, string(root), "# Pinned exactly; review every update.")

	updated, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)
	require.Equal(t, "0.4.19", lockedVersion(updated, "regex-automata"))
	require.Equal(t, "0.8.12", lockedVersion(updated, "regex-syntax"))
}

// Test_ExactPinWithLaterFeature is an end-to-end check of AUTO-2275 / omnibump#267:
// widening an exact pin whose declaration enables a feature the crate's X.0.0
// release lacked (memchr's "std" arrived after 2.0.0). Writing the truncated caret
// "2" made `cargo add` validate features against 2.0.0 and fail; the widened
// requirement must start at the requested version and keep the declaration's
// features. The pin stays exact (AUTO-2276), so `cargo add memchr@=2.8.4` checks
// the features against 2.8.4 itself. Needs network access.
func Test_ExactPinWithLaterFeature(t *testing.T) {
	root := t.TempDir()
	manifestPath := filepath.Join(root, "Cargo.toml")
	writeFile(t, manifestPath, `[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
memchr = { version = "=2.8.3", default-features = false, features = ["std"] }
`)
	writeFile(t, filepath.Join(root, "src", "lib.rs"), "")
	generateLockfile(t, root)

	base, err := GetCurrentPackages(context.Background(), root)
	require.NoError(t, err)
	require.Equal(t, "2.8.3", lockedVersion(base, "memchr"))

	packages := map[string]*Package{"memchr": {Name: "memchr", Version: "2.8.4", Index: 0}}
	require.NoError(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: root}))

	updated, err := GetCurrentPackages(context.Background(), root)
	require.NoError(t, err)
	require.Equal(t, "2.8.4", lockedVersion(updated, "memchr"))

	manifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.Contains(t, string(manifest), `memchr = { version = "=2.8.4", default-features = false, features = ["std"] }`)
}

// Test_FailedUpdateRestoresProject checks that when a later package in the run
// fails, the edits an earlier package already made (a rewritten Cargo.toml
// constraint and a moved lock) are rolled back. Needs network access.
func Test_FailedUpdateRestoresProject(t *testing.T) {
	cargoRoot := scaffoldRandCrate(t)
	manifestPath := filepath.Join(cargoRoot, "Cargo.toml")
	lockPath := filepath.Join(cargoRoot, "Cargo.lock")
	origManifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	origLock, err := os.ReadFile(lockPath)
	require.NoError(t, err)

	orig := checkBuild
	checkBuild = func(context.Context, string) (string, error) { return "", nil }
	defer func() { checkBuild = orig }()

	// rand 0.8 -> 0.9 rewrites the manifest; rand_core@99.0.0 does not exist, so the
	// second package fails after the first has landed.
	packages := map[string]*Package{
		"rand":      {Name: "rand", Version: "0.9.0", Index: 0},
		"rand_core": {Name: "rand_core", Version: "99.0.0", Index: 1},
	}
	base, err := GetCurrentPackages(context.Background(), cargoRoot)
	require.NoError(t, err)

	require.Error(t, DoUpdate(context.Background(), packages, base, &UpdateConfig{CargoRoot: cargoRoot}))

	gotManifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.Equal(t, string(origManifest), string(gotManifest), "Cargo.toml must be restored")
	gotLock, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, string(origLock), string(gotLock), "Cargo.lock must be restored")
}
