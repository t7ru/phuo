package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/t7ru/phuo/internal/archive"
	"github.com/t7ru/phuo/internal/fetch"
	"github.com/t7ru/phuo/internal/gitwrap"
	"github.com/t7ru/phuo/internal/manifest"
	"github.com/t7ru/phuo/internal/project"
	"github.com/t7ru/phuo/internal/registry"
	"github.com/t7ru/phuo/internal/source"
	"github.com/t7ru/phuo/internal/spec"
	"github.com/t7ru/phuo/internal/ui"
	"golang.org/x/sync/errgroup"
)

func (pl *Plan) resolveItems(ctx context.Context, reporter *ui.Reporter, reg *registry.Client, resolver source.Resolver, ropts source.ResolveOpts) ([]*workItem, []string, error) {
	var queue []*workItem
	seen := map[string]bool{}

	for _, s := range pl.add {
		it := &workItem{spec: s, lockSpec: lockSpecFor(s), direct: true}
		key := guessKey(s)
		it.key = key
		if seen[key] {
			continue
		}
		seen[key] = true
		queue = append(queue, it)
	}

	var done []*workItem
	var hints []string
	var keptBack, keptSpecs []string
	edges := map[string][]string{}
	cacheDir := pl.p.CacheDir
	if pl.opts.NoCache {
		cacheDir = ""
	}

	for len(queue) > 0 {
		round := queue
		queue = nil
		reporter.Progress("resolving %d packages...", len(round))
		if err := pl.prefetch(ctx, reg, round); err != nil {
			return nil, nil, err
		}

		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(pl.jobs())
		var resolved atomic.Int64
		for _, it := range round {
			g.Go(func() error {
				reporter.Progress("resolving %s...", it.spec.Name)
				err := pl.prepareItem(gctx, it, resolver, ropts, cacheDir)
				if err == nil {
					reporter.Progress("resolved %d/%d packages", resolved.Add(1), len(round))
				}
				return err
			})
		}
		if err := g.Wait(); err != nil {
			pl.cleanupTemps(round)
			return nil, nil, err
		}

		reporter.Progress("processing %d packages...", len(round))
		for _, it := range round {
			if it.keep {
				if it.warn != "" {
					reporter.Warn("%s", it.warn)
				}
				if err := pl.keepItem(it, seen, &queue, &done); err != nil {
					return nil, nil, err
				}
				continue
			}
			if it.fallback {
				if it.hostWarn != "" {
					reporter.Warn("%s", it.hostWarn)
				}
				reporter.Warn("%s: snapshot tarball unavailable, rebuilt from source at %s", it.res.Name, shortSHA(it.res.SHA))
			} else if it.integrityWarn {
				reporter.Warn("%s: integrity mismatch (updating lock)", it.res.Name)
			}
			if it.filled {
				reporter.Info("%s: restored missing submodules from Git archives", it.res.Name)
			}
			if it.res.Hint != "" {
				hints = append(hints, it.res.Hint)
			}
			if mw := it.man.Requires.MediaWiki; mw != "" {
				ok, err := manifest.Satisfies(mw, pl.p.MWVersion)
				if err != nil {
					pl.cleanupTemps(round)
					return nil, nil, err
				}
				if !ok {
					msg := fmt.Sprintf("%s@%s requires MediaWiki %s (you have %s)", it.res.Name, it.res.Ref, mw, pl.p.MWVersion)
					lp, locked := pl.p.Lock.Packages[it.key]
					switch {
					case pl.opts.Force:
						reporter.Warn("%s", msg)
					case pl.opts.Update && locked && stampMatch(pl.destPath(it.key), lp):
						reporter.Warn("%s; keeping %s", msg, shortSHA(lp.SHA))
						name := keyName(it.key)
						keptBack = append(keptBack, name)
						rel := pl.p.Rel
						if lp.Policy == "ltsrel" {
							rel = project.LTSRel(pl.p.MWVersion)
						}
						keptSpecs = append(keptSpecs, name+"@"+rel)
						if err := pl.keepItem(it, seen, &queue, &done); err != nil {
							return nil, nil, err
						}
						continue
					default:
						pl.cleanupTemps(round)
						return nil, nil, fmt.Errorf("%s", msg)
					}
				}
			}
			if it.depConstraint != "" {
				if err := checkDepVersion(reporter, it.res.Name, it.depConstraint, it.man.Version); err != nil {
					pl.cleanupTemps(round)
					return nil, nil, err
				}
			}

			for name := range it.man.Suggests.Extensions {
				reporter.Info("%s suggests: %s", it.res.Name, name)
			}
			for name := range it.man.Suggests.Skins {
				reporter.Info("%s suggests: %s", it.res.Name, name)
			}

			addDep := func(name, typ, constraint string) error {
				key := typ + "/" + name
				if reaches(key, it.key, edges) {
					return fmt.Errorf("dependency cycle: %s -> %s", it.key, key)
				}
				edges[it.key] = append(edges[it.key], key)
				if seen[key] {
					return nil
				}
				lp, locked := pl.p.Lock.Packages[key]
				if locked && !pl.opts.Update && stampMatch(pl.destPath(key), lp) {
					seen[key] = true
					return checkDepVersion(reporter, name, constraint, lp.Version)
				}
				nit, err := pl.depItem(key, it.res.Name, locked && !pl.opts.Update, constraint)
				if err != nil {
					return err
				}
				seen[key] = true
				queue = append(queue, nit)
				return nil
			}
			for name, c := range it.man.Requires.Extensions {
				if err := addDep(name, "extensions", c); err != nil {
					pl.cleanupTemps(round)
					return nil, nil, err
				}
			}
			for name, c := range it.man.Requires.Skins {
				if err := addDep(name, "skins", c); err != nil {
					pl.cleanupTemps(round)
					return nil, nil, err
				}
			}
			if it.fromLock {
				for _, dk := range pl.p.Lock.Packages[it.key].Dependencies {
					if seen[dk] {
						continue
					}
					nit, err := pl.depItem(dk, it.res.Name, true, "")
					if err != nil {
						return nil, nil, err
					}
					seen[dk] = true
					queue = append(queue, nit)
				}
			}

			it.kind = OpAdd
			if _, ok := pl.p.Lock.Packages[it.key]; ok {
				it.kind = OpUpdate
			}
			done = append(done, it)
		}
	}

	// ExtensionRegistry keys on the manifest name and refuses to load twice,
	// so two installed packages may never share one
	if err := pl.checkNames(done); err != nil {
		return nil, nil, err
	}

	if len(keptBack) > 0 {
		slices.Sort(keptBack)
		slices.Sort(keptSpecs)
		hints = append(hints, "kept back: "+strings.Join(keptBack, ", ")+
			"; pin to a compatible ref with: phuo add "+strings.Join(keptSpecs, " ")+
			" (or upgrade MediaWiki)")
	}
	return done, hints, nil
}

func (pl *Plan) keepItem(it *workItem, seen map[string]bool, queue, done *[]*workItem) error {
	if it.tmpDir != "" {
		os.RemoveAll(it.tmpDir)
		it.tmpDir = ""
	}
	it.keep = true
	it.kind = OpKeep
	lp, ok := pl.p.Lock.Packages[it.key]
	if ok {
		typ, name, _ := strings.Cut(it.key, "/")
		it.res = source.Resolved{Name: name, Type: typ, Ref: lp.Ref, SHA: lp.SHA}
		it.lockSpec = lp.Spec
		for _, dk := range lp.Dependencies {
			if seen[dk] {
				continue
			}
			if !pl.opts.Update && stampMatch(pl.destPath(dk), pl.p.Lock.Packages[dk]) {
				seen[dk] = true
				continue
			}
			nit, err := pl.depItem(dk, name, !pl.opts.Update, "")
			if err != nil {
				return err
			}
			seen[dk] = true
			*queue = append(*queue, nit)
		}
	}
	*done = append(*done, it)
	pl.Ops = append(pl.Ops, Op{Key: it.key, Kind: OpKeep, To: it.res.Ref})
	return nil
}

func (pl *Plan) depItem(key, requirer string, fromLock bool, constraint string) (*workItem, error) {
	typ, name, _ := strings.Cut(key, "/")
	it := &workItem{
		spec:     spec.Spec{Kind: spec.Registry, Name: name, Skin: typ == "skins"},
		lockSpec: "dep", requirers: []string{requirer}, key: key,
		fromLock: fromLock, depConstraint: constraint,
	}
	val, ok := pl.p.Manifest.Extensions[name]
	if typ == "skins" {
		val, ok = pl.p.Manifest.Skins[name]
	}
	if !ok {
		return it, nil
	}
	sp, err := spec.Parse(val)
	if err != nil {
		return nil, err
	}
	sp.Name, sp.Skin = name, typ == "skins"
	it.spec, it.direct, it.lockSpec = sp, true, lockSpecFor(sp)
	return it, nil
}

// one registry query per round
// Resolve then hits the memo and policy cache
func (pl *Plan) prefetch(ctx context.Context, reg *registry.Client, round []*workItem) error {
	var exts, skins []string
	for _, it := range round {
		if it.spec.Kind != spec.Registry {
			continue
		}
		if lp, locked := pl.p.Lock.Packages[it.key]; locked && !pl.opts.Update && !pl.opts.Force && it.lockSpec == lp.Spec {
			continue
		}
		if it.spec.Skin {
			skins = append(skins, it.spec.Name)
		} else {
			exts = append(exts, it.spec.Name)
		}
	}
	if len(exts)+len(skins) == 0 {
		return nil
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		_, _, err := reg.Branches(gctx, exts, skins)
		return err
	})
	g.Go(func() error {
		_, err := reg.Policies(gctx, exts, skins)
		return err
	})
	return g.Wait()
}

func (pl *Plan) prepareItem(ctx context.Context, it *workItem, resolver source.Resolver, ropts source.ResolveOpts, cacheDir string) error {
	if it.key == "" {
		it.key = guessKey(it.spec)
	}
	lp, haveLock := pl.p.Lock.Packages[it.key]
	dest := pl.destPath(it.key)
	wantGit := pl.opts.Git && it.spec.Kind != spec.Archive && it.spec.Kind != spec.Local
	lockedGit := lp.Checkout
	if haveLock {
		it.fromSHA = lp.SHA
		if !lockedGit && lp.Archive == "" && lp.Source != "" && source.IsFullSHA(lp.SHA) {
			lockedGit = it.spec.Kind == spec.Git || it.spec.Kind == spec.GitHub || it.spec.Kind == spec.GitLab || hasCheckout(dest)
		}
	}
	// revert replays the lock instead of resolving
	// the snapshot's sha is the whole point, so a moved ref must not win
	// local packages have no locked content, thus they take the normal path
	if pl.opts.Revert && haveLock && it.spec.Kind != spec.Local {
		if lp.Archive == "" && (lp.Source == "" || lp.SHA == "") {
			return fmt.Errorf("%s: nothing in the lock to revert to", it.key)
		}
		// lock is already the snapshot, hence the installed stamp is the only
		// record of what this revert is moving away from
		if s, ok := project.ReadStamp(dest); ok {
			it.fromSHA = s.SHA
		}
		if stampMatch(dest, lp) && (!lockedGit || hasCheckout(dest)) && (lp.Archive == "" || !hasCheckout(dest)) {
			it.keep = true
			return nil
		}
		return pl.fetchFromLock(ctx, it, lp, cacheDir)
	}
	if haveLock && !pl.opts.Update && !pl.opts.Force {
		keepMode := !lockedGit && !wantGit || hasCheckout(dest) && !(wantGit && pl.opts.Full)
		if it.lockSpec == lp.Spec && keepMode && stampMatch(dest, lp) {
			it.keep = true
			return nil
		}
		if it.fromLock || !it.direct || it.lockSpec == lp.Spec {
			if wantGit && lp.Source != "" && source.IsFullSHA(lp.SHA) {
				lp.Archive, lp.Integrity = "", ""
				return pl.fetchFromLock(ctx, it, lp, cacheDir)
			}
			if lockedGit || (!wantGit && lp.Archive != "") {
				return pl.fetchFromLock(ctx, it, lp, cacheDir)
			}
		}
	}

	ropts.Git = wantGit || (lockedGit && (pl.opts.Update || it.lockSpec == lp.Spec))
	res, err := resolver.Resolve(ctx, it.spec, ropts)
	fromOffDist := false
	if off, ok := errors.AsType[*source.OffDist](err); ok {
		if pl.opts.Ask != nil && pl.opts.Ask(fmt.Sprintf("use %s instead? phuo cannot find it on ExtensionDistributor", off.Spec.String())) {
			fromOffDist = true
			it.spec = off.Spec
			res, err = resolver.Resolve(ctx, it.spec, ropts)
			if err == nil {
				res.Policy = off.Policy
			}
		} else if pl.opts.Update && haveLock && stampMatch(pl.destPath(it.key), lp) {
			it.keep, it.warn = true, off.Error()
			return nil
		}
	}
	if err != nil {
		return err
	}
	it.spec.Repo = res.Spec.Repo
	it.res = res
	if res.Type == "" {
		res.Type = "extensions"
		if it.spec.Skin {
			res.Type = "skins"
		}
		it.res.Type = res.Type
	}
	it.key = res.Type + "/" + res.Name
	if lp2, ok := pl.p.Lock.Packages[it.key]; ok {
		it.fromSHA = lp2.SHA
		haveLock = true
		lp = lp2
	}

	if it.direct {
		if res.Spec.Kind == spec.Registry {
			it.lockSpec = registrySpec(it.spec)
		} else {
			it.lockSpec = stripAlias(it.spec)
		}
	} else {
		it.lockSpec = "dep"
	}

	if !fromOffDist && it.res.Policy == "" && (it.spec.Kind == spec.GitHub || it.spec.Kind == spec.GitLab) && it.lockSpec == lp.Spec {
		it.res.Policy = lp.Policy
	}

	if pl.opts.Update && haveLock && lp.SHA != "" && lp.SHA == res.SHA && !pl.opts.Force && it.lockSpec == lp.Spec &&
		stampMatch(pl.destPath(it.key), lp) {
		it.keep = true
		return nil
	}
	// translation-only tips are not an update unless --l10n
	// a failed or missing log stays an update
	if pl.opts.Update && !pl.opts.L10n && haveLock && lp.SHA != "" && lp.SHA != res.SHA && source.CheapLog(res) &&
		stampMatch(pl.destPath(it.key), lp) {
		if logger, ok := resolver.(source.ChangeLogger); ok {
			commits, err := logger.Log(ctx, res, lp.SHA, res.SHA)
			if err == nil && source.L10nOnly(commits) {
				it.keep = true
				return nil
			}
		}
	}

	if res.Local != "" {
		it.man, _, err = manifest.Read(res.Local)
		return err
	}
	if res.Clone != "" && res.Archive == "" {
		parent := pl.parentDir(res.Type)
		it.tmpDir = filepath.Join(parent, ".phuo-tmp", res.Name)
		if err := pl.gitClone(ctx, res, it.tmpDir, pl.opts.Full); err != nil {
			return err
		}
		it.pkgRoot = it.tmpDir
		it.man, _, err = manifest.Read(it.pkgRoot)
		return err
	}
	if res.Archive == "" {
		return fmt.Errorf("%s: no archive URL", res.Name)
	}
	return pl.fetchArchive(ctx, it, cacheDir, "")
}

// no-archive lock entry (`github:`/`gitlab:`) always go https
// so an ssh origin in the lock still works
// and also lets the rewritten entry heals its source
func lockClone(lp project.Package) (source, clone string) {
	if sp, err := spec.Parse(lp.Spec); err == nil {
		switch sp.Kind {
		case spec.GitHub:
			return "https://github.com/" + sp.Repo, "https://github.com/" + sp.Repo + ".git"
		case spec.GitLab:
			return "https://gitlab.com/" + sp.Repo, "https://gitlab.com/" + sp.Repo + ".git"
		}
	}
	return lp.Source, lp.Source
}

func (pl *Plan) fetchFromLock(ctx context.Context, it *workItem, lp project.Package, cacheDir string) error {
	typ := keyType(it.key)
	name := keyName(it.key)
	it.res = source.Resolved{
		Name: name, Type: typ, Ref: lp.Ref, SHA: lp.SHA,
		Source: lp.Source, Archive: lp.Archive, Policy: lp.Policy,
		Spec: it.spec,
	}
	if lp.Date != "" {
		t, err := time.Parse(time.RFC3339, lp.Date)
		if err != nil {
			return fmt.Errorf("%s: lock date %q: %w", name, lp.Date, err)
		}
		it.res.Date = t
	}
	it.lockSpec = lp.Spec
	it.fromLock = true
	if lp.Archive == "" {
		if lp.Source == "" || lp.SHA == "" {
			return fmt.Errorf("%s: lock entry has no archive or source", name)
		}
		it.res.Source, it.res.Clone = lockClone(lp)
		it.res.Ref = lp.SHA
		it.tmpDir = filepath.Join(pl.parentDir(typ), ".phuo-tmp", name)
		if err := pl.gitClone(ctx, it.res, it.tmpDir, pl.opts.Full); err != nil {
			return err
		}
		it.res.Ref = lp.Ref
		it.pkgRoot = it.tmpDir
		man, _, err := manifest.Read(it.pkgRoot)
		it.man = man
		return err
	}
	return pl.fetchArchive(ctx, it, cacheDir, lp.Integrity)
}

func (pl *Plan) gitClone(ctx context.Context, res source.Resolved, dest string, full bool) error {
	if fetch.IsOffline(ctx) {
		return fmt.Errorf("offline: cannot clone %s", res.Name)
	}
	if full {
		// go-git full clones spike memory
		pl.fullMu.Lock()
		defer pl.fullMu.Unlock()
	}
	ref := res.Ref
	if res.Spec.SHA != "" && source.IsFullSHA(res.SHA) {
		ref = res.SHA
	}
	if err := gitwrap.Clone(ctx, res.Clone, dest, ref, full); err != nil {
		return fmt.Errorf("git clone %s: %w", res.Name, err)
	}
	return archive.CheckSubmodules(dest)
}

func (pl *Plan) checkFrozen() error {
	for name, val := range pl.p.Manifest.Extensions {
		key := "extensions/" + name
		lp, ok := pl.p.Lock.Packages[key]
		if !ok || lp.Spec != val {
			return fmt.Errorf("frozen-lockfile: %s mismatch (phuo.json=%q lock=%q)", key, val, pkgSpec(lp, ok))
		}
	}
	for name, val := range pl.p.Manifest.Skins {
		key := "skins/" + name
		lp, ok := pl.p.Lock.Packages[key]
		if !ok || lp.Spec != val {
			return fmt.Errorf("frozen-lockfile: %s mismatch (phuo.json=%q lock=%q)", key, val, pkgSpec(lp, ok))
		}
	}
	for key, lp := range pl.p.Lock.Packages {
		if lp.Spec == "dep" {
			continue
		}
		name := keyName(key)
		var val string
		var ok bool
		if strings.HasPrefix(key, "skins/") {
			val, ok = pl.p.Manifest.Skins[name]
		} else {
			val, ok = pl.p.Manifest.Extensions[name]
		}
		if !ok {
			return fmt.Errorf("frozen-lockfile: %s in lock but not in phuo.json", key)
		}
		if val != lp.Spec {
			return fmt.Errorf("frozen-lockfile: %s mismatch (phuo.json=%q lock=%q)", key, val, lp.Spec)
		}
	}
	return nil
}

func pkgSpec(lp project.Package, ok bool) string {
	if !ok {
		return "<missing>"
	}
	return lp.Spec
}

func (pl *Plan) checkNames(done []*workItem) error {
	var fresh []*workItem
	freshKeys := make(map[string]struct{}, len(done))
	for _, it := range done {
		if !it.keep && it.man.Name != "" {
			fresh = append(fresh, it)
			freshKeys[it.key] = struct{}{}
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	type named struct{ name, key string }
	var (
		mu       sync.Mutex
		existing []named
	)
	g := new(errgroup.Group)
	g.SetLimit(pl.jobs())
	for key := range pl.p.Lock.Packages {
		if _, skip := freshKeys[key]; skip {
			continue
		}
		g.Go(func() error {
			man, _, err := manifest.Read(pl.destPath(key))
			if err != nil || man.Name == "" {
				return nil
			}
			mu.Lock()
			existing = append(existing, named{man.Name, key})
			mu.Unlock()
			return nil
		})
	}
	g.Wait()
	names := make(map[string]string, len(existing)+len(fresh))
	for _, n := range existing {
		names[n.name] = n.key
	}
	for _, it := range fresh {
		if prev, ok := names[it.man.Name]; ok && prev != it.key {
			return fmt.Errorf("%s: manifest name %q is already used by %s (MediaWiki cannot load both; drop one from phuo.json)",
				it.key, it.man.Name, prev)
		}
		names[it.man.Name] = it.key
	}
	return nil
}

func reaches(start, target string, edges map[string][]string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(n string) bool {
		if n == target {
			return true
		}
		if seen[n] {
			return false
		}
		seen[n] = true
		return slices.ContainsFunc(edges[n], walk)
	}
	return walk(start)
}

func checkDepVersion(reporter *ui.Reporter, name, constraint, version string) error {
	if constraint == "" || constraint == "*" {
		return nil
	}
	if version == "" {
		reporter.Warn("%s has no version; cannot check constraint %s", name, constraint)
		return nil
	}
	ok, err := manifest.Satisfies(constraint, version)
	if err != nil {
		return err
	}
	if !ok {
		reporter.Warn("%s@%s does not satisfy %s", name, version, constraint)
	}
	return nil
}
