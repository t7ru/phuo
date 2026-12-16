package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"golang.org/x/sync/errgroup"

	"github.com/t7ru/phuo/internal/project"
	"github.com/t7ru/phuo/internal/registry"
	"github.com/t7ru/phuo/internal/spec"
	"github.com/t7ru/phuo/internal/ui"
)

const pickerRows = 12

func pickOne(title string, opts []huh.Option[string]) (string, error) {
	var out string
	s := huh.NewSelect[string]().
		Title(title).
		Options(opts...).
		Value(&out)
	if len(opts) > pickerRows {
		s.Height(pickerRows + 1)
	}
	return out, abort(form(s))
}

func pickMany(title string, opts []huh.Option[string]) ([]string, error) {
	var out []string
	m := huh.NewMultiSelect[string]().
		Title(title).
		Description("[space] - select; [enter] - confirm").
		Options(opts...).
		Height(min(len(opts), pickerRows) + 2).
		Validate(func(selected []string) error {
			if len(selected) == 0 {
				return errors.New("none selected!")
			}
			return nil
		}).
		Value(&out)
	if err := abort(form(m)); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func installedOpts(p *project.Project, keep func(key string) bool) []huh.Option[string] {
	keys := make([]string, 0, len(p.Lock.Packages))
	for key := range p.Lock.Packages {
		if keep == nil || keep(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	opts := make([]huh.Option[string], 0, len(keys))
	for _, key := range keys {
		opts = append(opts, huh.NewOption(fmt.Sprintf("%-28s %s", keyName(key), shortSHA(p.Lock.Packages[key].SHA)), key))
	}
	return opts
}

func pickAdd(ctx context.Context, cli *CLI, p *project.Project) ([]spec.Spec, error) {
	reg := registryClient(cli, p)
	var q string
	search := huh.NewInput().
		Title("Search extensions and skins").
		Placeholder("e.g. AntiSpoof, Liberty, ProtectSite").
		Validate(huh.ValidateNotEmpty()).
		Value(&q)
	if err := abort(form(search)); err != nil {
		return nil, err
	}
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, userErr("search query is empty")
	}
	var (
		cands []addCandidate
		err   error
	)
	if isForgeQuery(q) {
		if cli.Offline {
			return nil, userErr("offline: cannot search GitHub or GitLab")
		}
		cands, err = forgeSearch(ctx, reg.HTTP, q)
	} else {
		var hits []registry.SearchHit
		hits, err = reg.Search(ctx, q)
		if err == nil {
			hits = slices.DeleteFunc(hits, func(h registry.SearchHit) bool { return !h.Installable })
			for _, h := range hits {
				cands = append(cands, addCandidate{
					Spec: spec.Spec{Kind: spec.Registry, Name: h.Name, Skin: h.Skin},
					Desc: h.Snippet,
				})
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, userErr(fmt.Sprintf("nothing installable matches %q", q))
	}
	opts := make([]huh.Option[string], 0, len(cands))
	bySpec := make(map[string]spec.Spec, len(cands))
	width := ui.Width()
	for _, c := range cands {
		key := c.Spec.String()
		bySpec[key] = c.Spec
		label := c.Spec.Name
		if c.Desc != "" {
			nameW := max(28, len(c.Spec.Name))
			runes := []rune(c.Desc)
			if limit := max(width-nameW-8, 16); len(runes) > limit {
				runes = append(runes[:limit-1], '…')
			}
			label = fmt.Sprintf("%-*s %s", nameW, c.Spec.Name, string(runes))
		}
		opts = append(opts, huh.NewOption(label, key))
	}
	keys, err := pickMany("Packages to add", opts)
	if err != nil || len(keys) == 0 {
		return nil, err
	}

	selected := make([]spec.Spec, 0, len(keys))
	var exts, skins []string
	for _, key := range keys {
		sp := bySpec[key]
		selected = append(selected, sp)
		if sp.Kind != spec.Registry {
			continue
		}
		if sp.Skin {
			skins = append(skins, sp.Name)
		} else {
			exts = append(exts, sp.Name)
		}
	}
	var branches, skinBranches map[string]registry.Branches
	heads := make([]map[string]string, len(selected))
	lister := branchLister(reg)
	var g errgroup.Group
	g.SetLimit(4)
	if len(exts)+len(skins) > 0 {
		g.Go(func() error {
			var err error
			branches, skinBranches, err = reg.Branches(ctx, exts, skins)
			return err
		})
	}
	for i, sp := range selected {
		if sp.Kind == spec.Registry {
			continue
		}
		g.Go(func() error {
			h, _, err := lister.Heads(ctx, sp)
			if err != nil {
				return err
			}
			heads[i] = h
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	refs := make([]string, len(selected))
	fields := make([]huh.Field, 0, len(selected))
	for i, sp := range selected {
		refs[i] = "*"
		label, gitRefs := "* (default branch)", heads[i]
		if sp.Kind == spec.Registry {
			label = "* (follow policy)"
			gitRefs = branches[sp.Name].Refs
			if sp.Skin {
				gitRefs = skinBranches[sp.Name].Refs
			}
		}
		fields = append(fields, huh.NewSelect[string]().
			Title("Ref for "+sp.Name).
			Options(refOptions(label, gitRefs)...).
			Value(&refs[i]))
	}
	if err := abort(form(fields...)); err != nil {
		return nil, err
	}
	yes := false
	if err := abort(form(huh.NewConfirm().
		Title(fmt.Sprintf("Install %d packages?", len(selected))).
		Value(&yes))); err != nil {
		return nil, err
	}
	if !yes {
		return nil, nil
	}
	specs := make([]spec.Spec, 0, len(selected))
	for i, sp := range selected {
		if refs[i] != "*" {
			sp.Ref = refs[i]
		}
		specs = append(specs, sp)
	}
	return specs, nil
}

func refOptions(label string, refs map[string]string) []huh.Option[string] {
	opts := []huh.Option[string]{huh.NewOption(label, "*")}
	for _, r := range slices.Sorted(maps.Keys(refs)) {
		if r = strings.TrimSpace(r); r != "" {
			opts = append(opts, huh.NewOption(r, r))
		}
	}
	return opts
}
