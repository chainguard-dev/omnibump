/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package golang

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
	"golang.org/x/mod/modfile"
)

// withGraphResolverStub stubs both go list lookups: the version query resolver
// echoes the requested version, and the build-list resolver returns graphOut
// for graphModule. When graphOut is empty the build-list lookup fails, which
// stands for a module that is not in the module graph.
func withGraphResolverStub(t *testing.T, graphModule, graphOut string) {
	t.Helper()
	origList := resolveListCommand
	origGraph := resolveGraphVersionCommand
	resolveListCommand = func(_ context.Context, _, query string) commander {
		parts := strings.SplitN(query, "@", 2)
		out := query
		if len(parts) == 2 {
			out = parts[0] + " " + parts[1]
		}
		return &fakeCmd{out: []byte(out)}
	}
	resolveGraphVersionCommand = func(_ context.Context, _, modulePath string) commander {
		if modulePath != "" && modulePath == graphModule && graphOut != "" {
			return &fakeCmd{out: []byte(graphOut + "\n")}
		}
		return &fakeCmd{err: errors.New("not in build list")}
	}
	t.Cleanup(func() {
		resolveListCommand = origList
		resolveGraphVersionCommand = origGraph
	})
}

func graphTestModFile(t *testing.T) *modfile.File {
	t.Helper()
	f, err := modfile.Parse("go.mod", []byte("module example.com/test\n\ngo 1.25\n\nrequire example.com/dep v1.0.0\n"), nil)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}
	return f
}

func TestResolveAndFilterPackages_GraphAbsentModule(t *testing.T) {
	tests := []struct {
		name        string
		graphOut    string
		requested   string
		force       bool
		wantInclude bool
	}{
		{
			name:        "graph version newer than requested is skipped",
			graphOut:    "v1.2.0",
			requested:   "v1.1.0",
			wantInclude: false,
		},
		{
			name:        "graph version equal to requested is skipped",
			graphOut:    "v1.2.0",
			requested:   "v1.2.0",
			wantInclude: false,
		},
		{
			name:        "requested newer than graph version is included",
			graphOut:    "v1.2.0",
			requested:   "v1.3.0",
			wantInclude: true,
		},
		{
			name:        "module absent from build list is still added",
			graphOut:    "",
			requested:   "v1.1.0",
			wantInclude: true,
		},
		{
			name:        "force allows the lower pin",
			graphOut:    "v1.2.0",
			requested:   "v1.1.0",
			force:       true,
			wantInclude: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withGraphResolverStub(t, "example.com/m", tt.graphOut)
			modFile := graphTestModFile(t)
			before, err := modFile.Format()
			if err != nil {
				t.Fatalf("format go.mod: %v", err)
			}
			packages := map[string]*Package{
				"example.com/m": {Name: "example.com/m", Version: tt.requested, Force: tt.force},
			}
			filtered, err := resolveAndFilterPackages(t.Context(), packages, modFile, t.TempDir())
			if err != nil {
				t.Fatalf("resolveAndFilterPackages() error = %v", err)
			}
			_, got := filtered["example.com/m"]
			if got != tt.wantInclude {
				t.Errorf("example.com/m included = %v, want %v", got, tt.wantInclude)
			}
			after, err := modFile.Format()
			if err != nil {
				t.Fatalf("format go.mod: %v", err)
			}
			if string(after) != string(before) {
				t.Errorf("go.mod changed during filtering:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// cmdFunc adapts a function to the commander interface.
type cmdFunc func() ([]byte, error)

func (f cmdFunc) CombinedOutput() ([]byte, error) { return f() }

func TestDoUpdate_RejectsCollateralDowngrade(t *testing.T) {
	const initialMod = `module example.com/test

go 1.25

require (
	example.com/dep v1.0.0
	example.com/other v1.9.0
)
`
	tests := []struct {
		name       string
		afterGoGet string
		wantErr    bool
	}{
		{
			name: "collateral downgrade fails the run",
			afterGoGet: `module example.com/test

go 1.25

require (
	example.com/dep v1.0.0
	example.com/new v1.0.0
	example.com/other v1.5.0
)
`,
			wantErr: true,
		},
		{
			name: "unchanged and removed modules pass",
			afterGoGet: `module example.com/test

go 1.25

require (
	example.com/dep v1.0.0
	example.com/new v1.0.0
)
`,
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withGraphResolverStub(t, "", "")
			tmpdir := t.TempDir()
			goModPath := filepath.Join(tmpdir, "go.mod")
			if err := os.WriteFile(goModPath, []byte(initialMod), 0o600); err != nil {
				t.Fatalf("write go.mod: %v", err)
			}

			origCmd := commandContext
			t.Cleanup(func() { commandContext = origCmd })
			commandContext = func(_ context.Context, _ string, name string, args ...string) commander {
				key := strings.Join(append([]string{name}, args...), " ")
				if key == "go get example.com/new@v1.0.0" {
					return cmdFunc(func() ([]byte, error) {
						if err := os.WriteFile(goModPath, []byte(tt.afterGoGet), 0o600); err != nil {
							return nil, err
						}
						return nil, nil
					})
				}
				return cmdFunc(func() ([]byte, error) {
					return []byte("unexpected command: " + key), errors.New("unexpected command")
				})
			}

			packages := map[string]*Package{
				"example.com/new": {Name: "example.com/new", Version: "v1.0.0"},
			}
			_, err := DoUpdate(t.Context(), packages, &UpdateConfig{Modroot: tmpdir, GoVersion: "1.25"})
			if tt.wantErr {
				if !errors.Is(err, ErrPackageDowngrade) {
					t.Fatalf("DoUpdate() error = %v, want ErrPackageDowngrade", err)
				}
				if !strings.Contains(err.Error(), "example.com/other") {
					t.Errorf("error %q does not name the lowered module example.com/other", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("DoUpdate() unexpected error = %v", err)
			}
		})
	}
}

func TestCheckCollateralDowngrades(t *testing.T) {
	orig := []byte(`module example.com/test

go 1.25

require (
	example.com/a v1.0.0
	example.com/b v1.9.0
)
`)
	downgraded, err := modfile.Parse("go.mod", []byte(`module example.com/test

go 1.25

require (
	example.com/a v1.0.0
	example.com/b v1.5.0
)
`), nil)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}

	t.Run("lowered module fails unless forced", func(t *testing.T) {
		err := checkCollateralDowngrades(orig, downgraded, map[string]*Package{
			"example.com/a": {Name: "example.com/a", Version: "v1.0.0"},
		})
		if !errors.Is(err, ErrPackageDowngrade) {
			t.Fatalf("error = %v, want ErrPackageDowngrade", err)
		}
		if !strings.Contains(err.Error(), "example.com/b was downgraded from v1.9.0 to v1.5.0") {
			t.Errorf("unexpected error message: %v", err)
		}
	})

	t.Run("forced downgrade passes", func(t *testing.T) {
		err := checkCollateralDowngrades(orig, downgraded, map[string]*Package{
			"example.com/b": {Name: "example.com/b", Version: "v1.5.0", Force: true},
		})
		if err != nil {
			t.Fatalf("unexpected error = %v", err)
		}
	})
}

// writeProxyModule writes one module version in the GOPROXY file layout.
func writeProxyModule(t *testing.T, proxyDir, modPath, version, goMod string, files map[string]string) {
	t.Helper()
	vdir := filepath.Join(proxyDir, filepath.FromSlash(modPath), "@v")
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatalf("mkdir proxy dir: %v", err)
	}
	info := fmt.Sprintf(`{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, version)
	if err := os.WriteFile(filepath.Join(vdir, version+".info"), []byte(info), 0o600); err != nil {
		t.Fatalf("write .info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(vdir, version+".mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write .mod: %v", err)
	}
	list, err := os.OpenFile(filepath.Join(vdir, "list"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open list: %v", err)
	}
	if _, err := list.WriteString(version + "\n"); err != nil {
		t.Fatalf("write list: %v", err)
	}
	if err := list.Close(); err != nil {
		t.Fatalf("close list: %v", err)
	}

	zf, err := os.Create(filepath.Join(vdir, version+".zip"))
	if err != nil {
		t.Fatalf("create .zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	for name, content := range files {
		w, err := zw.Create(modPath + "@" + version + "/" + name)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := zf.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}
}

// TestGraphGuard_LocalProxyFixtures runs the real go commands against a
// file:// module proxy, so it needs no network. The main go.mod omits
// example.com/m, but its dependency example.com/dep selects
// example.com/m@v1.2.0 in the module graph. This is the fixture from issue
// #274: pinning a module that is absent from go.mod but in the graph.
func TestGraphGuard_LocalProxyFixtures(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go command not found")
	}
	proxyDir := t.TempDir()
	for _, v := range []string{"v1.1.0", "v1.2.0", "v1.3.0"} {
		writeProxyModule(t, proxyDir, "example.com/m", v,
			"module example.com/m\n\ngo 1.22\n",
			map[string]string{"m.go": "package m\n\nconst V = " + v + "\n"})
	}
	writeProxyModule(t, proxyDir, "example.com/dep", "v1.0.0",
		"module example.com/dep\n\ngo 1.22\n\nrequire example.com/m v1.2.0\n",
		map[string]string{"dep.go": "package dep\n\nimport \"example.com/m\"\n\nconst V = m.V\n"})

	t.Setenv("GOPROXY", "file://"+proxyDir)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOTOOLCHAIN", "local")

	const goMod = `module example.com/test

go 1.22

require example.com/dep v1.0.0
`
	tests := []struct {
		name        string
		requested   string
		wantChanged bool
	}{
		{name: "lower than graph version leaves go.mod unchanged", requested: "v1.1.0", wantChanged: false},
		{name: "equal to graph version leaves go.mod unchanged", requested: "v1.2.0", wantChanged: false},
		{name: "higher than graph version updates go.mod", requested: "v1.3.0", wantChanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			goModPath := filepath.Join(dir, "go.mod")
			if err := os.WriteFile(goModPath, []byte(goMod), 0o600); err != nil {
				t.Fatalf("write go.mod: %v", err)
			}
			g := &Golang{}
			err := g.Update(t.Context(), &languages.UpdateConfig{
				RootDir: dir,
				Dependencies: []languages.Dependency{
					{Name: "example.com/m", Version: tt.requested},
				},
			})
			if err != nil {
				t.Fatalf("Update() error = %v", err)
			}
			got, err := os.ReadFile(goModPath)
			if err != nil {
				t.Fatalf("read go.mod: %v", err)
			}
			if !tt.wantChanged {
				if string(got) != goMod {
					t.Errorf("go.mod changed, want unchanged:\n%s", got)
				}
				return
			}
			if !strings.Contains(string(got), "example.com/m "+tt.requested) {
				t.Errorf("go.mod does not contain example.com/m %s:\n%s", tt.requested, got)
			}
		})
	}
}
