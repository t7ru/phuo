//go:build !windows

package owner

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

type identity struct {
	name, home string
	cred       *syscall.Credential
}

func lookup(dir string) (*identity, error) {
	if os.Geteuid() != 0 {
		return nil, nil
	}
	fi, err := os.Stat(filepath.Join(dir, "composer.json"))
	if err != nil {
		return nil, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid == 0 {
		return nil, nil
	}
	uid := strconv.FormatUint(uint64(st.Uid), 10)
	u, err := user.LookupId(uid)
	if _, ok := errors.AsType[user.UnknownUserIdError](err); ok {
		// bind mounts in containers often have owners without a passwd entry
		return &identity{"uid " + uid, "/", &syscall.Credential{Uid: st.Uid, Gid: st.Gid}}, nil
	}
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	groups := make([]uint32, len(ids))
	for i, id := range ids {
		g, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return nil, err
		}
		groups[i] = uint32(g)
	}
	return &identity{u.Username, u.HomeDir, &syscall.Credential{Uid: st.Uid, Gid: uint32(gid), Groups: groups}}, nil
}

func Name(dir string) (string, error) {
	o, err := lookup(dir)
	if o == nil {
		return "", err
	}
	return o.name, nil
}

func Drop(cmd *exec.Cmd, dir string) error {
	o, err := lookup(dir)
	if o == nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: o.cred}
	cmd.Env = append(cmd.Environ(), "HOME="+o.home, "USER="+o.name, "LOGNAME="+o.name)
	return nil
}

func Keep(f *os.File, path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		fi, err = os.Stat(filepath.Dir(path))
	}
	if err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return f.Chown(int(st.Uid), int(st.Gid))
}

func Strays(dir string) (spec string, counts map[string]int, err error) {
	fi, err := os.Stat(filepath.Join(dir, "composer.json"))
	if err != nil {
		return "", nil, err
	}
	want := fi.Sys().(*syscall.Stat_t).Uid
	if want == 0 {
		return "", nil, nil
	}
	uid := strconv.FormatUint(uint64(want), 10)
	u, err := user.LookupId(uid)
	if _, ok := errors.AsType[user.UnknownUserIdError](err); ok {
		// chown rejects "uid:" without a passwd entry to take the group from
		spec = uid
	} else if err != nil {
		return "", nil, err
	} else {
		spec = u.Username + ":"
	}
	counts = map[string]int{}
	for _, name := range []string{"composer.lock", "vendor"} {
		root := filepath.Join(dir, name)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root && errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if fi.Sys().(*syscall.Stat_t).Uid != want {
				counts[name]++
			}
			return nil
		})
		if err != nil {
			return "", nil, err
		}
	}
	return spec, counts, nil
}
