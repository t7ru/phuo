package composer

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	json "encoding/json/v2"
	"golang.org/x/sync/errgroup"
)

type ShadowCopy struct {
	Where   string
	Version string
}

type Shadow struct {
	Name   string
	Copies []ShadowCopy
}

func (s Shadow) String() string {
	parts := make([]string, len(s.Copies))
	for i, c := range s.Copies {
		parts[i] = c.Where + "=" + c.Version
	}
	return s.Name + ": " + strings.Join(parts, " ")
}

func (s Shadow) Note() string {
	for _, c := range s.Copies {
		if c.Where == "vendor" {
			return "update realigns this to core"
		}
	}
	return "load order decides which copy wins"
}

func coreVersions(root string) (map[string]string, error) {
	return readInstalled(filepath.Join(root, "vendor", "composer", "installed.json"))
}

func CorePins(root string) ([]string, error) {
	core, err := coreVersions(root)
	if err != nil {
		return nil, err
	}
	pins := make([]string, 0, len(core))
	for _, name := range slices.Sorted(maps.Keys(core)) {
		pins = append(pins, name+":"+compatConstraint(core[name]))
	}
	return pins, nil
}

func pinArgs(core map[string]string, dir string) ([]string, error) {
	have, err := readInstalled(filepath.Join(dir, "vendor", "composer", "installed.json"))
	if err != nil {
		return nil, err
	}
	var pins []string
	for _, name := range slices.Sorted(maps.Keys(have)) {
		ver, ok := core[name]
		if !ok || compatVersion(ver) == compatVersion(have[name]) {
			continue
		}
		pins = append(pins, name+":"+ver)
	}
	return pins, nil
}

func PinArgs(root, dir string) ([]string, error) {
	core, err := coreVersions(root)
	if err != nil {
		return nil, err
	}
	return pinArgs(core, dir)
}

func DetectShadows(root string, dirs map[string]string) ([]Shadow, error) {
	type source struct {
		where, path string
	}
	sources := make([]source, 0, len(dirs)+1)
	sources = append(sources, source{"vendor", filepath.Join(root, "vendor", "composer", "installed.json")})
	for _, key := range slices.Sorted(maps.Keys(dirs)) {
		sources = append(sources, source{key, filepath.Join(dirs[key], "vendor", "composer", "installed.json")})
	}
	pkgs := make([]map[string]string, len(sources))
	g := new(errgroup.Group)
	for i, s := range sources {
		g.Go(func() error {
			p, err := readInstalled(s.path)
			pkgs[i] = p
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	byName := map[string][]ShadowCopy{}
	for i, s := range sources {
		for name, version := range pkgs[i] {
			byName[name] = append(byName[name], ShadowCopy{Where: s.where, Version: version})
		}
	}
	var out []Shadow
	for name, copies := range byName {
		if len(copies) > 1 && differ(copies) {
			out = append(out, Shadow{Name: name, Copies: copies})
		}
	}
	slices.SortFunc(out, func(a, b Shadow) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func differ(copies []ShadowCopy) bool {
	compat := compatVersion(copies[0].Version)
	return slices.ContainsFunc(copies[1:], func(c ShadowCopy) bool { return compatVersion(c.Version) != compat })
}

func compatConstraint(v string) string {
	v = strings.TrimPrefix(v, "v")
	major, rest, ok := strings.Cut(v, ".")
	if !ok {
		return v
	}
	if _, err := strconv.Atoi(major); err != nil {
		return v
	}
	if major != "0" {
		return major + ".*"
	}
	minor, _, _ := strings.Cut(rest, ".")
	if _, err := strconv.Atoi(minor); err != nil {
		return v
	}
	return "0." + minor + ".*"
}

func compatVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	major, rest, ok := strings.Cut(v, ".")
	if major != "0" || !ok {
		return major
	}
	minor, _, _ := strings.Cut(rest, ".")
	return "0." + minor
}

func readInstalled(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Packages []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make(map[string]string, len(doc.Packages))
	for _, pkg := range doc.Packages {
		out[pkg.Name] = pkg.Version
	}
	return out, nil
}
