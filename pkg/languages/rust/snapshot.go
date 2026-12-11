/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package rust

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/chainguard-dev/clog"
)

// projectSnapshot holds the original contents of the files an update can edit:
// Cargo.lock and every workspace manifest (the members' Cargo.toml files and the
// workspace root's, where [workspace.dependencies] lives).
type projectSnapshot struct {
	files map[string][]byte
	modes map[string]os.FileMode
}

// snapshotProject records the files an update can edit, so a failed update can
// put them back. It is best-effort: a file that cannot be read is left out (and
// so is never restored, with a warning saying so), and a workspace whose layout cannot be read falls back
// to the root manifest and lock.
func snapshotProject(ctx context.Context, cargoRoot string) *projectSnapshot {
	log := clog.FromContext(ctx)

	paths := []string{
		filepath.Join(cargoRoot, "Cargo.lock"),
		filepath.Join(cargoRoot, "Cargo.toml"),
	}
	members, workspaceRoot, err := workspaceLayout(ctx, cargoRoot)
	if err != nil {
		log.Warnf("could not read the workspace layout to snapshot manifests; only the root files will be restored on failure: %v", err)
	} else {
		if workspaceRoot != "" {
			paths = append(paths, filepath.Join(workspaceRoot, "Cargo.toml"))
		}
		for _, m := range members {
			paths = append(paths, m.manifestPath)
		}
	}

	snap := &projectSnapshot{files: map[string][]byte{}, modes: map[string]os.FileMode{}}
	for _, p := range paths {
		p = filepath.Clean(p)
		if _, ok := snap.files[p]; ok {
			continue
		}
		info, err := os.Stat(p) // #nosec G703 - paths are this project's own manifests, as reported by cargo
		if errors.Is(err, os.ErrNotExist) {
			continue // nothing to restore; a workspace may have no root manifest of its own
		}
		if err != nil {
			log.Warnf("could not snapshot %s (%v); it will not be restored if the update fails", p, err)
			continue
		}
		data, err := os.ReadFile(p) // #nosec G304 G703 - paths are this project's own manifests, as reported by cargo
		if err != nil {
			log.Warnf("could not snapshot %s (%v); it will not be restored if the update fails", p, err)
			continue
		}
		snap.files[p] = data
		snap.modes[p] = info.Mode().Perm()
	}
	return snap
}

// restore writes every snapshotted file back if it changed. It returns the
// joined errors of any file it could not restore.
func (s *projectSnapshot) restore(ctx context.Context) error {
	log := clog.FromContext(ctx)
	var errs []error
	for p, want := range s.files {
		if got, err := os.ReadFile(p); err == nil && string(got) == string(want) { // #nosec G304 G703 - see snapshotProject
			continue
		}
		if err := os.WriteFile(p, want, s.modes[p]); err != nil { // #nosec G306 G703 - restores a file snapshotProject read, with its original mode
			errs = append(errs, err)
			continue
		}
		log.Infof("Restored %s", p)
	}
	return errors.Join(errs...)
}
