package userinstall

import (
	"os"
	"path/filepath"
	"testing"
)

// openExe only hands out a copy that nobody but us can have written.
func TestOpenExeChecks(t *testing.T) {
	setup := func(t *testing.T) (root, p string) {
		root = filepath.Join(t.TempDir(), "app")
		p = filepath.Join(root, Exe)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("\x7fELF"), 0o755); err != nil {
			t.Fatal(err)
		}
		return root, p
	}
	root, p := setup(t)
	f, err := openExe(root, p)
	if err != nil {
		t.Fatalf("good copy refused: %v", err)
	}
	f.Close()

	for name, spoil := range map[string]func(root, p string){
		"symlink": func(root, p string) {
			real := filepath.Join(root, "real")
			os.Rename(p, real)
			os.Symlink(real, p)
		},
		"world-writable file": func(root, p string) { os.Chmod(p, 0o757) },
		"group-writable file": func(root, p string) { os.Chmod(p, 0o775) },
		"writable folder":     func(root, p string) { os.Chmod(filepath.Dir(p), 0o777) },
		"writable root":       func(root, p string) { os.Chmod(root, 0o775) },
		"symlinked folder": func(root, p string) {
			bin := filepath.Dir(p)
			os.Rename(bin, bin+".real")
			os.Symlink(bin+".real", bin)
		},
		"not a file": func(root, p string) { os.Remove(p); os.Mkdir(p, 0o755) },
	} {
		root, p := setup(t)
		spoil(root, p)
		if f, err := openExe(root, p); err == nil {
			f.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}
