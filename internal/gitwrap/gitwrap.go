package gitwrap

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/filemode"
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
	u, opts, err := endpoint(rawurl)
	if err != nil {
		return err
	}
	depth := 1
	if full {
		depth = 0
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	var repo *git.Repository
	if h, ok := plumbing.FromHex(ref); ok && len(ref) == 40 {
		repo, err = cloneSHA(ctx, u, dest, h, depth, opts)
	} else {
		repo, err = cloneRef(ctx, u, dest, ref, depth, opts)
	}
	if err != nil {
		return err
	}
	defer repo.Close()
	if found, err := checkLFS(dest); err != nil {
		return err
	} else if found != "" {
		return fmt.Errorf("LFS not supported (%s uses filter=lfs)", found)
	}
	if _, err := os.Lstat(filepath.Join(dest, ".gitmodules")); errors.Is(err, fs.ErrNotExist) {
		return fixModes(repo)
	} else if err != nil {
		return err
	}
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
		return fmt.Errorf("submodules: %w", err)
	}
	return fixModes(repo)
}

// go-git indexes Windows checkouts without exec bits
// so git status would see every 755 file as a mode change
func fixModes(repo *git.Repository) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	cfg, err := repo.Config()
	if err != nil {
		return err
	}
	cfg.Core.FileMode = false
	if err := repo.SetConfig(cfg); err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return err
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	tree, err := commit.Tree()
	if err != nil {
		return err
	}
	modes := map[string]filemode.FileMode{}
	w := object.NewTreeWalker(tree, true, nil)
	for {
		name, e, err := w.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			w.Close()
			return err
		}
		if e.Mode != filemode.Regular && e.Mode != filemode.Dir {
			modes[name] = e.Mode
		}
	}
	w.Close()
	idx, err := repo.Storer.Index()
	if err != nil {
		return err
	}
	for _, e := range idx.Entries {
		if m, ok := modes[e.Name]; ok {
			e.Mode = m
		}
	}
	if err := repo.Storer.SetIndex(idx); err != nil {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	subs, err := wt.Submodules()
	if err != nil {
		return err
	}
	for _, sub := range subs {
		r, err := sub.Repository()
		if err != nil {
			return err
		}
		err = fixModes(r)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func cloneRef(ctx context.Context, u, dest, ref string, depth int, opts []client.Option) (*git.Repository, error) {
	o := &git.CloneOptions{
		URL:           u,
		ClientOptions: opts,
		SingleBranch:  depth > 0,
		Depth:         depth,
		ReferenceName: plumbing.HEAD,
	}
	if ref == "" || ref == "HEAD" {
		return git.PlainCloneContext(ctx, dest, o)
	}
	o.ReferenceName = plumbing.NewBranchReferenceName(ref)
	repo, err := git.PlainCloneContext(ctx, dest, o)
	if !errors.Is(err, git.ErrRemoteRefNotFound) {
		return repo, err
	}
	if err := os.RemoveAll(dest); err != nil {
		return nil, err
	}
	o.ReferenceName = plumbing.NewTagReferenceName(ref)
	return git.PlainCloneContext(ctx, dest, o)
}

func cloneSHA(ctx context.Context, u, dest string, h plumbing.Hash, depth int, opts []client.Option) (*git.Repository, error) {
	repo, err := git.PlainInit(dest, false)
	if err != nil {
		return nil, err
	}
	branches := []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{u}, Fetch: branches}); err != nil {
		return nil, err
	}
	fetch := func(specs []config.RefSpec, depth int) error {
		err := repo.FetchContext(ctx, &git.FetchOptions{RefSpecs: specs, Depth: depth, Tags: git.NoTags, ClientOptions: opts})
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	}
	sha := h.String()
	err = fetch([]config.RefSpec{config.RefSpec(sha + ":" + sha)}, depth)
	if errors.Is(err, git.ErrExactSHA1NotSupported) {
		err = fetch(branches, depth)
	}
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", sha, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return nil, err
	}
	err = wt.Checkout(&git.CheckoutOptions{Hash: h})
	// without exact-sha fetch only shallow branch tips came down
	if errors.Is(err, plumbing.ErrObjectNotFound) && depth > 0 {
		if err = fetch(branches, 0); err == nil {
			err = wt.Checkout(&git.CheckoutOptions{Hash: h})
		}
	}
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", sha, err)
	}
	return repo, nil
}

func ListHeads(ctx context.Context, rawurl string) (map[string]string, string, error) {
	u, opts, err := endpoint(rawurl)
	if err != nil {
		return nil, "", err
	}
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{u}})
	refs, err := remote.ListContext(ctx, &git.ListOptions{ClientOptions: opts})
	if err != nil {
		return nil, "", err
	}
	heads := map[string]string{}
	def := ""
	for _, r := range refs {
		if r.Name() == plumbing.HEAD && r.Type() == plumbing.SymbolicReference {
			def = r.Target().Short()
		}
		if r.Name().IsBranch() {
			heads[r.Name().Short()] = r.Hash().String()
		}
	}
	return heads, def, nil
}

func LsRemote(ctx context.Context, rawurl, ref string) (string, string, error) {
	u, opts, err := endpoint(rawurl)
	if err != nil {
		return "", "", err
	}
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{u}})
	refs, err := remote.ListContext(ctx, &git.ListOptions{ClientOptions: opts, PeelingOption: git.AppendPeeled})
	if err != nil {
		return "", "", err
	}
	return selectRef(refs, ref)
}

func selectRef(refs []*plumbing.Reference, ref string) (string, string, error) {
	byName := make(map[plumbing.ReferenceName]*plumbing.Reference, len(refs))
	for _, r := range refs {
		byName[r.Name()] = r
	}
	if ref == "" || ref == "HEAD" {
		head, ok := byName[plumbing.HEAD]
		if !ok {
			return "", "", fmt.Errorf("HEAD not found")
		}
		if head.Type() != plumbing.SymbolicReference {
			return head.Hash().String(), "HEAD", nil
		}
		t, ok := byName[head.Target()]
		if !ok {
			return "", "", fmt.Errorf("HEAD target %s not found", head.Target())
		}
		resolved := "HEAD"
		if t.Name().IsBranch() {
			resolved = t.Name().Short()
		}
		return t.Hash().String(), resolved, nil
	}
	names := []plumbing.ReferenceName{plumbing.ReferenceName(ref)}
	if !strings.HasPrefix(ref, "refs/") {
		names = []plumbing.ReferenceName{plumbing.NewBranchReferenceName(ref), plumbing.NewTagReferenceName(ref)}
	}
	for _, n := range names {
		if p, ok := byName[plumbing.ReferenceName(string(n)+"^{}")]; ok {
			return p.Hash().String(), ref, nil
		}
		if r, ok := byName[n]; ok {
			return r.Hash().String(), ref, nil
		}
	}
	return "", "", fmt.Errorf("ref %q not found", ref)
}

func Log(ctx context.Context, localDir, cloneURL, from, to string) ([]Commit, error) {
	fromHash, ok1 := plumbing.FromHex(from)
	toHash, ok2 := plumbing.FromHex(to)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("invalid range %q..%q", from, to)
	}
	var repo *git.Repository
	var err error
	if localDir != "" {
		repo, err = git.PlainOpen(localDir)
	} else {
		var u string
		var opts []client.Option
		if u, opts, err = endpoint(cloneURL); err != nil {
			return nil, err
		}
		// extension histories are small enough to keep in memory
		repo, err = git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{URL: u, ClientOptions: opts})
	}
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	iter, err := repo.Log(&git.LogOptions{From: toHash, To: fromHash, Order: git.LogOrderCommitterTime})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []Commit
	err = iter.ForEach(func(c *object.Commit) error {
		// go-git's To is inclusive
		if c.Hash == fromHash {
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
	return out, err
}

func checkLFS(dest string) (string, error) {
	var found string
	err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case d.IsDir() || d.Name() != ".gitattributes":
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "filter=lfs") {
			found = path[len(dest)+1:]
			return errStopWalk
		}
		return nil
	})
	if errors.Is(err, errStopWalk) {
		return found, nil
	}
	return found, err
}

func endpoint(raw string) (string, []client.Option, error) {
	raw = strings.TrimPrefix(raw, "git+")
	u, err := transport.ParseURL(raw)
	if err != nil {
		return "", nil, fmt.Errorf("parse %s: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https":
		return raw, httpAuth(u), nil
	case "ssh":
		if a := sshAuth(sshUser(u)); a != nil {
			return raw, []client.Option{client.WithSSHAuth(a)}, nil
		}
	}
	return raw, nil, nil
}

func httpAuth(u *url.URL) []client.Option {
	user, pass, ok := parseBasicAuth(fetch.AuthFor(u.Hostname()))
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
	if u.User != nil && u.User.Username() != "" {
		return u.User.Username()
	}
	return "git"
}

var (
	sshMu    sync.Mutex
	sshCache = map[string]client.SSHAuth{}
)

// parallel clones share one agent connection and passphrase prompt
func sshAuth(user string) client.SSHAuth {
	sshMu.Lock()
	defer sshMu.Unlock()
	a, ok := sshCache[user]
	if !ok {
		a = loadSSHAuth(user)
		sshCache[user] = a
	}
	return a
}

func loadSSHAuth(user string) client.SSHAuth {
	if sshagent.Available() {
		if ag, conn, err := sshagent.New(); err == nil {
			if keys, err := ag.List(); err == nil && len(keys) > 0 {
				return &gitssh.PublicKeysCallback{User: user, Callback: ag.Signers}
			}
			if conn != nil {
				conn.Close()
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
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
			return &gitssh.PublicKeys{User: user, Signer: signer}
		}
		if _, isPass := errors.AsType[*gossh.PassphraseMissingError](err); isPass && encPath == "" {
			encPath, encData = path, data
		}
	}
	if encPath == "" || !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil
	}
	fmt.Fprintf(os.Stderr, "Enter passphrase for %s: ", encPath)
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return nil
	}
	signer, err := gossh.ParsePrivateKeyWithPassphrase(encData, pw)
	if err != nil {
		return nil
	}
	return &gitssh.PublicKeys{User: user, Signer: signer}
}
