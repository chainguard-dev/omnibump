/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package rust

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/omnibump/pkg/languages/rust/revdep"
)

// indexFetch returns every published version of a crate with its dependency
// requirements, as recorded in the crates.io sparse index.
type indexFetch func(ctx context.Context, name string) ([]revdep.IndexVersion, error)

// indexClientKey carries one crates.io index client through a DoUpdate or
// RecommendStrategy run, so its per-crate cache is shared by every version lookup,
// prerequisite check and reverse-dependency plan in the run instead of refetching
// the same index entries.
type indexClientKey struct{}

// withIndexClient returns a context carrying a fresh index client for one run.
func withIndexClient(ctx context.Context) context.Context {
	return context.WithValue(ctx, indexClientKey{}, newIndexClient())
}

// indexClientFrom returns the run's index client, or a new one when the context
// carries none (a direct call outside such a run).
func indexClientFrom(ctx context.Context) *revdep.Client {
	if c, ok := ctx.Value(indexClientKey{}).(*revdep.Client); ok {
		return c
	}
	return newIndexClient()
}

// newIndexClient returns a client for the crates.io sparse index (or the stub
// cratesIndexBaseURL points at in tests).
func newIndexClient() *revdep.Client {
	return revdep.NewClient(cratesIndexBaseURL+"/", indexHTTPClient)
}

// prerequisite is a crate that must be raised to `to` before another crate can
// be landed, because the new version of that crate requires `req` and no locked
// version of the prerequisite satisfies it.
type prerequisite struct {
	crate string
	from  string // the locked version that fails req
	to    string // the lowest published version in from's SemVer line that satisfies req
	req   string
	// heldBy is the requirement the other crate's locked version places on this
	// one, when that requirement rules `to` out (the locked serde 1.0.228 requires
	// serde_core =1.0.228). No lock can hold such a prerequisite at `to` next to the
	// other crate's locked version, so it cannot be raised first: it moves in the
	// other crate's own `cargo update` instead (see landPrerequisites). Empty when
	// the locked version accepts `to`.
	heldBy string
}

// spec returns the precise "name@from=to" target that lands the prerequisite at
// exactly its minimum version.
func (p prerequisite) spec() string {
	return p.crate + "@" + p.from + "=" + p.to
}

// findPrerequisites returns the dependencies of crate `name` that must be raised
// before it can move from version `from` to `to`.
//
// The reverse-dependency plan only looks at the crates that depend on the target;
// it never looks at what the new target version itself requires. When a manifest
// pins one of those requirements exactly (regex-syntax = "=0.8.11") and the new
// target needs more (regex-automata 0.4.19 requires regex-syntax ^0.8.12), the
// target's `cargo update` fails. This finds such requirements from the index so
// they can be landed first, making the result independent of the order the caller
// listed the crates in.
//
// A dependency is considered when the target's current lock entry lists it (so an
// optional dependency counts only when a feature activates it) or when it is not
// optional. Dev-dependencies never affect resolution of a dependent and are
// skipped. A requirement is a conflict only when no locked version satisfies it
// AND a locked version shares the requirement's SemVer line: cargo can lock only
// one version per compatible line, so that instance must move. A requirement on a
// line that is not locked is added alongside by cargo and needs nothing here.
//
// A prerequisite that the target's locked version does not accept at its new
// version is reported with heldBy set. Crate families released in lockstep pin
// each other exactly (serde requires serde_core "=" its own version, which
// requires serde_derive the same way), so the locked serde rules out any other
// serde_core. Such a prerequisite cannot be raised before the target; the caller
// lets it move with the target instead.
func findPrerequisites(ctx context.Context, fetch indexFetch, locked []CargoPackage, name, from, to string) ([]prerequisite, error) {
	target, err := revdep.ParseVersion(to)
	if err != nil {
		return nil, nil //nolint:nilerr // a non-SemVer target has no comparable requirements; nothing to pre-raise
	}

	versions, err := fetch(ctx, name)
	if err != nil {
		if errors.Is(err, revdep.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading index entry for %s: %w", name, err)
	}
	record := indexRecord(versions, target)
	if record == nil {
		return nil, nil
	}

	// The target's current lock entry says which dependencies are active. When that
	// entry is gone (an earlier manifest edit re-resolved the lock), activation is
	// unknown, so optional dependencies are treated as active: raising one that is
	// not needed is harmless, while skipping one that is needed fails the update.
	active, fromLocked := activeDependencies(locked, name, from)
	groups := requirementGroups(record, func(dep revdep.IndexDep) bool {
		return dep.Optional && fromLocked && !active[dep.CrateName()]
	})

	// What the target's locked version requires of the dependencies its lock entry
	// lists, to tell which prerequisites it holds in place. A version that is not
	// locked holds nothing.
	var held []*reqGroup
	if fromVer, perr := revdep.ParseVersion(from); perr == nil && fromLocked {
		if fromRecord := indexRecord(versions, fromVer); fromRecord != nil {
			held = requirementGroups(fromRecord, func(dep revdep.IndexDep) bool {
				return !active[dep.CrateName()]
			})
		}
	}

	var out []prerequisite
	for _, g := range groups {
		crate := g.crate
		present := lockedVersionsOf(locked, crate)
		if len(present) == 0 || anyMatches(g.reqs, present) {
			continue
		}
		joined := g.String()

		// Raise the locked instance in the requirements' line to the lowest
		// published version that satisfies all of them.
		minVer, ok, ferr := minSatisfying(ctx, fetch, crate, g.reqs)
		if ferr != nil {
			return nil, ferr
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s %s requires %s %s, which no published version satisfies",
				ErrNoCompatibleVersion, name, to, crate, joined)
		}
		cur := inLineVersion(minVer, present)
		if cur == "" || !isDowngrade(minVer, cur) {
			// Not locked in that line (cargo adds it alongside), or the locked
			// instance is already at or above it.
			continue
		}
		out = append(out, prerequisite{
			crate:  crate,
			from:   cur,
			to:     minVer,
			req:    joined,
			heldBy: heldRequirement(held, crate, cur, minVer),
		})
	}
	return out, nil
}

// indexRecord returns the index record of the published version equal to v, or
// nil when there is none.
func indexRecord(versions []revdep.IndexVersion, v revdep.Version) *revdep.IndexVersion {
	for i := range versions {
		if iv, err := revdep.ParseVersion(versions[i].Vers); err == nil && iv.Compare(v) == 0 {
			return &versions[i]
		}
	}
	return nil
}

// reqGroup is every requirement one published version of a crate places on one
// of its dependencies.
type reqGroup struct {
	crate string
	reqs  []revdep.Requirement
	text  []string
}

// String renders the group's requirements as the index writes them.
func (g *reqGroup) String() string {
	return strings.Join(g.text, ", ")
}

// requirementGroups returns the requirements a published version places on its
// normal and build dependencies, grouped per local dependency name in index
// order; skip leaves a dependency out. Dev-dependencies and requirements that
// cannot be parsed are always left out.
//
// The grouping is per local name because a dependency can be listed more than
// once (as a normal and a build dependency, or under several [target.'cfg(..)']
// tables), and the locked version must satisfy all of those. A rename
// (`bytes_05 = { package = "bytes", ... }`) is its own locked instance, usually
// on another SemVer line, so it is a separate group, as in
// revdep.MinVersionRequiring.
func requirementGroups(record *revdep.IndexVersion, skip func(revdep.IndexDep) bool) []*reqGroup {
	var out []*reqGroup
	byName := map[string]*reqGroup{}
	for _, dep := range record.Deps {
		if dep.Kind == "dev" || skip(dep) {
			continue
		}
		req, err := revdep.ParseRequirement(dep.Req)
		if err != nil {
			continue
		}
		g, ok := byName[dep.Name]
		if !ok {
			g = &reqGroup{crate: dep.CrateName()}
			byName[dep.Name] = g
			out = append(out, g)
		}
		g.reqs = append(g.reqs, req)
		g.text = append(g.text, dep.Req)
	}
	return out
}

// heldRequirement returns the requirement, among groups (those of a crate's
// locked version), that holds the instance of crate locked at cur below `to`: one
// that cur satisfies and `to` does not. It returns "" when there is none.
//
// A group that cur does not satisfy governs another locked instance of the crate
// (a rename on another SemVer line) and holds nothing here.
func heldRequirement(groups []*reqGroup, crate, cur, to string) string {
	curVer, err := revdep.ParseVersion(cur)
	if err != nil {
		return ""
	}
	toVer, err := revdep.ParseVersion(to)
	if err != nil {
		return ""
	}
	for _, g := range groups {
		if g.crate == crate && matchesAll(g.reqs, curVer) && !matchesAll(g.reqs, toVer) {
			return g.String()
		}
	}
	return ""
}

// activeDependencies returns the dependency names listed by the lock entry for
// name@version, and whether that entry exists.
func activeDependencies(locked []CargoPackage, name, version string) (map[string]bool, bool) {
	active := map[string]bool{}
	found := false
	for _, p := range locked {
		if p.Name != name || p.Version != version {
			continue
		}
		found = true
		for _, id := range p.Dependencies {
			if dep, _, ok := strings.Cut(id, "@"); ok {
				active[dep] = true
			}
		}
	}
	return active, found
}

// matchesAll reports whether v satisfies every requirement.
func matchesAll(reqs []revdep.Requirement, v revdep.Version) bool {
	for _, r := range reqs {
		if !r.Matches(v) {
			return false
		}
	}
	return true
}

// anyMatches reports whether any of the given versions satisfies every
// requirement.
func anyMatches(reqs []revdep.Requirement, versions []string) bool {
	for _, s := range versions {
		if v, err := revdep.ParseVersion(s); err == nil && matchesAll(reqs, v) {
			return true
		}
	}
	return false
}

// minSatisfying returns the lowest non-yanked published version of crate that
// satisfies every requirement.
func minSatisfying(ctx context.Context, fetch indexFetch, crate string, reqs []revdep.Requirement) (string, bool, error) {
	versions, err := fetch(ctx, crate)
	if err != nil {
		return "", false, fmt.Errorf("reading index entry for %s: %w", crate, err)
	}
	var best *revdep.Version
	for _, iv := range versions {
		if iv.Yanked {
			continue
		}
		v, perr := revdep.ParseVersion(iv.Vers)
		if perr != nil || !matchesAll(reqs, v) {
			continue
		}
		if best == nil || v.Compare(*best) < 0 {
			vv := v
			best = &vv
		}
	}
	if best == nil {
		return "", false, nil
	}
	return best.String(), true, nil
}

// visitingKey tracks the crates whose upgrade is in progress up the prerequisite
// recursion, so a dependency cycle cannot recurse forever.
type visitingKey struct{}

func visitingFrom(ctx context.Context) map[string]bool {
	if m, ok := ctx.Value(visitingKey{}).(map[string]bool); ok {
		return m
	}
	return nil
}

// withVisiting returns a context that marks name as being upgraded.
func withVisiting(ctx context.Context, name string) context.Context {
	prev := visitingFrom(ctx)
	next := make(map[string]bool, len(prev)+1)
	for k := range prev {
		next[k] = true
	}
	next[name] = true
	return context.WithValue(ctx, visitingKey{}, next)
}

// landPrerequisites raises every dependency that crate `name` needs at version
// `to` but that is held below it by the lock (typically by an exact `=` pin in a
// manifest), before name itself is landed. Each prerequisite is landed through the
// same reverse-dependency path, so its own pins are widened and its own
// prerequisites are raised first.
//
// A prerequisite that name's locked version rules out at its new version (heldBy)
// is the exception: it cannot be landed while name stays where it is, so it is
// only prepared (see prepareHeldPrerequisite) and left to move with name.
//
// It reports whether the project changed (so the caller re-reads the lock) and
// whether any of the upgrades was SemVer-breaking.
func landPrerequisites(ctx context.Context, cargoRoot, name, from, to string) (landed, broke bool, err error) {
	log := clog.FromContext(ctx)
	if from == "" || from == to {
		return false, false, nil
	}
	locked, err := GetCurrentPackages(ctx, cargoRoot)
	if err != nil {
		return false, false, err
	}
	prereqs, err := findPrerequisites(ctx, indexClientFrom(ctx).Fetch, locked, name, from, to)
	if err != nil {
		return false, false, err
	}

	ctx = withVisiting(ctx, name)
	visiting := visitingFrom(ctx)
	for _, p := range prereqs {
		if visiting[p.crate] {
			log.Warnf("%s %s requires %s %s, but %s is already being upgraded; not raising it again", name, to, p.crate, p.req, p.crate)
			continue
		}
		if p.heldBy != "" {
			log.Infof("%s %s requires %s %s, which the locked %s %s rules out (%s); %s will move together with %s",
				name, to, p.crate, p.req, name, from, p.heldBy, p.crate, name)
			changed, b, err := prepareHeldPrerequisite(ctx, cargoRoot, p)
			if err != nil {
				return false, false, fmt.Errorf("preparing %s %s to move with %s %s: %w", p.crate, p.to, name, to, err)
			}
			landed = landed || changed
			broke = broke || b
			continue
		}
		log.Infof("%s %s requires %s %s; raising %s from %s to %s first", name, to, p.crate, p.req, p.crate, p.from, p.to)
		b, err := upgradeReverseDependencies(ctx, cargoRoot, p.spec())
		if err != nil {
			return false, false, fmt.Errorf("raising %s to %s (required by %s %s): %w", p.crate, p.to, name, to, err)
		}
		landed = true
		broke = broke || b
	}
	return landed, broke, nil
}

// prepareHeldPrerequisite clears the way for a prerequisite that cannot be landed
// before the crate that requires it, because that crate's locked version rules
// the new version out (see prerequisite.heldBy). The two move in one resolution:
// `cargo update --package` unlocks the named crate and everything it depends on,
// so landing the dependent moves the prerequisite with it. (The reverse cannot
// work: updating the prerequisite alone leaves the dependent locked, and its
// requirement fails.)
//
// That update still fails when something outside it holds the prerequisite back,
// so this handles what the usual reverse-dependency path would have:
//   - the prerequisite's own prerequisites are raised first (or, where it holds
//     them the same way, prepared in turn: serde -> serde_core -> serde_derive);
//   - a workspace manifest requirement that rules the new version out is widened.
//
// It reports whether the project changed and whether any upgrade it made was
// SemVer-breaking.
func prepareHeldPrerequisite(ctx context.Context, cargoRoot string, p prerequisite) (changed, broke bool, err error) {
	landed, broke, err := landPrerequisites(ctx, cargoRoot, p.crate, p.from, p.to)
	if err != nil {
		return false, false, err
	}
	widened, err := widenManifestRequirements(ctx, cargoRoot, p.crate, p.to)
	if err != nil {
		return false, false, err
	}
	return landed || widened, broke, nil
}

// widenManifestRequirements rewrites every workspace manifest requirement on
// crate that rules version out, so that a later `cargo update` can move the crate
// there. Each requirement keeps its style (see applyDirectEdit): an exact pin
// stays exact, on the new version. It reports whether any manifest was edited.
//
// A requirement that cannot be read (a git or path dependency has none) is left
// alone: only one known to exclude the version is rewritten.
func widenManifestRequirements(ctx context.Context, cargoRoot, crate, version string) (bool, error) {
	sections, workspaceRoot, err := manifestSections(ctx, cargoRoot, crate)
	if err != nil {
		return false, err
	}

	var members []string
	seen := map[string]bool{}
	for _, sec := range sections {
		req := sec.req
		if sec.inherited {
			req, err = workspaceDependencyRequirement(filepath.Join(workspaceRoot, "Cargo.toml"), crate)
			if err != nil {
				return false, err
			}
		}
		if seen[sec.member] || !requirementExcludes(req, version) {
			continue
		}
		seen[sec.member] = true
		members = append(members, sec.member)
	}

	rootFloors := map[string]string{}
	for _, member := range members {
		edit := revdep.DirectEdit{Member: member, Dependency: crate, MinVersion: version}
		if _, err := applyDirectEdit(ctx, cargoRoot, edit, rootFloors); err != nil {
			return false, err
		}
	}
	return len(members) > 0, nil
}

// requirementExcludes reports whether the manifest requirement req is known to
// rule version out. Unlike !requirementAllows, an empty or unparsable requirement
// (or version) is not known to, so it reports false.
func requirementExcludes(req, version string) bool {
	if req == "" {
		return false
	}
	r, err := revdep.ParseRequirement(req)
	if err != nil {
		return false
	}
	v, err := revdep.ParseVersion(version)
	if err != nil {
		return false
	}
	return !r.Matches(v)
}

// preparedTarget is the state upgradeReverseDependencies plans against, after the
// target's prerequisites have landed.
type preparedTarget struct {
	present  []string // the target's locked versions, re-read if prerequisites moved the lock
	treeText string   // the target's inverted dependency tree
	broke    bool     // a prerequisite upgrade was SemVer-breaking
	done     bool     // nothing left to plan: prerequisites already landed the target
	// pinnedDirectly: the tree cannot see the target, so it was pinned in the lock
	// directly (no dependents to widen); nothing left to plan.
	pinnedDirectly bool
}

// prepareTarget fetches the target's inverted tree and raises anything the
// target's new version requires but the lock holds below it (e.g. regex-automata
// 0.4.19 needs regex-syntax ^0.8.12 while a manifest pins regex-syntax =
// "=0.8.11"). The reverse-dependency plan only widens the target's dependents, so
// without this the target's `cargo update` would fail unless the caller happened
// to list the prerequisite first.
//
// A crate the tree cannot see (ErrCrateNotActivated, e.g. a cfg(windows)-only
// dependency) has no dependents to widen and is pinned directly. Such a bump must
// never abort the run, so its prerequisites are best-effort there: a failure is
// rolled back and logged, and the direct pin is still attempted.
//
// Landing prerequisites can move the target itself (a prerequisite's plan may pin
// it as a boundary), so afterwards the skip is re-checked and the tree re-fetched
// against the refreshed lock.
func prepareTarget(ctx context.Context, cargoRoot string, t target, floor string, present []string) (preparedTarget, error) {
	log := clog.FromContext(ctx)
	p := preparedTarget{present: present}

	treeText, err := targetTree(ctx, cargoRoot, t, present)
	if errors.Is(err, ErrCrateNotActivated) {
		p.present = landInactivePrerequisites(ctx, cargoRoot, t, floor, present)
		pinLockedDependency(ctx, cargoRoot, t, floor, p.present)
		p.pinnedDirectly = true
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.treeText = treeText

	landed, broke, err := landPrerequisites(ctx, cargoRoot, t.name, targetFrom(t, floor, present), floor)
	if err != nil {
		return p, err
	}
	p.broke = broke
	if !landed {
		return p, nil
	}

	if p.present, err = presentVersions(ctx, cargoRoot, t.name); err != nil {
		return p, err
	}
	if !t.isPrecise && floorSatisfiedInLine(t, p.present, floor) {
		log.Infof("%s already satisfies >= %s after raising its prerequisites", t.name, floor)
		p.done = true
		return p, nil
	}
	p.treeText, err = targetTree(ctx, cargoRoot, t, p.present)
	if errors.Is(err, ErrCrateNotActivated) {
		pinLockedDependency(ctx, cargoRoot, t, floor, p.present)
		p.pinnedDirectly = true
		return p, nil
	}
	return p, err
}

// targetTree returns the target's inverted dependency tree, scoped so cargo emits
// a single tree even when the crate is locked at several versions (see
// invertedTreeSpec).
func targetTree(ctx context.Context, cargoRoot string, t target, present []string) (string, error) {
	treeSpec, err := invertedTreeSpec(t.name, t, present)
	if err != nil {
		return "", err
	}
	return cargoTreeInverted(ctx, cargoRoot, treeSpec)
}

// targetFrom returns the locked version of the target being replaced: the
// instance in the requested line (the "from" version for =precise), or the
// highest locked version for a move onto a new line.
func targetFrom(t target, floor string, present []string) string {
	line := floor
	if t.isPrecise {
		line = t.version
	}
	if from := inLineVersion(line, present); from != "" {
		return from
	}
	return maxVersion(present)
}

// landInactivePrerequisites raises the prerequisites of a crate the tree cannot
// see, best-effort: on failure it restores the files the attempt touched and logs
// a warning instead of aborting. It returns the target's locked versions.
func landInactivePrerequisites(ctx context.Context, cargoRoot string, t target, floor string, present []string) []string {
	log := clog.FromContext(ctx)
	snap := snapshotProject(ctx, cargoRoot)
	landed, _, err := landPrerequisites(ctx, cargoRoot, t.name, targetFrom(t, floor, present), floor)
	if err != nil {
		log.Warnf("could not raise the prerequisites of inactive dependency %s %s (%v); continuing without them", t.name, floor, err)
		if rerr := snap.restore(ctx); rerr != nil {
			log.Warnf("restoring the project after the failed prerequisite raise: %v", rerr)
		}
		return present
	}
	if !landed {
		return present
	}
	if after, perr := presentVersions(ctx, cargoRoot, t.name); perr == nil {
		return after
	}
	return present
}

// landBoundaryPrerequisites raises anything a boundary crate's new version requires
// but the lock holds below it, before the boundary is pinned. The target's own
// prerequisites were landed by prepareTarget, so a boundary that is the target is
// skipped. It returns the lock, re-read if anything was landed.
func landBoundaryPrerequisites(ctx context.Context, cargoRoot string, t target, b revdep.Boundary, locked []CargoPackage) ([]CargoPackage, bool, error) {
	if b.Crate == t.name {
		return locked, false, nil
	}
	from := inLineVersion(b.To, lockedVersionsOf(locked, b.Crate))
	if from == "" {
		from = b.From
	}
	landed, broke, err := landPrerequisites(ctx, cargoRoot, b.Crate, from, b.To)
	if err != nil || !landed {
		return locked, broke, err
	}
	locked, err = GetCurrentPackages(ctx, cargoRoot)
	return locked, broke, err
}
