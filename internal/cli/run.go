package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"

	"github.com/t7ru/phuo/internal/mw"
	"github.com/t7ru/phuo/internal/owner"
)

type RunCmd struct {
	Args []string `arg:"" optional:"" name:"arg" help:"Arguments passed to maintenance/run.php."`
}

func (c *RunCmd) Run(ctx context.Context, cli *CLI) error {
	p, rep, err := loadProject(ctx, cli)
	if err != nil {
		return err
	}
	name, err := owner.Name(p.Root)
	if err != nil {
		return err
	}
	if os.Geteuid() == 0 && name == "" {
		if promptOK(cli) {
			if !asker(cli, rep)("Run the maintenance script as root? Files it writes will be owned by root!") {
				return userErr("aborted!")
			}
		} else {
			rep.Warn("phuo is running maintenance as root!")
		}
	}
	bin, ok := p.Manifest.PHP.Value("php")
	if !ok {
		return userErr("php is disabled")
	}
	err = (mw.PHP{Bin: bin, Root: p.Root}).Exec(ctx, os.Stdin, os.Stdout, os.Stderr, append([]string{"maintenance/run.php"}, c.Args...)...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return &ExitError{Code: ee.ExitCode()}
	}
	return err
}
