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
