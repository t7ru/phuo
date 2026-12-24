package composer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/t7ru/phuo/internal/manifest"
	"github.com/t7ru/phuo/internal/owner"
)

type Mode string

const (
	ModeNone     Mode = "none"
	ModeVendored Mode = "vendored"
	ModeMerged   Mode = "merged"
)

type composerJSON struct {
	Require map[string]string `json:"require"`
}

func Detect(dir string, m manifest.Manifest) (Mode, error) {
	b, err := os.ReadFile(filepath.Join(dir, "composer.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ModeNone, nil
		}
		return "", err
	}
	var cj composerJSON
	if err := json.Unmarshal(b, &cj); err != nil {
		return "", err
	}
	if onlyPlatformRequires(cj.Require) {
		return ModeNone, nil
	}
	if m.LoadComposerAutoloader {
		return ModeVendored, nil
	}
	return ModeMerged, nil
}

func onlyPlatformRequires(req map[string]string) bool {
	for k := range req {
		switch {
		case k == "php", k == "composer/installers", k == "composer-plugin-api":
		case strings.HasPrefix(k, "ext-"):
		default:
			return false
		}
	}
	return true
}

func NeedsInstall(dir string, mode Mode) bool {
	if mode != ModeVendored {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "vendor", "autoload.php"))
	return err != nil
}

type Plan struct {
	Include, Exclude []string
	InstallIn        []string
}

func RootStale(root string) bool {
	local, err := os.Stat(filepath.Join(root, "composer.local.json"))
	if err != nil {
		return false
	}
	inst, err := os.Stat(filepath.Join(root, "vendor", "composer", "installed.json"))
	return err != nil || !inst.ModTime().After(local.ModTime())
}

func Apply(ctx context.Context, root, bin string, p Plan, out io.Writer) (bool, error) {
	if bin == "" {
		bin = "composer"
	}
	needUpdate := false
	if len(p.Include) > 0 || len(p.Exclude) > 0 {
		path := filepath.Join(root, "composer.local.json")
		doc, err := readLocal(path)
		if err != nil {
			return false, err
		}
		include, err := getInclude(doc)
		if err != nil {
			return false, err
		}
		orig := slices.Clone(include)
		include = applyIncludes(include, p.Include, p.Exclude)
		changed := !slices.Equal(orig, include)
		needUpdate = changed || globTouched(orig, p.Include, p.Exclude) || RootStale(root)
		if changed {
			setInclude(doc, include)
			if err := writeJSON(path, doc); err != nil {
				return false, err
			}
		}
	}
	if !needUpdate {
		// mtimes cannot see a core upgrade swapping composer.json under an old lock
		needUpdate = lockStale(ctx, bin, root)
	}
	return runPlan(ctx, root, bin, p, out, needUpdate)
}

func lockStale(ctx context.Context, bin, root string) bool {
	if _, err := exec.LookPath(bin); err != nil {
		return false
	}
	return runComposer(ctx, bin, root, []string{"validate", "--no-check-all", "--no-check-publish"}, io.Discard) != nil
}

func updateArgs(pins []string) []string {
	args := []string{"update", "--no-interaction", "--no-dev", "--minimal-changes"}
	for _, pin := range pins {
		args = append(args, "--with", pin)
	}
	return args
}

func runPlan(ctx context.Context, root, bin string, p Plan, out io.Writer, needUpdate bool) (bool, error) {
	if !needUpdate && len(p.InstallIn) == 0 {
		return false, nil
	}

	if _, err := exec.LookPath(bin); err != nil {
		var cmds []string
		if needUpdate {
			cmds = append(cmds, bin+" update --no-dev")
		}
		if len(p.InstallIn) > 0 {
			pins, _ := CorePins(root)
			args := updateArgs(pins)
			for _, d := range p.InstallIn {
				dir := d
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(root, dir)
				}
				cmds = append(cmds, "cd \""+dir+"\" && \""+bin+"\" "+strings.Join(args, " "))
			}
		}
		return false, fmt.Errorf("%s not found; run: %s", bin, strings.Join(cmds, "; "))
	}

	if needUpdate {
		if err := runComposer(ctx, bin, root, []string{"update", "--no-dev"}, out); err != nil {
			return false, err
		}
	}
	if len(p.InstallIn) > 0 {
		pins, err := CorePins(root)
		if err != nil {
			return false, err
		}
		if len(pins) == 0 {
			return false, fmt.Errorf("composer: no core packages in %s; run composer install at the wiki root first", filepath.Join(root, "vendor", "composer", "installed.json"))
		}
		args := updateArgs(pins)
		for _, d := range p.InstallIn {
			dir := d
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(root, dir)
			}
			if err := runComposer(ctx, bin, dir, args, out); err != nil {
				rel, rerr := filepath.Rel(root, dir)
				if rerr != nil {
					rel = dir
				}
				return false, fmt.Errorf("%s: composer update failed: %w; undo this run with: phuo revert", filepath.ToSlash(rel), err)
			}
		}
	}
	return needUpdate || len(p.InstallIn) > 0, nil
}

type AlignJob struct {
	Dir  string
	Pins []string
}

func PlanAlign(root string, dirs []string) ([]AlignJob, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	core, err := coreVersions(root)
	if err != nil {
		return nil, err
	}
	var jobs []AlignJob
	for _, dir := range dirs {
		pins, err := pinArgs(core, dir)
		if err != nil {
			return nil, err
		}
		if len(pins) > 0 {
			jobs = append(jobs, AlignJob{dir, pins})
		}
	}
	return jobs, nil
}

func Align(ctx context.Context, bin, root string, dirs []string, out io.Writer) ([]string, error) {
	if bin == "" {
		bin = "composer"
	}
	jobs, err := PlanAlign(root, dirs)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	if _, err := exec.LookPath(bin); err != nil {
		cmds := make([]string, len(jobs))
		for i, j := range jobs {
			cmds[i] = "cd \"" + j.Dir + "\" && \"" + bin + "\" " + strings.Join(updateArgs(j.Pins), " ")
		}
		return nil, fmt.Errorf("%s not found; run: %s", bin, strings.Join(cmds, "; "))
	}
	var errs []error
	var done []string
	for _, j := range jobs {
		rel, rerr := filepath.Rel(root, j.Dir)
		if rerr != nil {
			rel = j.Dir
		}
		rel = filepath.ToSlash(rel)
		var buf bytes.Buffer
		w := io.Writer(&buf)
		if out != nil {
			w = io.MultiWriter(out, &buf)
		}
		err := runComposer(ctx, bin, j.Dir, updateArgs(j.Pins), w)
		if err != nil {
			msg := strings.TrimSpace(buf.String())
			if msg == "" {
				msg = err.Error()
			}
			// named revert rejects packages added by this run
			errs = append(errs, fmt.Errorf("%s: composer cannot match core (%s); %s left unaligned, please undo this run with: phuo revert\n%s",
				rel, strings.Join(j.Pins, "; "), rel, msg))
			continue
		}
		done = append(done, rel+" ("+strings.Join(j.Pins, "; ")+")")
	}
	return done, errors.Join(errs...)
}

func globTouched(include, adds, removes []string) bool {
	for _, p := range adds {
		if coveredByGlob(p, include) {
			return true
		}
	}
	for _, p := range removes {
		if coveredByGlob(p, include) {
			return true
		}
	}
	return false
}

func applyIncludes(include, adds, removes []string) []string {
	out := slices.Clone(include)
	for _, r := range removes {
		out = slices.DeleteFunc(out, func(s string) bool { return s == r })
	}
	for _, a := range adds {
		if coveredByGlob(a, out) || slices.Contains(out, a) {
			continue
		}
		out = append(out, a)
	}
	return out
}

func coveredByGlob(path string, include []string) bool {
	for _, g := range include {
		switch g {
		case "extensions/*/composer.json":
			if matchStar(path, "extensions") {
				return true
			}
		case "skins/*/composer.json":
			if matchStar(path, "skins") {
				return true
			}
		}
	}
	return false
}

func matchStar(path, tree string) bool {
	rest, ok := strings.CutPrefix(path, tree+"/")
	if !ok {
		return false
	}
	name, rest, ok := strings.Cut(rest, "/")
	return ok && rest == "composer.json" && name != "" && !strings.Contains(name, "/")
}

func readLocal(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, nil
}

func getInclude(doc map[string]any) ([]string, error) {
	extra, _ := doc["extra"].(map[string]any)
	if extra == nil {
		return nil, nil
	}
	mp, _ := extra["merge-plugin"].(map[string]any)
	if mp == nil {
		return nil, nil
	}
	return asStrings(mp["include"])
}

func setInclude(doc map[string]any, include []string) {
	extra, _ := doc["extra"].(map[string]any)
	if extra == nil {
		extra = map[string]any{}
		doc["extra"] = extra
	}
	mp, _ := extra["merge-plugin"].(map[string]any)
	if mp == nil {
		mp = map[string]any{}
		extra["merge-plugin"] = mp
	}
	arr := make([]any, len(include))
	for i, s := range include {
		arr[i] = s
	}
	mp["include"] = arr
}

func asStrings(v any) ([]string, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("composer.local.json: include entry is not a string")
			}
			out = append(out, s)
		}
		return out, nil
	case []string:
		return slices.Clone(x), nil
	default:
		return nil, fmt.Errorf("composer.local.json: include is not an array")
	}
}

func writeJSON(path string, v any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".phuo-composer-*")
	if err != nil {
		return err
	}
	err = json.MarshalWrite(f, v, json.Deterministic(true), jsontext.Multiline(true), jsontext.WithIndent("\t"))
	if err = errors.Join(err, owner.Keep(f, path), f.Chmod(0o644), f.Close()); err != nil {
		os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), path)
}

func runComposer(ctx context.Context, bin, dir string, args []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	// getenv returns the first duplicate
	// thus, appending COMPOSER= would not win
	env := make([]string, 0, len(os.Environ())+2)
	allowSuperuser := false
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "COMPOSER_ALLOW_SUPERUSER=") {
			allowSuperuser = true
		}
		if !strings.HasPrefix(e, "COMPOSER=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "COMPOSER=composer.json")
	if err := owner.Drop(cmd, dir); err != nil {
		return err
	}
	if os.Geteuid() == 0 && !allowSuperuser {
		cmd.Env = append(cmd.Env, "COMPOSER_ALLOW_SUPERUSER=1")
	}
	if out != nil {
		cmd.Stdout = out
		cmd.Stderr = out
	}
	return cmd.Run()
}
