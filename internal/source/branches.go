package source

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/t7ru/phuo/internal/gitproto"
	"github.com/t7ru/phuo/internal/gitwrap"
	"github.com/t7ru/phuo/internal/spec"
)

type BranchLister struct{ http *http.Client }

func NewBranchLister(c *http.Client) *BranchLister {
	return &BranchLister{http: c}
}

func (b *BranchLister) Heads(ctx context.Context, s spec.Spec) (map[string]string, string, error) {
	switch s.Kind {
	case spec.GitHub:
		return b.listHeads(ctx, "https://github.com/"+s.Repo+".git")
	case spec.GitLab:
		return b.listHeads(ctx, "https://gitlab.com/"+s.Repo+".git")
	case spec.Git:
		url := strings.TrimPrefix(s.Repo, "git+")
		if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
			return b.listHeads(ctx, url)
		}
		return gitwrap.ListHeads(ctx, url)
	}
	return nil, "", fmt.Errorf("%s: not a git spec", s.Name)
}

func (b *BranchLister) listHeads(ctx context.Context, url string) (map[string]string, string, error) {
	refs, err := gitproto.LsRefs(ctx, b.http, url, "refs/heads/", "HEAD")
	if err != nil {
		return nil, "", authHint(url, err)
	}
	heads, def := branchHeads(refs)
	return heads, def, nil
}

func branchHeads(refs map[string]string) (map[string]string, string) {
	heads := map[string]string{}
	for ref, sha := range refs {
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			heads[name] = sha
		}
	}
	def := ""
	if headSHA, ok := refs["HEAD"]; ok {
		for _, cand := range []string{"master", "main"} {
			if sha, ok := heads[cand]; ok && sha == headSHA {
				def = cand
				break
			}
		}
		if def == "" {
			for _, h := range slices.Sorted(maps.Keys(heads)) {
				if heads[h] == headSHA {
					def = h
					break
				}
			}
		}
	}
	return heads, def
}
