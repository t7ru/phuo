package owner

import (
	"os"
	"os/exec"
)

func Name(string) (string, error) { return "", nil }

func Drop(*exec.Cmd, string) error { return nil }

func Keep(*os.File, string) error { return nil }

func Strays(string) (string, map[string]int, error) { return "", nil, nil }
