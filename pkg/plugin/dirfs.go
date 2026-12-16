package plugin

import (
	"io/fs"
	"os"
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
// A Root is opened per call rather than held: a Plugin has no Close, and a
// descriptor kept per loaded plugin would leak one per registry load.
type dirFS string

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
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fsys.Open(name)
}

func (d dirFS) ReadFile(name string) ([]byte, error) {
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.ReadFile(fsys, name)
}

func (d dirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.ReadDir(fsys, name)
}

func (d dirFS) Stat(name string) (fs.FileInfo, error) {
	fsys, done, err := d.root()
	if err != nil {
		return nil, err
	}
	defer done()
	return fs.Stat(fsys, name)
}
