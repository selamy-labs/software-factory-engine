package github

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Object builders for the fake's users: a test writes a commit into a
// memory store the same way a worker's `git commit` does, and packs the
// objects a worker's `git pack-objects` would (contracts/job.md, step 6).

// File is one entry of a tree to build.
type File struct {
	// Content is the blob; for a symlink, the target; for a gitlink, unused.
	Content string
	// Mode is the entry's mode; zero means filemode.Regular.
	Mode filemode.FileMode
	// Gitlink, when set, is the submodule commit the entry points at.
	Gitlink plumbing.Hash
}

// Identity is the author and committer of built commits.
var Identity = object.Signature{Name: "Software Factory", Email: "factory@example.invalid", When: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)}

// WriteBlob stores data as a blob and returns its hash.
func WriteBlob(s storer.EncodedObjectStorer, data []byte) (plumbing.Hash, error) {
	o := s.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, err := o.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(data); err != nil {
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(o)
}

// WriteTree stores the tree for files (paths are `/`-separated, relative
// to the root) and returns the root tree's hash.
func WriteTree(s storer.EncodedObjectStorer, files map[string]File) (plumbing.Hash, error) {
	return writeDir(s, files, "")
}

func writeDir(s storer.EncodedObjectStorer, files map[string]File, prefix string) (plumbing.Hash, error) {
	entries := map[string]object.TreeEntry{}
	subdirs := map[string]bool{}
	for path := range files {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		if name, _, isDir := strings.Cut(rest, "/"); isDir {
			subdirs[name] = true
		}
	}
	for name := range subdirs {
		hash, err := writeDir(s, files, prefix+name+"/")
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries[name] = object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: hash}
	}
	for path, f := range files {
		if !strings.HasPrefix(path, prefix) || strings.Contains(strings.TrimPrefix(path, prefix), "/") {
			continue
		}
		entry, err := writeEntry(s, strings.TrimPrefix(path, prefix), f)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries[entry.Name] = entry
	}
	tree := &object.Tree{}
	for _, e := range entries {
		tree.Entries = append(tree.Entries, e)
	}
	sort.Slice(tree.Entries, func(i, j int) bool { return treeKey(tree.Entries[i]) < treeKey(tree.Entries[j]) })
	o := s.NewEncodedObject()
	if err := tree.Encode(o); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(o)
}

// treeKey orders entries as git does: a directory sorts as `name/`.
func treeKey(e object.TreeEntry) string {
	if e.Mode == filemode.Dir {
		return e.Name + "/"
	}
	return e.Name
}

func writeEntry(s storer.EncodedObjectStorer, name string, f File) (object.TreeEntry, error) {
	mode := f.Mode
	if mode == 0 {
		mode = filemode.Regular
	}
	if mode == filemode.Submodule {
		return object.TreeEntry{Name: name, Mode: mode, Hash: f.Gitlink}, nil
	}
	hash, err := WriteBlob(s, []byte(f.Content))
	if err != nil {
		return object.TreeEntry{}, err
	}
	return object.TreeEntry{Name: name, Mode: mode, Hash: hash}, nil
}

// WriteCommit stores a commit of tree with parents and message, by
// Identity, and returns its hash.
func WriteCommit(s storer.EncodedObjectStorer, tree plumbing.Hash, parents []plumbing.Hash, message string) (plumbing.Hash, error) {
	c := &object.Commit{Author: Identity, Committer: Identity, Message: message, TreeHash: tree, ParentHashes: parents}
	o := s.NewEncodedObject()
	if err := c.Encode(o); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(o)
}

// Commit builds files into a tree and commits it on parent (ZeroHash for
// a root commit).
func Commit(s storer.EncodedObjectStorer, parent plumbing.Hash, files map[string]File, message string) (plumbing.Hash, error) {
	tree, err := WriteTree(s, files)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	var parents []plumbing.Hash
	if parent != plumbing.ZeroHash {
		parents = []plumbing.Hash{parent}
	}
	return WriteCommit(s, tree, parents, message)
}

// Reachable returns every object reachable from commit: the commit, its
// ancestors, their trees and blobs. Gitlink targets are not followed.
func Reachable(s storer.EncodedObjectStorer, commit plumbing.Hash) (map[plumbing.Hash]bool, error) {
	seen := map[plumbing.Hash]bool{}
	queue := []plumbing.Hash{commit}
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if seen[h] {
			continue
		}
		c, err := object.GetCommit(s, h)
		if err != nil {
			return nil, fmt.Errorf("commit %s: %w", h, err)
		}
		seen[h] = true
		if err := reachableTree(s, c.TreeHash, seen); err != nil {
			return nil, err
		}
		queue = append(queue, c.ParentHashes...)
	}
	return seen, nil
}

func reachableTree(s storer.EncodedObjectStorer, hash plumbing.Hash, seen map[plumbing.Hash]bool) error {
	if seen[hash] {
		return nil
	}
	seen[hash] = true
	tree, err := object.GetTree(s, hash)
	if err != nil {
		return fmt.Errorf("tree %s: %w", hash, err)
	}
	for _, e := range tree.Entries {
		switch e.Mode {
		case filemode.Dir:
			if err := reachableTree(s, e.Hash, seen); err != nil {
				return err
			}
		case filemode.Submodule:
		default:
			seen[e.Hash] = true
		}
	}
	return nil
}

// Pack encodes, as a self-contained packfile, every object reachable from
// commit and not from parent (ZeroHash for none): what
// `git pack-objects --revs --stdout` writes for `commit ^parent`.
func Pack(s storer.EncodedObjectStorer, commit, parent plumbing.Hash) ([]byte, error) {
	want, err := Reachable(s, commit)
	if err != nil {
		return nil, err
	}
	have := map[plumbing.Hash]bool{}
	if parent != plumbing.ZeroHash {
		if have, err = Reachable(s, parent); err != nil {
			return nil, err
		}
	}
	var hashes []plumbing.Hash
	for h := range want {
		if !have[h] {
			hashes = append(hashes, h)
		}
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i][:], hashes[j][:]) < 0 })
	return EncodePack(s, hashes)
}

// EncodePack writes exactly the objects named by hashes as a packfile.
func EncodePack(s storer.EncodedObjectStorer, hashes []plumbing.Hash) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := packfile.NewEncoder(&buf, s, false).Encode(hashes, 10); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
