package installer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/t7ru/phuo/internal/archive"
	"github.com/t7ru/phuo/internal/composer"
	"github.com/t7ru/phuo/internal/manifest"
	"github.com/t7ru/phuo/internal/patch"
	"github.com/t7ru/phuo/internal/project"
	"github.com/t7ru/phuo/internal/source"
	"github.com/t7ru/phuo/internal/ui"
)

func (pl *Plan) installItems(ctx context.Context, reporter *ui.Reporter, done []*workItem) (Summary, []string, int, int, error) {
	installs := 0
	depMap := map[string][]string{}
	for _, it := range done {
		if it.keep {
			continue
		}
		installs++
		var deps []string
		for name := range it.man.Requires.Extensions {
			deps = append(deps, "extensions/"+name)
		}
		for name := range it.man.Requires.Skins {
			deps = append(deps, "skins/"+name)
		}
		depMap[it.key] = deps
	}

	var sum Summary
	var addLines []string
	extN, skinN := 0, 0

	installed := 0
	for _, it := range done {
		if it.keep {
			continue
		}
		installed++
		reporter.Progress("installing %d/%d packages (%s)...", installed, installs, it.res.Name)
		if it.direct && pl.opts.Exact {
			it.lockSpec = exactValue(it)
		}
		if !it.direct {
			it.lockSpec = "dep"
		}
		lockSpec := it.lockSpec

		dest := pl.destPath(it.key)
		if !pl.opts.DryRun && !pl.opts.LockfileOnly {
			uid, gid, had := statOwner(dest)
			if it.res.Local != "" {
				if err := linkLocal(it.res.Local, dest, pl.opts.Force); err != nil {
					pl.cleanupTemps(done)
					return sum, nil, 0, 0, err
				}
			} else if it.pkgRoot != "" {
				if err := pl.applyPkgPatch(ctx, it, reporter); err != nil {
					pl.cleanupTemps(done)
					return sum, nil, 0, 0, err
				}
				if err := archive.Swap(it.pkgRoot, dest); err != nil {
					pl.cleanupTemps(done)
					return sum, nil, 0, 0, err
				}
				os.RemoveAll(it.tmpDir)
				it.tmpDir = ""
				if it.res.Clone == "" && source.IsFullSHA(it.res.SHA) {
					if err := manifest.WriteGitInfo(dest, it.res.SHA, it.res.Date, it.res.Source); err != nil {
						pl.cleanupTemps(done)
						return sum, nil, 0, 0, err
					}
				}
			}
			if err := project.WriteStamp(dest, project.Stamp{SHA: it.res.SHA, Ref: it.res.Ref, Spec: lockSpec}); err != nil {
				return sum, nil, 0, 0, err
			}
			if it.res.Local == "" {
				if err := keepOwner(dest, uid, gid, had); err != nil {
					return sum, nil, 0, 0, err
				}
			}
		} else {
			os.RemoveAll(it.tmpDir)
			it.tmpDir = ""
		}

		date := ""
		if !it.res.Date.IsZero() {
			date = it.res.Date.UTC().Format(time.RFC3339)
		}
		pkg := project.Package{
			Spec: lockSpec, Ref: it.res.Ref, SHA: it.res.SHA, Date: date,
			Source: it.res.Source, Archive: it.res.Archive, Integrity: it.integrity,
			Checkout: it.res.Clone != "",
			Version:  it.man.Version, Policy: it.res.Policy,
			Dependencies: depMap[it.key],
		}
		pkg.Requires = project.Requires{
			MediaWiki:  it.man.Requires.MediaWiki,
			Extensions: it.man.Requires.Extensions,
			Skins:      it.man.Requires.Skins,
		}
		if old, ok := pl.p.Lock.Packages[it.key]; ok {
			pkg.Patch = old.Patch
		}
		pkg.Composer = string(composer.ModeNone)
		if !pl.opts.DryRun && !pl.opts.LockfileOnly {
			if mode, err := composer.Detect(dest, it.man); err == nil {
				pkg.Composer = string(mode)
			}
		}
		if !pl.opts.DryRun {
			pl.p.Lock.Packages[it.key] = pkg
			if it.direct && !pl.opts.NoSave {
				pl.setManifest(it.key, lockSpec)
			}
			if pl.opts.Disabled && (it.direct || it.kind == OpAdd) {
				pl.setDisabled(it.key, true)
			}
		}

		if it.kind == OpUpdate {
			sum.Updated++
		} else {
			sum.Added++
		}
		pl.Ops = append(pl.Ops, Op{Key: it.key, Kind: it.kind, From: it.fromSHA, To: it.res.SHA})
		line := formatAddLine(it)
		if it.kind == OpUpdate {
			line = formatUpdateLine(it)
		}
		addLines = append(addLines, line)
		if strings.HasPrefix(it.key, "skins/") {
			skinN++
		} else {
			extN++
		}
	}
	return sum, addLines, extN, skinN, nil
}

func keepOwner(dest string, uid, gid int, had bool) error {
	if os.Geteuid() != 0 {
		return nil
	}
	if !had {
		var ok bool
		if uid, gid, ok = statOwner(filepath.Dir(dest)); !ok {
			return nil
		}
	}
	return chownTree(dest, uid, gid)
}

func linkLocal(local, dest string, force bool) error {
	target, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(dest); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			cur, err := os.Readlink(dest)
			if err != nil {
				return err
			}
			same, err := samePath(cur, target)
			if err != nil {
				return err
			}
			if same {
				return nil
			}
			if !force {
				return fmt.Errorf("%s already exists and is not a symlink to %s", dest, target)
			}
			if err := os.Remove(dest); err != nil {
				return err
			}
		} else if force {
			if err := os.RemoveAll(dest); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("%s already exists", dest)
		}
	}
	return os.Symlink(target, dest)
}

func samePath(a, b string) (bool, error) {
	var err error
	if a, err = filepath.Abs(a); err != nil {
		return false, err
	}
	if b, err = filepath.Abs(b); err != nil {
		return false, err
	}
	return filepath.Clean(a) == filepath.Clean(b), nil
}

func stampMatch(dest string, lp project.Package) bool {
	s, ok := project.ReadStamp(dest)
	if !ok || s.SHA != lp.SHA || s.Ref != lp.Ref {
		return false
	}
	info, err := os.Lstat(dest)
	return err == nil && (info.Mode()&os.ModeSymlink != 0 || archive.CheckSubmodules(dest) == nil)
}

func hasCheckout(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && info.IsDir()
}

func (pl *Plan) applyPkgPatch(ctx context.Context, it *workItem, reporter *ui.Reporter) error {
	rel, ok := pl.p.Manifest.PatchedDependencies[it.key]
	if !ok || rel == "" {
		return nil
	}
	path := rel
	if !filepath.IsAbs(path) {
		path = filepath.Join(pl.p.Root, rel)
	}
	err := patch.Apply(ctx, path, it.pkgRoot)
	if err != nil {
		if pl.opts.Force {
			reporter.Warn("patch %s failed for %s@%s; installing unpatched", rel, it.res.Name, shortSHA(it.res.SHA))
			return nil
		}
		return fmt.Errorf("patch %s does not apply to %s@%s: %w", rel, it.res.Name, shortSHA(it.res.SHA), err)
	}
	if err := archive.CheckSubmodules(it.pkgRoot); err != nil {
		return fmt.Errorf("patch %s leaves %s@%s incomplete: %w", rel, it.res.Name, shortSHA(it.res.SHA), err)
	}
	return nil
}

func (pl *Plan) cleanupTemps(items []*workItem) {
	for _, it := range items {
		if it.tmpDir != "" {
			os.RemoveAll(it.tmpDir)
		}
	}
}
