package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"

	"github.com/t7ru/phuo/internal/project"
	"github.com/t7ru/phuo/internal/spec"
	"github.com/t7ru/phuo/internal/ui"
)

func pickOutdated(cli *CLI, rows []outdatedRow, rel string) ([]string, bool, error) {
	if err := requireTTY(cli, "update -i"); err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	lags := map[string]bool{}
	opts := make([]huh.Option[string], 0, len(rows))
	for _, r := range rows {
		label := fmt.Sprintf("%s  %s  %s -> %s", r.Package, r.Ref, r.Current, r.Latest)
		if strings.Contains(r.Flag, "rel") {
			lags[r.Key] = true
			label += "  (" + rel + " available)"
		}
		opts = append(opts, huh.NewOption(label, r.Key).Selected(true))
	}
	selected, err := pickMany("Packages to update", opts)
	if err != nil || len(selected) == 0 {
		return selected, false, err
	}
	for _, k := range selected {
		if lags[k] {
			latest := false
			err := abort(form(huh.NewConfirm().Title(fmt.Sprintf("Move REL pins to %s?", rel)).Value(&latest)))
			return selected, latest, err
		}
	}
	return selected, false, nil
}

const keepRef = "\x00keep"

type headLister interface {
	Heads(ctx context.Context, s spec.Spec) (map[string]string, string, error)
}

// git-kind pins are probed first because
// a missing branch mustn't fail the whole update
func applyLatest(ctx context.Context, cli *CLI, p *project.Project, specs []spec.Spec, lister headLister, rep *ui.Reporter) error {
	for i := range specs {
		sp := &specs[i]
		key := "extensions/" + sp.Name
		if sp.Skin {
			key = "skins/" + sp.Name
		}
		if sp.Kind == spec.Registry {
			moveRel(p, key, sp)
			continue
		}
		probe := *sp
		if !moveRel(p, key, &probe) {
			continue
		}
		headsMap, def, err := lister.Heads(ctx, *sp)
		if err != nil {
			rep.Warn("%s: cannot list branches (%s); keeping %s", sp.Name, firstLine(err.Error()), sp.Ref)
			continue
		}
		if _, ok := headsMap[p.Rel]; ok {
			sp.Ref = p.Rel
			continue
		}
		heads := slices.Sorted(maps.Keys(headsMap))
		if !promptOK(cli) {
			rep.Warn("%s: no %s branch (branches: %s); keeping %s", sp.Name, p.Rel, strings.Join(heads, ", "), sp.Ref)
			continue
		}
		rep.Info("%s (%s): no %s branch found! please choose a ref:", sp.Name, sp.Repo, p.Rel)
		choice, err := pickOne(fmt.Sprintf("%s has no %s branch — choose a ref", sp.Name, p.Rel), branchOptions(heads, def, sp.Ref))
		if err != nil {
			return err
		}
		if choice != keepRef {
			sp.Ref = choice
		}
	}
	return nil
}

func branchOptions(heads []string, def, keep string) []huh.Option[string] {
	seen := map[string]bool{}
	var ordered []string
	add := func(b string) {
		if b != "" && !seen[b] && slices.Contains(heads, b) {
			seen[b] = true
			ordered = append(ordered, b)
		}
	}
	add(def)
	add("master")
	add("main")
	var rels []string
	for _, h := range heads {
		if _, ok := relNum(h); ok {
			rels = append(rels, h)
		}
	}
	slices.SortFunc(rels, func(a, b string) int {
		na, _ := relNum(a)
		nb, _ := relNum(b)
		return nb - na
	})
	for _, r := range rels {
		add(r)
	}
	for _, h := range slices.Sorted(slices.Values(heads)) {
		add(h)
	}
	opts := make([]huh.Option[string], len(ordered), len(ordered)+1)
	for i, b := range ordered {
		label := b
		if b == def {
			label += " (default)"
		}
		opts[i] = huh.NewOption(label, b)
	}
	return append(opts, huh.NewOption("keep "+keep+" (skip)", keepRef))
}
