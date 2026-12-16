package plugin

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

// dirFS is the one read view of a plugin directory that is not embedded: a
// fetched plugin source, an installed plugin, a source being inspected or
// installed. Every name resolves through an os.Root of the directory, so a
// symbolic link that stays inside the plugin still reads, while one that
// leads out of it — an absolute target, or a relative one climbing past the
// root — fails with "path escapes from parent". The plugin's author does not
// own the host, and a contributed file is shipped into run payloads and API
// responses: what it names must be a file of the plugin.
//
// A name with a .git component is refused too: git metadata is the clone's,
// not the plugin's (a clone's config and reflog name this host), and a
// manifest can list such a path without any link.
//
// A Root is opened per call rather than held: a Plugin has no Close, and a
// descriptor kept per loaded plugin would leak one per registry load.
type dirFS string

var errGitMetadata = errors.New("git metadata is not part of the plugin")

// isGitMetadata reports whether one path element names git metadata. Every
// walker of a plugin tree skips such an element, and dirFS refuses it.
func isGitMetadata(elem string) bool {
	return strings.EqualFold(elem, ".git")
}

// checkName refuses a name that reaches into git metadata.
func checkName(op, name string) error {
	for _, part := range strings.Split(name, "/") {
		if isGitMetadata(part) {
			return &fs.PathError{Op: op, Path: name, Err: errGitMetadata}
		}
	}
	return nil
}

var (
	_ fs.ReadFileFS = dirFS("")
	_ fs.ReadDirFS  = dirFS("")
	_ fs.StatFS     = dirFS("")
)

func (d dirFS) root() (fs.FS, func(), error) {
	r, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, nil, err
	}
	return r.FS(), func() { _ = r.Close() }, nil
}

// Open returns a file that stays readable after the Root closes: the file
// holds its own descriptor.
func (d dirFS) Open(name string) (fs.File, error) {
	if err := checkName("open", name); err != nil {
		return nil, err
	}
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fsys.Open(name)
}

func (d dirFS) ReadFile(name string) ([]byte, error) {
	if err := checkName("readfile", name); err != nil {
		return nil, err
	}
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.ReadFile(fsys, name)
}

func (d dirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := checkName("readdir", name); err != nil {
		return nil, err
	}
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.ReadDir(fsys, name)
}

func (d dirFS) Stat(name string) (fs.FileInfo, error) {
	if err := checkName("stat", name); err != nil {
		return nil, err
	}
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.Stat(fsys, name)
}
