package patch

import (
	"context"
	"os"
)

func Apply(ctx context.Context, patchFile, dir string) error {
	p, err := plan(ctx, patchFile, dir)
	if err != nil {
		return err
	}
	defer p.root.Close()
	return p.commit()
}

func Check(ctx context.Context, patchFile, dir string) error {
	p, err := plan(ctx, patchFile, dir)
	if err != nil {
		return err
	}
	return p.root.Close()
}

func plan(ctx context.Context, patchFile, dir string) (*planner, error) {
	data, err := os.ReadFile(patchFile)
	if err != nil {
		return nil, err
	}
	fps, err := parsePatch(data)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	p := &planner{root: root, files: map[string]*planned{}}
	for _, fp := range fps {
		err := ctx.Err()
		if err == nil {
			err = p.apply(fp)
		}
		if err != nil {
			root.Close()
			return nil, err
		}
	}
	return p, nil
}
