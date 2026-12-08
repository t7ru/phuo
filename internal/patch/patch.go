package patch

import (
	"context"
	"os"
	"path/filepath"
)

func Apply(ctx context.Context, patchFile, dir string, check bool) error {
	if !filepath.IsAbs(patchFile) {
		patchFile = filepath.Join(dir, patchFile)
	}
	data, err := os.ReadFile(patchFile)
	if err != nil {
		return err
	}
	p := &planner{dir: dir, files: map[string]plannedFile{}}
	if err := planPatch(ctx, p, data); err != nil {
		return err
	}
	if check {
		return nil
	}
	return p.commit()
}

func Check(ctx context.Context, patchFile, dir string) error {
	return Apply(ctx, patchFile, dir, true)
}
