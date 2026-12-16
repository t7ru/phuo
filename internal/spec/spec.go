package spec

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

type Kind uint8

const (
	Registry Kind = iota
	GitHub
	GitLab
	Git
	Archive
	Local
)

type Spec struct {
	Name string // install dir and is empty for a ref-only value
	Kind Kind
	Repo string
	Ref  string
	SHA  string // registry #sha after the ref
	Skin bool
}

var (
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)
	refOnlyRe = regexp.MustCompile(`^(REL\d+_\d+|master|main)$`)
)

func Parse(s string) (Spec, error) {
	var p Spec
	if rest, ok := strings.CutPrefix(s, "skin:"); ok {
		p.Skin, s = true, rest
	}
	if norm, skin, ok, wiki := normalizeMediaWiki(s); ok || wiki {
		if !ok {
			return p, fmt.Errorf("unrecognised spec %q", s)
		}
		p.Skin = p.Skin || skin
		s = norm
	}
	// "Alias@<source>" but not "git@host:..."
	// a credentialed URL ("https://u:p@host") fails nameRe
	if !strings.HasPrefix(s, "git@") {
		if name, src, ok := strings.Cut(s, "@"); ok && nameRe.MatchString(name) {
			p.Name, s = name, src
		}
	}
	s, p.Ref, _ = strings.Cut(s, "#")
	switch {
	case s == "" || s == "*" || nameRe.MatchString(s):
		p.Kind = Registry
		if isPinSHA(p.Ref) {
			p.SHA, p.Ref = p.Ref, ""
		}
		// bare REL*/master/main are refs
		// hit yourself if you think they're package names
		if s != "" && s != "*" && (p.Name != "" || refOnlyRe.MatchString(s)) {
			p.Ref = s
		} else if s != "" && s != "*" {
			p.Name = s
		}
	case strings.HasPrefix(s, "github:"):
		p.Kind, p.Repo = GitHub, strings.TrimSuffix(s[7:], "/")
	case strings.HasPrefix(s, "gitlab:"):
		p.Kind, p.Repo = GitLab, strings.TrimSuffix(s[7:], "/")
	case strings.HasPrefix(s, "git+"), strings.HasPrefix(s, "git@"), strings.HasSuffix(s, ".git"):
		p.Kind, p.Repo = Git, s // keep git+ so String round-trips
	case strings.HasPrefix(s, "file:"):
		p.Kind, p.Repo = Local, s[5:]
	case strings.Contains(s, "://"):
		p.Kind, p.Repo = Archive, s
	default:
		return p, fmt.Errorf("unrecognised spec %q", s)
	}
	if p.Kind == GitHub || p.Kind == GitLab {
		o, r, ok := strings.Cut(p.Repo, "/")
		if !ok || o == "" || r == "" || (p.Kind == GitHub && strings.Contains(r, "/")) {
			kind := "github"
			if p.Kind == GitLab {
				kind = "gitlab"
			}
			return p, fmt.Errorf("%s spec must be owner/repo, got %q", kind, p.Repo)
		}
	}
	if p.Name == "" && p.Kind != Registry {
		p.Name = deriveName(p.Repo)
	}
	return p, nil
}

func (s Spec) String() string {
	body := s.body()
	if s.Skin {
		return "skin:" + body
	}
	return body
}

func (s Spec) body() string {
	switch s.Kind {
	case Registry:
		var base string
		switch {
		case s.Name != "" && s.Ref != "":
			base = s.Name + "@" + s.Ref
		case s.Name != "":
			base = s.Name
		case s.Ref != "":
			base = s.Ref
		default:
			base = "*"
		}
		if s.SHA != "" {
			return base + "#" + s.SHA
		}
		return base
	case GitHub:
		return s.alias("github:" + s.Repo)
	case GitLab:
		return s.alias("gitlab:" + s.Repo)
	case Git:
		return s.alias(s.Repo)
	case Archive:
		return s.alias(s.Repo)
	case Local:
		return s.alias("file:" + s.Repo)
	default:
		return "*"
	}
}

func (s Spec) alias(src string) string {
	if s.Ref != "" {
		src += "#" + s.Ref
	}
	if s.Name != "" && s.Name != deriveName(s.Repo) {
		return s.Name + "@" + src
	}
	return src
}

// wiki stays set when a mediawiki.org URL is not a package name
func normalizeMediaWiki(s string) (norm string, skin, ok, wiki bool) {
	raw := s
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || !strings.EqualFold(strings.TrimPrefix(u.Hostname(), "www."), "mediawiki.org") {
			return "", false, false, false
		}
		wiki = true
		raw = strings.Trim(strings.TrimPrefix(u.EscapedPath(), "/wiki/"), "/")
		if title := u.Query().Get("title"); title != "" && strings.HasSuffix(u.Path, "/index.php") {
			raw = title
		}
		if decoded, err := url.PathUnescape(raw); err == nil {
			raw = decoded
		}
	}
	switch {
	case len(raw) > len("Extension:") && strings.EqualFold(raw[:len("Extension:")], "Extension:"):
		raw = raw[len("Extension:"):]
	case len(raw) > len("Skin:") && strings.EqualFold(raw[:len("Skin:")], "Skin:"):
		raw = raw[len("Skin:"):]
		skin = true
	default:
		return "", false, false, wiki
	}
	name, _, _ := strings.Cut(raw, "@")
	name, _, _ = strings.Cut(name, "#")
	if !nameRe.MatchString(name) {
		return "", false, false, wiki
	}
	return raw, skin, true, wiki
}

func isPinSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			continue
		}
		return false
	}
	return true
}

var repoPrefixes = []struct {
	prefix string
	skin   bool
}{
	{"mediawiki-extensions-", false},
	{"mediawiki-extension-", false},
	{"mediawiki-skins-", true},
}

func SplitRepoPrefix(repo string) (name string, skin, ok bool) {
	for _, p := range repoPrefixes {
		if name, ok = strings.CutPrefix(repo, p.prefix); ok {
			return name, p.skin, true
		}
	}
	return "", false, false
}

func RepoPrefixes(skin bool) []string {
	out := make([]string, 0, len(repoPrefixes))
	for _, p := range repoPrefixes {
		if p.skin == skin {
			out = append(out, p.prefix)
		}
	}
	for _, p := range repoPrefixes {
		if p.skin != skin {
			out = append(out, p.prefix)
		}
	}
	return out
}

func deriveName(repo string) string {
	s, _, _ := strings.Cut(strings.TrimPrefix(repo, "git+"), "?")
	s = strings.TrimSuffix(s, "/")
	if i := strings.LastIndexAny(s, `/:\`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(s, ".git")
	if name, _, ok := SplitRepoPrefix(s); ok {
		return name
	}
	return s
}
