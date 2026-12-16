package cli

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/t7ru/phuo/internal/ui"
)

var theme = sync.OnceValue(func() *huh.Styles {
	isDark := lipgloss.HasDarkBackground(os.Stdin, os.Stderr)
	t := huh.ThemeCharm(isDark)
	ld := lipgloss.LightDark(isDark)
	fg := ld(lipgloss.Color("235"), lipgloss.Color("252"))
	blurBg := ld(lipgloss.Color("252"), lipgloss.Color("237"))
	c := lipgloss.Color(ui.Accent)
	for _, f := range []*huh.FieldStyles{&t.Focused, &t.Blurred} {
		f.Option = f.Option.Foreground(fg)
		f.UnselectedOption = f.UnselectedOption.Foreground(fg)
		f.BlurredButton = f.BlurredButton.Foreground(fg).Background(blurBg)
		f.Title = f.Title.Foreground(c)
		f.SelectSelector = f.SelectSelector.Foreground(c)
		f.NextIndicator = f.NextIndicator.Foreground(c)
		f.PrevIndicator = f.PrevIndicator.Foreground(c)
		f.MultiSelectSelector = f.MultiSelectSelector.Foreground(c)
		f.TextInput.Prompt = f.TextInput.Prompt.Foreground(c)
		f.FocusedButton = f.FocusedButton.Foreground(lipgloss.Color("235")).Background(c)
		f.Next = f.FocusedButton
	}
	return t
})

// matching huh.Run
func form(fields ...huh.Field) error {
	t := theme()
	f := huh.NewForm(huh.NewGroup(fields...)).WithTheme(huh.ThemeFunc(func(bool) *huh.Styles { return t }))
	if len(fields) == 1 {
		f = f.WithShowHelp(false)
	}
	return f.Run()
}

func promptOK(cli *CLI) bool {
	return !cli.JSON && !cli.Silent && !cli.Yes && term.IsTerminal(int(os.Stdin.Fd()))
}

func requireTTY(cli *CLI, what string) error {
	if cli.Yes {
		return userErr(fmt.Sprintf("%s needs input; -y is unattended, drop it to pick or pass the values on the command line", what))
	}
	if !promptOK(cli) {
		return userErr(fmt.Sprintf("%s needs a terminal (stdin is not a terminal); pass the values on the command line", what))
	}
	return nil
}

// huh's Ctrl-C becomes the CLI's interrupt exit
func abort(err error) error {
	if errors.Is(err, huh.ErrUserAborted) {
		return &ExitError{Code: 130, Msg: "aborted"}
	}
	return err
}

func asker(cli *CLI, rep *ui.Reporter) func(string) bool {
	return confirmer(cli, rep, true)
}

func skipAsker(cli *CLI, rep *ui.Reporter) func(string) bool {
	return confirmer(cli, rep, false)
}

func confirmer(cli *CLI, rep *ui.Reporter, yesMeansYes bool) func(string) bool {
	return func(title string) bool {
		if cli.Yes {
			return yesMeansYes
		}
		if !promptOK(cli) {
			return false
		}
		var ok bool
		err := rep.Prompt(func() error { return form(huh.NewConfirm().Title(title).Value(&ok)) })
		return err == nil && ok
	}
}
