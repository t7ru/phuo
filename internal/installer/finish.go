package installer

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t7ru/phuo/internal/composer"
	"github.com/t7ru/phuo/internal/manifest"
	"github.com/t7ru/phuo/internal/mw"
	"github.com/t7ru/phuo/internal/ui"
	"golang.org/x/sync/errgroup"
)

func (pl *Plan) warnShadows(reporter *ui.Reporter, done []*workItem) {
	// only this run's packages are checked
	// so pre-existing conflicts don't re-warn
	touched := make(map[string]bool, len(done))
	for _, it := range done {
		if !it.keep {
			touched[it.key] = true
		}
	}
	if len(touched) == 0 {
		return
	}
	dirs := make(map[string]string, len(pl.p.Lock.Packages))
	for key := range pl.p.Lock.Packages {
		dirs[key] = pl.destPath(key)
	}
	shadows, err := composer.DetectShadows(pl.p.Root, dirs)
	if err != nil {
		reporter.Warn("composer: %v", err)
		return
	}
	for _, s := range shadows {
		if slices.ContainsFunc(s.Copies, func(c composer.ShadowCopy) bool { return touched[c.Where] }) {
			reporter.Warn("%s (%s)", s, s.Note())
		}
	}
}

func (pl *Plan) alignShadows(ctx context.Context, reporter *ui.Reporter) error {
	if pl.opts.NoComposer || pl.p.Manifest.Composer.Disabled() {
		return nil
	}
	bin, _ := pl.p.Manifest.Composer.Value("composer")
	aligned, err := composer.Align(ctx, bin, pl.p.Root, pl.vendoredDirs(), nil)
	for _, line := range aligned {
		reporter.Step("composer: aligned %s", line)
	}
	return err
}

func (pl *Plan) reportAlign(reporter *ui.Reporter) error {
	for _, dir := range pl.vendoredDirs() {
		pins, err := composer.PinArgs(pl.p.Root, dir)
		if err != nil {
			return err
		}
		if len(pins) == 0 {
			continue
		}
		rel, rerr := filepath.Rel(pl.p.Root, dir)
		if rerr != nil {
			rel = dir
		}
		reporter.Info("would align %s (%s)", filepath.ToSlash(rel), strings.Join(pins, "; "))
	}
	return nil
}

func (pl *Plan) vendoredDirs() []string {
	keys := make([]string, 0, len(pl.p.Lock.Packages))
	for key, lp := range pl.p.Lock.Packages {
		if composer.Mode(lp.Composer) == composer.ModeVendored {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	dirs := make([]string, len(keys))
	for i, key := range keys {
		dirs[i] = pl.destPath(key)
	}
	return dirs
}

func (pl *Plan) composerPlan(done []*workItem) composer.Plan {
	var p composer.Plan
	stale := composer.RootStale(pl.p.Root)
	for _, it := range done {
		lp := pl.p.Lock.Packages[it.key]
		switch composer.Mode(lp.Composer) {
		case composer.ModeMerged:
			if !it.keep || stale {
				p.Include = append(p.Include, it.key+"/composer.json")
			}
		case composer.ModeVendored:
			if composer.NeedsInstall(pl.destPath(it.key), composer.ModeVendored) {
				p.InstallIn = append(p.InstallIn, pl.destPath(it.key))
			}
		}
	}
	return p
}

func (pl *Plan) finishMW(ctx context.Context, reporter *ui.Reporter, cplan composer.Plan, done []*workItem) error {
	if pl.opts.DryRun {
		return pl.reportAlign(reporter)
	}
	if pl.opts.LockfileOnly {
		return nil
	}
	path, f, ok, err := pl.localSettings()
	if err != nil {
		return err
	}
	if ok {
		if err := pl.writeLocalSettings(reporter, path, f); err != nil {
			return err
		}
	}
	pl.platformWarn(ctx, reporter, done)
	if err := pl.runComposer(ctx, reporter, cplan); err != nil {
		return err
	}
	if err := pl.alignShadows(ctx, reporter); err != nil {
		return err
	}
	var keys []string
	for _, it := range done {
		if !it.keep && !pl.disabled(it.key) {
			keys = append(keys, it.key)
		}
	}
	pl.schemaPrompt(ctx, reporter, keys)
	return nil
}

func (pl *Plan) runComposer(ctx context.Context, reporter *ui.Reporter, cplan composer.Plan) error {
	if pl.opts.NoComposer || pl.p.Manifest.Composer.Disabled() {
		return nil
	}
	bin, _ := pl.p.Manifest.Composer.Value("composer")
	idle := len(cplan.Include) == 0 && len(cplan.Exclude) == 0 && len(cplan.InstallIn) == 0
	if idle {
		reporter.Step("composer: nothing to do")
		return nil
	}
	var buf bytes.Buffer
	updated, err := composer.Apply(ctx, pl.p.Root, bin, cplan, &buf)
	if err != nil {
		line := lastLine(buf.String())
		if line != "" {
			reporter.Error("%s", line)
		}
		return err
	}
	if updated {
		reporter.Step("composer: updated")
	} else {
		reporter.Step("composer: nothing to do")
	}
	return nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	_, line, ok := strings.CutLast(s, "\n")
	if !ok {
		return s
	}
	return strings.TrimSpace(line)
}

func (pl *Plan) platformWarn(ctx context.Context, reporter *ui.Reporter, done []*workItem) {
	var fresh []*workItem
	for _, it := range done {
		if !it.keep && len(it.man.Requires.Platform) > 0 {
			fresh = append(fresh, it)
		}
	}
	if len(fresh) == 0 || pl.p.Manifest.PHP.Disabled() {
		return
	}
	bin, _ := pl.p.Manifest.PHP.Value("php")
	php := mw.PHP{Bin: bin, Root: pl.p.Root}
	if !php.Available() {
		return
	}
	plat, err := php.Platform(ctx)
	if err != nil {
		reporter.Warn("php: %v", err)
		return
	}
	for _, it := range fresh {
		for _, msg := range it.man.UnmetPlatform(plat.PHP, plat.Modules, plat.Abilities) {
			reporter.Warn("%s: %s", it.key, msg)
		}
	}
}

func (pl *Plan) schemaPrompt(ctx context.Context, reporter *ui.Reporter, keys []string) {
	if len(keys) == 0 {
		return
	}
	hit := make([]bool, len(keys))
	g := new(errgroup.Group)
	g.SetLimit(pl.jobs())
	for i, key := range keys {
		g.Go(func() error {
			ok, err := manifest.HasSchemaUpdates(pl.destPath(key))
			hit[i] = err == nil && ok
			return nil
		})
	}
	_ = g.Wait()
	var need []string
	for i, ok := range hit {
		if ok {
			need = append(need, keyName(keys[i]))
		}
	}
	if len(need) == 0 {
		return
	}
	if pl.opts.Revert {
		reporter.Warn("%s: database schema not reverted", strings.Join(need, ", "))
		return
	}
	hint := fmt.Sprintf("%s may change the database schema; run: phuo run update --quick (or pass --update-db)", strings.Join(need, ", "))
	phpBin, phpOK := pl.p.Manifest.PHP.Value("php")
	p := mw.PHP{Bin: phpBin, Root: pl.p.Root}
	if phpOK && p.Available() {
		if pl.opts.UpdateDB || pl.opts.SkipExternal || (pl.opts.Ask != nil && pl.opts.Ask(fmt.Sprintf("Run update.php now? (%s may have changed the schema)", strings.Join(need, ", ")))) {
			skip := pl.opts.SkipExternal
			if !skip {
				if ok, msg, err := p.ComposerLockUpToDate(ctx); err == nil && !ok {
					line, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
					reporter.Warn("composer.lock not up to date: %s", line)
					if pl.opts.AskSkip == nil || !pl.opts.AskSkip("Run update.php with --skip-external-dependencies?") {
						reporter.Warn("update.php skipped; run: composer update --no-dev (or pass --no-ext)")
						return
					}
					skip = true
				}
			}
			if err := p.UpdateDB(ctx, nil, skip); err != nil {
				reporter.Warn("update.php: %v", err)
			}
			return
		}
	}
	reporter.Info("%s", hint)
}
