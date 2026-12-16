package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	json "encoding/json/v2"

	"github.com/t7ru/phuo/internal/spec"
)

type addCandidate struct {
	Spec spec.Spec
	Desc string
}

func isForgeQuery(q string) bool {
	return strings.HasPrefix(q, "github:") || strings.HasPrefix(q, "gitlab:")
}

func forgeSearch(ctx context.Context, c *http.Client, q string) ([]addCandidate, error) {
	kind, rest := spec.GitLab, strings.TrimPrefix(q, "gitlab:")
	prefix := "gitlab"
	if after, ok := strings.CutPrefix(q, "github:"); ok {
		kind, rest, prefix = spec.GitHub, after, "github"
	}
	name := strings.TrimSuffix(strings.TrimSpace(rest), "/")
	if name == "" {
		return nil, userErr(prefix + ": expected an owner or group after the prefix")
	}
	var (
		repos []forgeRepo
		err   error
	)
	switch kind {
	case spec.GitHub:
		if strings.Contains(name, "/") {
			return nil, userErr("github: search takes an owner or organization, not owner/repo")
		}
		repos, err = githubOwnerRepos(ctx, c, name)
	case spec.GitLab:
		repos, err = gitlabNamespaceRepos(ctx, c, name)
	}
	if err != nil {
		return nil, err
	}
	out := make([]addCandidate, 0, len(repos))
	for _, r := range repos {
		pkg, skin, ok := spec.SplitRepoPrefix(r.Name)
		if !ok || pkg == "" {
			continue
		}
		out = append(out, addCandidate{
			Spec: spec.Spec{Name: pkg, Kind: kind, Repo: r.Path, Skin: skin},
			Desc: r.Desc,
		})
	}
	slices.SortFunc(out, func(a, b addCandidate) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Spec.Name), strings.ToLower(b.Spec.Name)), cmp.Compare(a.Spec.Repo, b.Spec.Repo))
	})
	return out, nil
}

type forgeRepo struct {
	Name string
	Path string
	Desc string
}

func forgeDesc(d *string) string {
	if d == nil {
		return ""
	}
	return strings.Join(strings.Fields(*d), " ")
}

func githubOwnerRepos(ctx context.Context, c *http.Client, owner string) ([]forgeRepo, error) {
	var out []forgeRepo
	// works for both users and organizations
	for page := 1; ; page++ {
		u := fmt.Sprintf("https://api.github.com/users/%s/repos?per_page=100&type=owner&page=%d", url.PathEscape(owner), page)
		var repos []struct {
			Name        string  `json:"name"`
			FullName    string  `json:"full_name"`
			Description *string `json:"description"`
		}
		if err := forgeGet(ctx, c, u, &repos); err != nil {
			if se, ok := errors.AsType[*forgeHTTPError](err); ok && se.Code == http.StatusNotFound {
				return nil, userErr(fmt.Sprintf("github: %q not found", owner))
			}
			return nil, err
		}
		for _, r := range repos {
			out = append(out, forgeRepo{Name: r.Name, Path: r.FullName, Desc: forgeDesc(r.Description)})
		}
		if len(repos) < 100 {
			return out, nil
		}
	}
}

type gitlabProject struct {
	Path              string  `json:"path"`
	PathWithNamespace string  `json:"path_with_namespace"`
	Description       *string `json:"description"`
}

func gitlabNamespaceRepos(ctx context.Context, c *http.Client, ns string) ([]forgeRepo, error) {
	projects, err := gitlabProjects(ctx, c, "/groups/"+url.PathEscape(ns)+"/projects?include_subgroups=true")
	if err != nil {
		if se, ok := errors.AsType[*forgeHTTPError](err); !ok || se.Code != http.StatusNotFound {
			return nil, err
		}
		if strings.Contains(ns, "/") {
			return nil, userErr(fmt.Sprintf("gitlab: %q not found", ns))
		}
		id, err := gitlabUserID(ctx, c, ns)
		if err != nil {
			return nil, err
		}
		projects, err = gitlabProjects(ctx, c, "/users/"+strconv.FormatInt(id, 10)+"/projects")
		if err != nil {
			return nil, err
		}
	}
	out := make([]forgeRepo, 0, len(projects))
	for _, p := range projects {
		out = append(out, forgeRepo{Name: p.Path, Path: p.PathWithNamespace, Desc: forgeDesc(p.Description)})
	}
	return out, nil
}

func gitlabProjects(ctx context.Context, c *http.Client, path string) ([]gitlabProject, error) {
	var out []gitlabProject
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; ; page++ {
		u := "https://gitlab.com/api/v4" + path + sep + "per_page=100&simple=true&page=" + strconv.Itoa(page)
		var projects []gitlabProject
		if err := forgeGet(ctx, c, u, &projects); err != nil {
			return nil, err
		}
		out = append(out, projects...)
		if len(projects) < 100 {
			return out, nil
		}
	}
}

func gitlabUserID(ctx context.Context, c *http.Client, name string) (int64, error) {
	u := "https://gitlab.com/api/v4/users?username=" + url.QueryEscape(name)
	var users []struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := forgeGet(ctx, c, u, &users); err != nil {
		return 0, err
	}
	for _, user := range users {
		if strings.EqualFold(user.Username, name) {
			return user.ID, nil
		}
	}
	return 0, userErr(fmt.Sprintf("gitlab: %q not found", name))
}

type forgeHTTPError struct {
	URL  string
	Code int
	Env  string
}

func (e *forgeHTTPError) Error() string {
	if e.Env != "" && (e.Code == http.StatusForbidden || e.Code == http.StatusTooManyRequests) {
		return fmt.Sprintf("%s: HTTP %d (set %s for a higher API limit or check access)", e.URL, e.Code, e.Env)
	}
	return fmt.Sprintf("%s: HTTP %d", e.URL, e.Code)
}

func forgeGet(ctx context.Context, c *http.Client, u string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var env string
		switch req.URL.Host {
		case "api.github.com":
			env = "GITHUB_TOKEN/GH_TOKEN"
		case "gitlab.com":
			env = "GITLAB_TOKEN"
		}
		return &forgeHTTPError{URL: u, Code: res.StatusCode, Env: env}
	}
	return json.UnmarshalRead(res.Body, dest)
}
