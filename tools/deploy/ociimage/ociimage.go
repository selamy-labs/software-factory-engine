// Package ociimage holds the repository's image policy. Reading the OCI layout
// is go-containerregistry's job: layout opens it, validate.Image checks every
// digest and mutate.Extract applies the layers, whiteouts included.
//
// Limits. This is static evidence about bytes, never proof that a program loads
// or runs, and it is not image smoke (P08) or B10. The flattened view keeps
// hard links as names, so a link resolves to its target's final content rather
// than the inode the layer bound; it is not a general model of a merged
// filesystem.
package ociimage

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/google/go-containerregistry/pkg/v1/validate"
)

const maxLinks = 40

// Entry is one path of the flattened image.
type Entry struct {
	Header  *tar.Header
	Content []byte
}

// Image is a validated layout and its flattened filesystem.
type Image struct {
	Image v1.Image
	// Config is the image's configuration.
	Config *v1.ConfigFile
	// Files maps a rooted path to its entry.
	Files map[string]*Entry
}

// Load copies the single-manifest layout at dir under scratch, validates it and
// flattens it. layout refuses symbolic-link blobs, and Bazel presents a pulled
// base's blobs and a runfiles tree as links, hence the copy. keep selects the
// regular files whose bytes stay in memory.
func Load(dir, scratch string, keep func(string) bool) (*Image, error) {
	local := filepath.Join(scratch, "layout")
	if err := copyLayout(dir, local); err != nil {
		return nil, err
	}
	index, err := layout.ImageIndexFromPath(local)
	if err != nil {
		return nil, err
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	if len(manifest.Manifests) != 1 {
		return nil, fmt.Errorf("want one manifest, got %d", len(manifest.Manifests))
	}
	descriptor := manifest.Manifests[0]
	if descriptor.MediaType != types.OCIManifestSchema1 {
		return nil, fmt.Errorf("manifest type %q", descriptor.MediaType)
	}
	image, err := index.Image(descriptor.Digest)
	if err != nil {
		return nil, err
	}
	if err := validate.Image(image); err != nil {
		return nil, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, err
	}
	stream := mutate.Extract(image)
	defer stream.Close()
	files, err := readFiles(tar.NewReader(stream), keep)
	if err != nil {
		return nil, err
	}
	return &Image{Image: image, Config: config, Files: files}, nil
}

func copyLayout(from, to string) error {
	blobs := filepath.Join("blobs", "sha256")
	if err := os.MkdirAll(filepath.Join(to, blobs), 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(from, blobs))
	if err != nil {
		return err
	}
	names := []string{"index.json", "oci-layout"}
	for _, entry := range entries {
		names = append(names, filepath.Join(blobs, entry.Name()))
	}
	for _, name := range names {
		if err := copyFile(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(target, source); err != nil {
		target.Close()
		return err
	}
	return target.Close()
}

func readFiles(reader *tar.Reader, keep func(string) bool) (map[string]*Entry, error) {
	files := map[string]*Entry{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		name := rooted(header.Name)
		entry := &Entry{Header: header}
		if header.Typeflag == tar.TypeReg && keep(name) {
			if entry.Content, err = io.ReadAll(reader); err != nil {
				return nil, err
			}
		}
		files[name] = entry
	}
}

func rooted(name string) string {
	return path.Clean("/" + name)
}

// Resolve follows links through every path component. A directory no layer
// named, but with entries under it, resolves with the runtime's default 0755.
func (m *Image) Resolve(name string) (string, *Entry, error) {
	return m.resolve(rooted(name), 0)
}

func (m *Image) resolve(name string, depth int) (string, *Entry, error) {
	if depth > maxLinks {
		return "", nil, fmt.Errorf("%s: too many links", name)
	}
	current := "/"
	parts := strings.Split(strings.Trim(name, "/"), "/")
	for i, part := range parts {
		next := path.Join(current, part)
		entry := m.Files[next]
		if entry == nil && !m.impliedDirectory(next) {
			return "", nil, fmt.Errorf("%s: no such path", next)
		}
		if entry != nil && (entry.Header.Typeflag == tar.TypeSymlink || entry.Header.Typeflag == tar.TypeLink) {
			target := entry.Header.Linkname
			switch {
			case entry.Header.Typeflag == tar.TypeLink:
				target = rooted(target)
			case !path.IsAbs(target):
				target = path.Join(current, target)
			}
			return m.resolve(path.Join(target, strings.Join(parts[i+1:], "/")), depth+1)
		}
		current = next
	}
	if entry := m.Files[current]; entry != nil {
		return current, entry, nil
	}
	return current, &Entry{Header: &tar.Header{Typeflag: tar.TypeDir, Mode: 0o755}}, nil
}

func (m *Image) impliedDirectory(name string) bool {
	if name == "/" {
		return true
	}
	for existing := range m.Files {
		if strings.HasPrefix(existing, name+"/") {
			return true
		}
	}
	return false
}

// Read returns the bytes of a kept file, following links.
func (m *Image) Read(name string) ([]byte, error) {
	resolved, entry, err := m.Resolve(name)
	if err != nil {
		return nil, err
	}
	if entry.Content == nil {
		return nil, fmt.Errorf("%s: content not kept", resolved)
	}
	return entry.Content, nil
}

// BaseIs reports whether the image's layers start with those of base.
func (m *Image) BaseIs(base *Image) bool {
	own, parent := m.Config.RootFS.DiffIDs, base.Config.RootFS.DiffIDs
	if len(own) < len(parent) {
		return false
	}
	for i, id := range parent {
		if own[i] != id {
			return false
		}
	}
	return true
}
