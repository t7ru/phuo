package installer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t7ru/phuo/internal/localsettings"
	"github.com/t7ru/phuo/internal/ui"
)

func (pl *Plan) SetLoad(ctx context.Context, reporter *ui.Reporter, names []string, on bool) error {
	path, f, ok, err := pl.localSettings()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("phuo does not manage LocalSettings.php here (missing, \"localSettings\": false, or --no-load)")
	}
	idx := pl.requireIndex()
	off := func(key string) bool { return pl.off(f, key) }
	keys := make([]string, 0, len(names))
	for _, n := range names {
		key, err := pl.p.Lock.Lookup(n)
		if err != nil {
			return err
		}
		keys = append(keys, key)
	}
	var changed []string
	if on {
		// requirements come along, otherwise mediawiki refuses to start
		for i := 0; i < len(keys); i++ {
			req := pl.p.Lock.Packages[keys[i]].Requires
			for typ, m := range map[string]map[string]string{"extensions/": req.Extensions, "skins/": req.Skins} {
				for n := range m {
					k := typ + n
					if _, ok := pl.p.Lock.Packages[k]; ok && off(k) && !slices.Contains(keys, k) {
						keys = append(keys, k)
					}
				}
			}
		}
		for _, key := range keys {
			if f.Outside.Has(key) || f.InBlock.Has(key) {
				reporter.Info("%s is already enabled", keyName(key))
				continue
			}
			pl.setDisabled(key, false)
			changed = append(changed, key)
		}
		// an explicit enable beats a commented-out user line
		// once in the block, scans report it as loaded
		f.Disabled.Extensions = slices.DeleteFunc(f.Disabled.Extensions, func(n string) bool { return slices.Contains(changed, "extensions/"+n) })
		f.Disabled.Skins = slices.DeleteFunc(f.Disabled.Skins, func(n string) bool { return slices.Contains(changed, "skins/"+n) })
	} else {
		for _, key := range keys {
			if f.Outside.Has(key) {
				return fmt.Errorf("%s is loaded by your own line at %s:%d; comment that line out to disable it",
					keyName(key), filepath.Base(path), f.Line[key])
			}
			need := slices.DeleteFunc(liveDeps(idx, key, pl.p.Lock.Packages), func(k string) bool { return off(k) || slices.Contains(keys, k) })
			if len(need) > 0 {
				return fmt.Errorf("%s is required by %s; disable those too", keyName(key), joinNames(need))
			}
		}
		for _, key := range keys {
			if off(key) {
				reporter.Info("%s is already disabled", keyName(key))
				continue
			}
			pl.setDisabled(key, true)
			changed = append(changed, key)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := pl.p.Save(); err != nil {
		return err
	}
	if err := pl.writeLocalSettings(reporter, path, f); err != nil {
		return err
	}
	if on {
		pl.schemaPrompt(ctx, reporter, changed)
	}
	return nil
}

// ok is false when phuo must leave LocalSettings.php alone
func (pl *Plan) localSettings() (path string, f localsettings.File, ok bool, err error) {
	if pl.opts.NoLoad || pl.p.Manifest.LocalSettings.Disabled() {
		return "", f, false, nil
	}
	path, _ = pl.p.Manifest.LocalSettings.Value("LocalSettings.php")
	if !filepath.IsAbs(path) {
		path = filepath.Join(pl.p.Root, path)
	}
	f, err = localsettings.Scan(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", f, false, nil
	}
	return path, f, err == nil, err
}

func loadSet(l localsettings.Loads) map[string]struct{} {
	m := make(map[string]struct{}, len(l.Extensions)+len(l.Skins))
	for _, n := range l.Extensions {
		m["extensions/"+n] = struct{}{}
	}
	for _, n := range l.Skins {
		m["skins/"+n] = struct{}{}
	}
	return m
}

func (pl *Plan) writeLocalSettings(reporter *ui.Reporter, path string, f localsettings.File) error {
	var want localsettings.Loads
	var added, removed []string
	outside := loadSet(f.Outside)
	inBlock := loadSet(f.InBlock)
	disabledLS := loadSet(f.Disabled)
	disabledMan := make(map[string]struct{}, len(pl.p.Manifest.Disabled))
	for _, k := range pl.p.Manifest.Disabled {
		disabledMan[k] = struct{}{}
	}
	idx := pl.requireIndex()
	off := func(key string) bool {
		if _, ok := outside[key]; ok {
			return false
		}
		_, d := disabledMan[key]
		_, l := disabledLS[key]
		return d || l
	}
	wantSet := make(map[string]struct{}, len(pl.p.Lock.Packages))
	for key := range pl.p.Lock.Packages {
		if _, ok := outside[key]; ok {
			continue
		}
		if off(key) {
			req := slices.DeleteFunc(liveDeps(idx, key, pl.p.Lock.Packages), off)
			_, manOff := disabledMan[key]
			switch {
			case len(req) == 0:
			case manOff:
				reporter.Warn("%s is disabled, but %s requires it; MediaWiki will refuse to start (phuo enable %s)",
					keyName(key), joinNames(req), keyName(key))
			default:
				reporter.Warn("%s is commented out at %s:%d, but %s requires it; MediaWiki will refuse to start",
					keyName(key), filepath.Base(path), f.Line[key], joinNames(req))
			}
			continue
		}
		want.Add(key)
		wantSet[key] = struct{}{}
		if _, ok := inBlock[key]; !ok {
			added = append(added, keyName(key))
		}
	}
	for _, l := range []struct {
		typ   string
		names []string
	}{{"extensions/", f.InBlock.Extensions}, {"skins/", f.InBlock.Skins}} {
		for _, n := range l.names {
			if _, ok := wantSet[l.typ+n]; !ok {
				removed = append(removed, n)
			}
		}
	}
	changed, err := f.Write(path, want)
	if err != nil || !changed {
		return err
	}
	slices.Sort(added)
	slices.Sort(removed)
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "added "+strings.Join(added, ", "))
	}
	if len(removed) > 0 {
		parts = append(parts, "removed "+strings.Join(removed, ", "))
	}
	if len(parts) == 0 {
		parts = []string{"updated"}
	}
	reporter.Step("%s: %s", filepath.Base(path), strings.Join(parts, "; "))
	return nil
}
