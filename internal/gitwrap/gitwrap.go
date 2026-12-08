package gitwrap

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v6/plumbing/transport/ssh"
	"github.com/go-git/go-git/v6/plumbing/transport/ssh/sshagent"
	"github.com/go-git/go-git/v6/storage/memory"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"github.com/t7ru/phuo/internal/fetch"
)

type Commit struct {
	SHA, Author, Email string
	Date               time.Time
	Subject            string
}

var errStopWalk = errors.New("stop walk")

func Clone(ctx context.Context, rawurl, dest, ref string, full bool) error {
	u := strings.TrimPrefix(rawurl, "git+")
	opts, cleanup, err := authFor(u)
	if err != nil {
		return err
	}
	defer cleanup()
	depth := 0
	if !full {
		depth = 1
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	var repo *git.Repository
	if isFullSHA(ref) {
		repo, err = cloneSHA(ctx, u, dest, ref, depth, opts)
	} else {
		repo, err = cloneRef(ctx, u, dest, ref, depth, full, opts)
	}
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()
	if found, err := checkLFS(dest); err != nil {
		return err
	} else if found != "" {
		rel, rerr := filepath.Rel(dest, found)
		if rerr != nil {
			rel = found
		}
		return fmt.Errorf("clone %s: LFS not supported (%s uses filter=lfs)", u, rel)
	}
	if _, err := os.Lstat(filepath.Join(dest, ".gitmodules")); err == nil {
		wt, err := repo.Worktree()
		if err != nil {
			return err
		}
		subs, err := wt.Submodules()
		if err != nil {
			return err
		}
		if err := subs.UpdateContext(ctx, &git.SubmoduleUpdateOptions{
			Init:              true,
			RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
			Depth:             depth,
			ClientOptions:     opts,
		}); err != nil {
			return fmt.Errorf("clone %s: submodules: %w", u, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func cloneRef(ctx context.Context, u, dest, ref string, depth int, full bool, opts []client.Option) (*git.Repository, error) {
	o := &git.CloneOptions{
		URL:           u,
		ClientOptions: opts,
		SingleBranch:  !full,
		Depth:         depth,
	}
	if ref == "" || ref == "HEAD" {
		o.ReferenceName = plumbing.HEAD
	} else {
		o.ReferenceName = plumbing.NewBranchReferenceName(ref)
	}
	repo, err := git.PlainCloneContext(ctx, dest, o)
	if err != nil && ref != "" && ref != "HEAD" {
		if rmErr := os.RemoveAll(dest); rmErr != nil {
			return nil, rmErr
		}
		o.ReferenceName = plumbing.NewTagReferenceName(ref)
		repo, err = git.PlainCloneContext(ctx, dest, o)
	}
	if err != nil {
		return nil, fmt.Errorf("clone %s: %w", u, err)
	}
	return repo, nil
}

func cloneSHA(ctx context.Context, u, dest, sha string, depth int, opts []client.Option) (*git.Repository, error) {
	h, ok := plumbing.FromHex(sha)
	if !ok {
		return nil, fmt.Errorf("clone %s: invalid sha %q", u, sha)
	}
	repo, err := git.PlainInit(dest, false)
	if err != nil {
		return nil, err
	}
	branches := []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"}
	if _, err := repo.CreateRemote(&config.RemoteConfig{
		Name:  "origin",
		URLs:  []string{u},
		Fetch: branches,
	}); err != nil {
		return nil, err
	}
	fetch := func(specs []config.RefSpec, d int) error {
		err := repo.FetchContext(ctx, &git.FetchOptions{
			RemoteName:    "origin",
			RefSpecs:      specs,
			Depth:         d,
			Tags:          git.NoTags,
			ClientOptions: opts,
		})
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	}
	err = fetch([]config.RefSpec{config.RefSpec(sha + ":" + sha)}, depth)
	if errors.Is(err, git.ErrExactSHA1NotSupported) {
		if err := fetch(branches, depth); err != nil {
			return nil, fmt.Errorf("fetch %s@%s: %w", u, sha, err)
		}
		wt, err := repo.Worktree()
		if err != nil {
			return nil, err
		}
		err = wt.Checkout(&git.CheckoutOptions{Hash: h})
		if errors.Is(err, plumbing.ErrObjectNotFound) && depth == 1 {
			if ferr := fetch(branches, 0); ferr != nil {
				return nil, fmt.Errorf("fetch %s@%s: %w", u, sha, ferr)
			}
			err = wt.Checkout(&git.CheckoutOptions{Hash: h})
		}
		if err != nil {
			return nil, fmt.Errorf("checkout %s: %w", sha, err)
		}
		return repo, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fetch %s@%s: %w", u, sha, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return nil, err
	}
	if err := wt.Checkout(&git.CheckoutOptions{Hash: h}); err != nil {
		return nil, fmt.Errorf("checkout %s: %w", sha, err)
	}
	return repo, nil
}

func LsRemote(ctx context.Context, rawurl, ref string) (string, string, error) {
	u := strings.TrimPrefix(rawurl, "git+")
	opts, cleanup, err := authFor(u)
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin",
		URLs: []string{u},
	})
	refs, err := remote.ListContext(ctx, &git.ListOptions{ClientOptions: opts})
	if err != nil {
		return "", "", fmt.Errorf("ls-remote %s: %w", u, err)
	}
	sha, resolved, err := selectRef(refs, ref)
	if err != nil {
		return "", "", fmt.Errorf("ls-remote %s: %w", u, err)
	}
	return sha, resolved, nil
}

func selectRef(refs []*plumbing.Reference, ref string) (string, string, error) {
	byName := make(map[string]*plumbing.Reference, len(refs))
	for _, r := range refs {
		byName[string(r.Name())] = r
	}
	if ref == "" || ref == "HEAD" {
		head, ok := byName[string(plumbing.HEAD)]
		if !ok {
			return "", "", fmt.Errorf("HEAD not found")
		}
		if head.Type() == plumbing.SymbolicReference {
			target := head.Target()
			t, ok := byName[string(target)]
			if !ok || t.Hash().IsZero() {
				return "", "", fmt.Errorf("HEAD target %s not found", target)
			}
			resolved := "HEAD"
			if rest, ok := strings.CutPrefix(string(target), "refs/heads/"); ok {
				resolved = rest
			}
			return t.Hash().String(), resolved, nil
		}
		if head.Hash().IsZero() {
			return "", "", fmt.Errorf("HEAD not found")
		}
		return head.Hash().String(), "HEAD", nil
	}
	var names []string
	if strings.HasPrefix(ref, "refs/") {
		names = []string{ref}
	} else {
		names = []string{"refs/heads/" + ref, "refs/tags/" + ref}
	}
	for _, n := range names {
		if r, ok := byName[n]; ok && !r.Hash().IsZero() {
			return r.Hash().String(), ref, nil
		}
	}
	if r, ok := byName[ref]; ok && !r.Hash().IsZero() {
		return r.Hash().String(), ref, nil
	}
	return "", "", fmt.Errorf("ref %q not found", ref)
}

func Log(ctx context.Context, localDir, cloneURL, from, to string) ([]Commit, error) {
	var repo *git.Repository
	if localDir != "" {
		r, err := git.PlainOpen(localDir)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", localDir, err)
		}
		repo = r
	} else if cloneURL != "" {
		u := strings.TrimPrefix(cloneURL, "git+")
		opts, cleanup, err := authFor(u)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		tmp, err := os.MkdirTemp("", "phuo-log-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		r, err := git.PlainCloneContext(ctx, filepath.Join(tmp, "repo"), &git.CloneOptions{
			URL:           u,
			Bare:          true,
			ClientOptions: opts,
		})
		if err != nil {
			return nil, fmt.Errorf("clone %s: %w", u, err)
		}
		repo = r
	} else {
		return nil, errors.New("git log: no local checkout or clone URL")
	}
	defer func() { _ = repo.Close() }()
	fromHash, ok1 := plumbing.FromHex(from)
	toHash, ok2 := plumbing.FromHex(to)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("git log: invalid range %q..%q", from, to)
	}
	iter, err := repo.Log(&git.LogOptions{
		From:  toHash,
		To:    fromHash,
		Order: git.LogOrderCommitterTime,
	})
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	defer iter.Close()
	var out []Commit
	err = iter.ForEach(func(c *object.Commit) error {
		if c.Hash.Equal(fromHash) {
			return nil
		}
		subj, _, _ := strings.Cut(c.Message, "\n")
		out = append(out, Commit{
			SHA:     c.Hash.String(),
			Author:  c.Author.Name,
			Email:   c.Author.Email,
			Date:    c.Author.When,
			Subject: strings.TrimSpace(subj),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	return out, nil
}

func checkLFS(dest string) (string, error) {
	var found string
	err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" && path != dest {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".gitattributes" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "filter=lfs") {
			found = path
			return errStopWalk
		}
		return nil
	})
	if errors.Is(err, errStopWalk) {
		return found, nil
	}
	if err != nil {
		return "", err
	}
	return "", nil
}

func authFor(rawurl string) ([]client.Option, func(), error) {
	noop := func() {}
	u, err := transport.ParseURL(rawurl)
	if err != nil {
		return nil, noop, fmt.Errorf("parse %s: %w", rawurl, err)
	}
	switch u.Scheme {
	case "http", "https":
		return httpAuth(u), noop, nil
	case "ssh":
		a, cleanup, err := sshAuth(sshUser(u))
		if err != nil {
			return nil, noop, err
		}
		if a == nil {
			return nil, cleanup, nil
		}
		return []client.Option{client.WithSSHAuth(a)}, cleanup, nil
	default:
		return nil, noop, nil
	}
}

func httpAuth(u *url.URL) []client.Option {
	v := fetch.AuthFor(u.Hostname())
	if v == "" {
		return nil
	}
	user, pass, ok := parseBasicAuth(v)
	if !ok {
		return nil
	}
	return []client.Option{client.WithHTTPAuth(&githttp.BasicAuth{Username: user, Password: pass})}
}

func parseBasicAuth(v string) (string, string, bool) {
	s, ok := strings.CutPrefix(v, "Basic ")
	if !ok {
		return "", "", false
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return "", "", false
	}
	user, pass, _ := strings.Cut(string(b), ":")
	return user, pass, true
}

func sshUser(u *url.URL) string {
	if u.User != nil {
		if name := u.User.Username(); name != "" {
			return name
		}
	}
	return "git"
}

func sshAuth(user string) (client.SSHAuth, func(), error) {
	noop := func() {}
	if user == "" {
		user = "git"
	}
	if sshagent.Available() {
		useAgent := runtime.GOOS == "windows"
		if !useAgent {
			ag, conn, err := sshagent.New()
			if err == nil {
				keys, lerr := ag.List()
				if conn != nil {
					conn.Close()
				}
				useAgent = lerr == nil && len(keys) > 0
			}
		}
		if useAgent {
			if a, err := gitssh.NewSSHAgentAuth(user); err == nil {
				return a, func() { _ = a.Close() }, nil
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, noop, nil
	}
	var encPath string
	var encData []byte
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		path := filepath.Join(home, ".ssh", name)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		signer, err := gossh.ParsePrivateKey(data)
		if err == nil {
			return &gitssh.PublicKeys{User: user, Signer: signer}, noop, nil
		}
		if _, isPass := errors.AsType[*gossh.PassphraseMissingError](err); isPass && encPath == "" {
			encPath, encData = path, data
		}
	}
	if encPath != "" && term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(os.Stderr, "Enter passphrase for %s: ", encPath)
		pw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err == nil {
			if signer, err := gossh.ParsePrivateKeyWithPassphrase(encData, pw); err == nil {
				return &gitssh.PublicKeys{User: user, Signer: signer}, noop, nil
			}
		}
	}
	return nil, noop, nil
}

func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			continue
		}
		return false
	}
	return true
}
