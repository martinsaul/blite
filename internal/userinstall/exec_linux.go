package userinstall

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Handover runs the per-user copy in place of this process when this is
// the .deb's copy and the per-user one is a newer build. It returns only
// when there is none (or it can't start), and this copy carries on.
// BLITE_SYSTEM_COPY=1 skips it (to start the .deb's copy by hand).
func Handover(build int64) error {
	if os.Getenv("BLITE_SYSTEM_COPY") == "1" {
		return ErrNoCopy
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, _ = filepath.EvalSymlinks(exe); exe != SystemExe {
		return ErrNoCopy
	}
	root, err := Root()
	if err != nil {
		return err
	}
	if Build(root) <= build {
		return ErrNoCopy
	}
	p := filepath.Join(root, Exe)
	f, err := openExe(root, p)
	if err != nil {
		return err
	}
	defer f.Close()
	// Exec the file we checked, not whatever p names by now.
	fd := "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
	return syscall.Exec(fd, append([]string{p}, os.Args[1:]...), os.Environ())
}

// openExe opens the per-user copy p for exec, after checking that only we
// can have written it: a regular file, not a symlink, owned by us, and
// neither it nor any folder up to root writable by group or others.
func openExe(root, p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", p)
	}
	if err == nil {
		err = trusted(p, fi)
	}
	for d := filepath.Dir(p); err == nil; d = filepath.Dir(d) {
		if err = trustedDir(d); err != nil || d == root {
			break
		}
		if d == filepath.Dir(d) {
			err = fmt.Errorf("%s is not inside %s", p, root)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// trustedDir checks that d is a real folder only we can write to.
func trustedDir(d string) error {
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", d)
	}
	return trusted(d, fi)
}

// trusted checks that p is ours and not writable by group or others.
func trusted(p string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not owned by us", p)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by others", p)
	}
	return nil
}
