package ociimage

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// File is the expected state of one path, after links are followed.
type File struct {
	Path     string
	Mode     int64
	UID, GID int
	// Same, when set, is the exact content.
	Same []byte
	// Static requires a static linux/amd64 executable.
	Static bool
}

// Spec is what an image must be.
type Spec struct {
	User       string
	Entrypoint []string
	// Env is the whole environment, in any order.
	Env        []string
	WorkingDir string
	Files      []File
	// Directories must be traversable by a non-owner.
	Directories []string
	// Links are paths that must be this symbolic link. Flattening cannot show
	// a directory that replaced a link, so the merged-/usr links are named.
	Links map[string]string
	// Absent must not resolve.
	Absent []string
	// LibraryDirs is where a kept ELF file's needed libraries must exist. This
	// is an inventory of a hand-listed package set, not a load test: symbol
	// versions and loader semantics are runtime evidence.
	LibraryDirs []string
	// FirstOwnLayer is the index of the first layer held to Owners and
	// Forbidden.
	FirstOwnLayer int
	Owners        []int
	// Forbidden are substrings no own-layer path or link may contain.
	Forbidden []string
}

// Problems checks the image against the spec, one line per fault.
func Problems(m *Image, spec Spec) ([]string, error) {
	out := configProblems(m, spec)
	for _, want := range spec.Files {
		out = append(out, fileProblems(m, want)...)
	}
	for _, name := range spec.Directories {
		out = append(out, directoryProblems(m, name)...)
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Links)) {
		entry := m.Files[name]
		if entry == nil || entry.Header.Typeflag != tar.TypeSymlink || entry.Header.Linkname != spec.Links[name] {
			out = append(out, name+": is not the link to "+spec.Links[name])
		}
	}
	for _, name := range spec.Absent {
		if _, _, err := m.Resolve(name); err == nil {
			out = append(out, name+": must be absent")
		}
	}
	out = append(out, m.missingLibraries(spec.LibraryDirs)...)
	own, err := ownLayerProblems(m, spec)
	if err != nil {
		return nil, err
	}
	return append(out, own...), nil
}

func configProblems(m *Image, spec Spec) []string {
	var out []string
	if m.Config.Architecture != "amd64" || m.Config.OS != "linux" {
		out = append(out, fmt.Sprintf("platform %s/%s", m.Config.OS, m.Config.Architecture))
	}
	config := m.Config.Config
	if config.User != spec.User {
		out = append(out, "user "+config.User)
	}
	if !slices.Equal(config.Entrypoint, spec.Entrypoint) {
		out = append(out, fmt.Sprintf("entrypoint %q", config.Entrypoint))
	}
	if len(config.Cmd) != 0 {
		out = append(out, fmt.Sprintf("cmd %q", config.Cmd))
	}
	if config.WorkingDir != spec.WorkingDir {
		out = append(out, "working directory "+config.WorkingDir)
	}
	if !slices.Equal(slices.Sorted(slices.Values(config.Env)), slices.Sorted(slices.Values(spec.Env))) {
		out = append(out, fmt.Sprintf("environment %q", config.Env))
	}
	return out
}

func fileProblems(m *Image, want File) []string {
	resolved, entry, err := m.Resolve(want.Path)
	if err != nil {
		return []string{err.Error()}
	}
	if entry.Header.Typeflag != tar.TypeReg {
		return []string{want.Path + ": not a regular file"}
	}
	var out []string
	if mode := entry.Header.Mode & 0o7777; mode != want.Mode {
		out = append(out, fmt.Sprintf("%s: mode %04o, want %04o", want.Path, mode, want.Mode))
	}
	if entry.Header.Uid != want.UID || entry.Header.Gid != want.GID {
		out = append(out, fmt.Sprintf("%s: owner %d:%d", want.Path, entry.Header.Uid, entry.Header.Gid))
	}
	if want.Same != nil && !bytes.Equal(entry.Content, want.Same) {
		out = append(out, want.Path+": content differs from its source")
	}
	if want.Static {
		if err := deploy.CheckStaticExecutable(bytes.NewReader(entry.Content)); err != nil {
			out = append(out, fmt.Sprintf("%s (%s): %v", want.Path, resolved, err))
		}
	}
	return out
}

func directoryProblems(m *Image, name string) []string {
	_, entry, err := m.Resolve(name)
	switch {
	case err != nil:
		return []string{err.Error()}
	case entry.Header.Typeflag != tar.TypeDir:
		return []string{name + ": not a directory"}
	case entry.Header.Mode&0o001 == 0:
		return []string{name + ": not traversable by other users"}
	}
	return nil
}

// missingLibraries lists needed libraries of every kept ELF file that exist
// under no library directory.
func (m *Image) missingLibraries(dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(m.Files)) {
		content := m.Files[name].Content
		if !bytes.HasPrefix(content, []byte(elf.ELFMAG)) {
			continue
		}
		file, err := elf.NewFile(bytes.NewReader(content))
		if err != nil {
			out = append(out, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		needed, err := file.ImportedLibraries()
		if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
			out = append(out, fmt.Sprintf("%s: %v", name, err))
		}
		for _, library := range needed {
			if !m.existsIn(dirs, library) {
				out = append(out, fmt.Sprintf("%s: needs %s, not in the image", name, library))
			}
		}
	}
	return out
}

func (m *Image) existsIn(dirs []string, library string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool {
		_, _, err := m.Resolve(path.Join(dir, library))
		return err == nil
	})
}

func ownLayerProblems(m *Image, spec Spec) ([]string, error) {
	layers, err := m.Image.Layers()
	if err != nil {
		return nil, err
	}
	if spec.FirstOwnLayer > len(layers) {
		return nil, fmt.Errorf("first own layer %d of %d", spec.FirstOwnLayer, len(layers))
	}
	var out []string
	for _, layer := range layers[spec.FirstOwnLayer:] {
		got, err := layerProblems(layer, spec)
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

func layerProblems(layer v1.Layer, spec Spec) ([]string, error) {
	stream, err := layer.Uncompressed()
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var out []string
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(spec.Owners, header.Uid) || !slices.Contains(spec.Owners, header.Gid) {
			out = append(out, fmt.Sprintf("%s: unexpected owner %d:%d", header.Name, header.Uid, header.Gid))
		}
		for _, host := range spec.Forbidden {
			if strings.Contains(rooted(header.Name), host) || strings.Contains(header.Linkname, host) {
				out = append(out, header.Name+": carries the host path "+host)
			}
		}
	}
}
