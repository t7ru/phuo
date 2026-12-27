package installer

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/t7ru/phuo/internal/composer"
	"github.com/t7ru/phuo/internal/fetch"
	"github.com/t7ru/phuo/internal/localsettings"
	"github.com/t7ru/phuo/internal/manifest"
	"github.com/t7ru/phuo/internal/owner"
	"github.com/t7ru/phuo/internal/project"
	"github.com/t7ru/phuo/internal/registry"
	"github.com/t7ru/phuo/internal/source"
	"github.com/t7ru/phuo/internal/spec"
	"github.com/t7ru/phuo/internal/ui"
)

type OpKind int

const (
	OpAdd OpKind = iota
	OpUpdate
	OpRemove
	OpKeep
)

type Op struct {
	Key, From, To string
	Kind          OpKind
}

type Options struct {
	Force        bool
	DryRun       bool
	NoComposer   bool
	NoLoad       bool
	Disabled     bool
	LockfileOnly bool
	Frozen       bool
	Exact        bool
	Git          bool
	Full         bool
	Update       bool
	UpdateDB     bool
	SkipExternal bool
	L10n         bool // update translation-only tips too
	Revert       bool
	NoCache      bool
	Offline      bool
	Skin         bool
	NoSave       bool
	BaseURL      string
	Jobs         int
	Registry     *registry.Client
	// skip writing phuo.json/lock since the caller owns that
	// revert's cleanup must not rotate its own undo point
	SkipSave bool
	// yes/no for update.php as nil means never ask
	Ask     func(title string) bool
	AskSkip func(title string) bool
}

type Plan struct {
	Ops      []Op
	p        *project.Project
	add      []spec.Spec
	remove   []string
	opts     Options
	archives archiveMaterializer
	fullMu   sync.Mutex
}

type Summary struct {
	Added, Updated, Removed int
}

type workItem struct {
	spec          spec.Spec
	lockSpec      string
	direct        bool
	requirers     []string
	key           string
	res           source.Resolved
	man           manifest.Manifest
	integrity     string
	integrityWarn bool
	fallback      bool
	filled        bool
	hostWarn      string
	fromSHA       string
	pkgRoot       string
	tmpDir        string
	fromLock      bool
	depConstraint string
	kind          OpKind
	keep          bool
	warn          string
}

func NewPlan(p *project.Project, add []spec.Spec, remove []string, opts Options) (*Plan, error) {
	for _, s := range add {
		if s.Name == "" {
			return nil, fmt.Errorf("package name required")
		}
	}
	return &Plan{p: p, add: add, remove: remove, opts: opts}, nil
}

func (pl *Plan) Apply(ctx context.Context, reporter *ui.Reporter) (Summary, error) {
	defer reporter.ClearProgress()
	if pl.p.Lock.Packages == nil {
		pl.p.Lock.Packages = map[string]project.Package{}
	}
	if pl.p.Lock.Version == 0 {
		pl.p.Lock.Version = 1
	}
	pl.p.Lock.MediaWiki = pl.p.MWVersion

	if len(pl.remove) > 0 {
		return pl.applyRemove(ctx, reporter)
	}
	return pl.applyInstall(ctx, reporter)
}

func (pl *Plan) applyRemove(ctx context.Context, reporter *ui.Reporter) (Summary, error) {
	var sum Summary
	var lines []string
	var exclude []string
	lsPath, ls, lsOK, err := pl.localSettings()
	if err != nil {
		return sum, err
	}
	// a leftover user wfLoad* for a deleted dir is fatal on every request
	// good thing phuo never edits those lines haha...
	userLoaded := func(key string) bool { return lsOK && ls.Outside.Has(key) }
	idx := pl.requireIndex()
	keys := make([]string, 0, len(pl.remove))
	for _, name := range pl.remove {
		key, err := pl.p.Lock.Lookup(name)
		if err != nil {
			return sum, err
		}
		if pl.opts.Force {
			keys = append(keys, key)
			continue
		}
		if deps := liveDeps(idx, key, pl.p.Lock.Packages); len(deps) > 0 {
			return sum, fmt.Errorf("%s is required by %s (use --force to remove)", keyName(key), joinNames(deps))
		}
		if userLoaded(key) {
			return sum, fmt.Errorf("%s is loaded by your own line at %s:%d; delete that line first (or use --force)",
				keyName(key), filepath.Base(lsPath), ls.Line[key])
		}
		keys = append(keys, key)
	}
	for _, key := range keys {
		exclude = append(exclude, pl.mergedInclude(key)...)
		if !pl.opts.DryRun {
			if err := os.RemoveAll(pl.destPath(key)); err != nil {
				return sum, err
			}
		}
		delete(pl.p.Lock.Packages, key)
		pl.dropManifest(key)
		sum.Removed++
		lines = append(lines, " - "+keyName(key))
		pl.Ops = append(pl.Ops, Op{Key: key, Kind: OpRemove})
	}
	pruned, pruneLines, prunedExcludes, err := pl.pruneDeps(pl.opts.DryRun, userLoaded)
	if err != nil {
		return sum, err
	}
	sum.Removed += pruned
	lines = append(lines, pruneLines...)
	exclude = append(exclude, prunedExcludes...)

	if !pl.opts.DryRun && !pl.opts.SkipSave {
		if err := pl.p.Save(); err != nil {
			return sum, err
		}
	}
	reporter.ClearProgress()
	for _, l := range lines {
		reporter.Info("%s", l)
	}
	if !pl.opts.DryRun {
		if err := pl.finishMW(ctx, reporter, composer.Plan{Exclude: exclude}, nil); err != nil {
			return sum, err
		}
	}
	if sum.Removed > 0 {
		reporter.Info("%s", countMsg(sum.Removed, 0)+" removed")
	}
	return sum, nil
}

func (pl *Plan) mergedInclude(key string) []string {
	lp, ok := pl.p.Lock.Packages[key]
	if !ok {
		return nil
	}
	mode := lp.Composer
	if mode == "" {
		man, _, err := manifest.Read(pl.destPath(key))
		if err == nil {
			if m, err := composer.Detect(pl.destPath(key), man); err == nil {
				mode = string(m)
			}
		}
	}
	if mode == string(composer.ModeMerged) {
		return []string{key + "/composer.json"}
	}
	return nil
}

func (pl *Plan) applyInstall(ctx context.Context, reporter *ui.Reporter) (Summary, error) {
	if pl.opts.Offline {
		ctx = fetch.Offline(ctx)
	}
	// .phuo-tmp only empties once every item has been swapped or cleaned up
	defer os.Remove(filepath.Join(pl.parentDir("extensions"), ".phuo-tmp"))
	defer os.Remove(filepath.Join(pl.parentDir("skins"), ".phuo-tmp"))
	if pl.opts.Frozen {
		if err := pl.checkFrozen(); err != nil {
			return Summary{}, err
		}
	}
	if os.Geteuid() == 0 && !pl.opts.DryRun && !pl.opts.LockfileOnly {
		name, err := owner.Name(pl.p.Root)
		if err != nil {
			return Summary{}, err
		}
		if name == "" {
			reporter.Warn("phuo is running as root! composer and php will too as root owns this wiki!")
		} else {
			reporter.Info("phuo is running composer and php as %s", name)
		}
	}

	reg := pl.opts.Registry
	if reg == nil {
		reg = &registry.Client{
			HTTP:     fetch.Client(),
			BaseURL:  cmp.Or(pl.opts.BaseURL, pl.p.Manifest.Registry),
			CacheDir: pl.p.CacheDir,
			Offline:  pl.opts.Offline,
			NoCache:  pl.opts.NoCache,
		}
	}
	resolver := source.New(reg, cmp.Or(reg.HTTP, fetch.Client()))
	ropts := source.ResolveOpts{
		Rel: pl.p.Rel, LTSRel: project.LTSRel(pl.p.MWVersion), MWVer: pl.p.MWVersion,
		Skin: pl.opts.Skin, Git: pl.opts.Git, Full: pl.opts.Full,
	}

	done, hints, err := pl.resolveItems(ctx, reporter, reg, resolver, ropts)
	if err != nil {
		return Summary{}, err
	}
	sum, addLines, extN, skinN, err := pl.installItems(ctx, reporter, done)
	if err != nil {
		return sum, err
	}

	if !pl.opts.DryRun {
		if err := pl.p.Save(); err != nil {
			return sum, err
		}
	}

	reporter.ClearProgress()
	for _, h := range hints {
		reporter.Info("%s", h)
	}
	for _, l := range addLines {
		reporter.Info("%s", l)
	}
	if !pl.opts.DryRun {
		cplan := pl.composerPlan(done)
		if err := pl.finishMW(ctx, reporter, cplan, done); err != nil {
			return sum, err
		}
		if !pl.opts.LockfileOnly {
			pl.warnShadows(reporter, done)
		}
	}
	if n := extN + skinN; n > 0 && pl.opts.DryRun {
		reporter.Info("%s", countMsg(extN, skinN)+" would be installed")
	} else if n > 0 {
		verb := "installed"
		if sum.Added == 0 {
			verb = "updated"
		}
		reporter.Info("%s", countMsg(extN, skinN)+" "+verb)
	} else if len(pl.add) > 0 {
		reporter.Info("already up to date")
	}
	if !pl.opts.DryRun && !pl.opts.LockfileOnly && !pl.opts.Revert {
		for _, it := range done {
			if it.kind != OpAdd || !it.direct {
				continue
			}
			url := it.man.URL
			if it.spec.Kind == spec.Registry {
				typ, _, _ := strings.Cut(it.key, "/")
				if page := registry.PageURL(pl.p.Manifest.Registry, typ, it.res.Name); page != "" {
					url = page
				}
			}
			if url != "" {
				reporter.Info("%s: %s", keyName(it.key), url)
			}
		}
	}
	return sum, nil
}

func (pl *Plan) jobs() int { return max(cmp.Or(pl.opts.Jobs, 16), 1) }

func (pl *Plan) requireIndex() map[string][]string {
	idx := make(map[string][]string, len(pl.p.Lock.Packages))
	for k, pkg := range pl.p.Lock.Packages {
		for name := range pkg.Requires.Extensions {
			dk := "extensions/" + name
			idx[dk] = append(idx[dk], k)
		}
		for name := range pkg.Requires.Skins {
			dk := "skins/" + name
			idx[dk] = append(idx[dk], k)
		}
	}
	return idx
}

func liveDeps(idx map[string][]string, key string, pkgs map[string]project.Package) []string {
	var deps []string
	for _, k := range idx[key] {
		if _, ok := pkgs[k]; ok && k != key {
			deps = append(deps, k)
		}
	}
	return deps
}

func joinNames(keys []string) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = keyName(k)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (pl *Plan) disabled(key string) bool { return slices.Contains(pl.p.Manifest.Disabled, key) }

func (pl *Plan) off(f localsettings.File, key string) bool {
	return !f.Outside.Has(key) && (pl.disabled(key) || f.Disabled.Has(key))
}

func (pl *Plan) setDisabled(key string, off bool) {
	d := &pl.p.Manifest.Disabled
	switch i := slices.Index(*d, key); {
	case off && i < 0:
		*d = append(*d, key)
		slices.Sort(*d)
	case !off && i >= 0:
		*d = slices.Delete(*d, i, i+1)
	}
}

func (pl *Plan) pruneDeps(dry bool, keep func(key string) bool) (int, []string, []string, error) {
	n := 0
	var lines, mergedKeys []string
	idx := pl.requireIndex()
	for {
		var drop []string
		for key, pkg := range pl.p.Lock.Packages {
			if pkg.Spec == "dep" && len(liveDeps(idx, key, pl.p.Lock.Packages)) == 0 && !keep(key) {
				drop = append(drop, key)
			}
		}
		if len(drop) == 0 {
			break
		}
		for _, key := range drop {
			mergedKeys = append(mergedKeys, pl.mergedInclude(key)...)
			if !dry {
				if err := os.RemoveAll(pl.destPath(key)); err != nil {
					return n, lines, mergedKeys, err
				}
			}
			delete(pl.p.Lock.Packages, key)
			pl.setDisabled(key, false)
			n++
			lines = append(lines, " - "+keyName(key)+" (no longer required)")
			pl.Ops = append(pl.Ops, Op{Key: key, Kind: OpRemove})
		}
	}
	return n, lines, mergedKeys, nil
}

func (pl *Plan) parentDir(typ string) string {
	if typ == "skins" {
		return filepath.Join(pl.p.Root, pl.p.Paths.Skins)
	}
	return filepath.Join(pl.p.Root, pl.p.Paths.Extensions)
}

func (pl *Plan) destPath(key string) string {
	typ, name, _ := strings.Cut(key, "/")
	return filepath.Join(pl.parentDir(typ), name)
}

func (pl *Plan) setManifest(key, val string) {
	name := keyName(key)
	if strings.HasPrefix(key, "skins/") {
		if pl.p.Manifest.Skins == nil {
			pl.p.Manifest.Skins = map[string]string{}
		}
		pl.p.Manifest.Skins[name] = val
		return
	}
	if pl.p.Manifest.Extensions == nil {
		pl.p.Manifest.Extensions = map[string]string{}
	}
	pl.p.Manifest.Extensions[name] = val
}

func (pl *Plan) dropManifest(key string) {
	pl.setDisabled(key, false)
	name := keyName(key)
	if strings.HasPrefix(key, "skins/") {
		delete(pl.p.Manifest.Skins, name)
		return
	}
	delete(pl.p.Manifest.Extensions, name)
}
