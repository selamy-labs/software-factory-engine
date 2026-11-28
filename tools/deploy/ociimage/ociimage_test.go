package ociimage

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type member struct {
	name, link string
	kind       byte
	mode       int64
	uid        int
	body       []byte
}

func file(name string, body []byte, mode int64) member {
	return member{name: name, kind: tar.TypeReg, mode: mode, body: body}
}

func symlink(name, target string) member {
	return member{name: name, kind: tar.TypeSymlink, link: target, mode: 0o777}
}

func directory(name string, mode int64) member {
	return member{name: name, kind: tar.TypeDir, mode: mode}
}

func layerOf(t *testing.T, members []member) v1.Layer {
	t.Helper()
	var raw bytes.Buffer
	writer := tar.NewWriter(&raw)
	for _, m := range members {
		header := &tar.Header{Name: m.name, Typeflag: m.kind, Linkname: m.link, Mode: m.mode, Uid: m.uid, Size: int64(len(m.body))}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw.Bytes())), nil
	}, tarball.WithMediaType(types.OCILayer))
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

type setup func(*v1.ConfigFile)

func baseConfig(c *v1.ConfigFile) {
	c.Architecture, c.OS = "amd64", "linux"
	c.Config.User = "65532:65532"
	c.Config.Entrypoint = []string{"/app"}
}

// writeLayout writes a real OCI layout with go-containerregistry itself, so
// every test reads it the way the real images are read.
func writeLayout(t *testing.T, configure setup, layers ...[]member) string {
	t.Helper()
	image := mutate.MediaType(mutate.ConfigMediaType(empty.Image, types.OCIConfigJSON), types.OCIManifestSchema1)
	for _, members := range layers {
		var err error
		if image, err = mutate.AppendLayers(image, layerOf(t, members)); err != nil {
			t.Fatal(err)
		}
	}
	config, err := image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	config = config.DeepCopy()
	baseConfig(config)
	if configure != nil {
		configure(config)
	}
	if image, err = mutate.ConfigFile(image, config); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := path.AppendImage(image); err != nil {
		t.Fatal(err)
	}
	return dir
}

func keepAll(string) bool { return true }

func load(t *testing.T, dir string) *Image {
	t.Helper()
	m, err := Load(dir, t.TempDir(), keepAll)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func problems(t *testing.T, m *Image, spec Spec) []string {
	t.Helper()
	got, err := Problems(m, spec)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// executable is the smallest ELF file CheckStaticExecutable accepts.
func executable(t *testing.T, kind elf.Type) []byte {
	t.Helper()
	var b bytes.Buffer
	header := elf.Header64{Type: uint16(kind), Machine: uint16(elf.EM_X86_64), Version: 1, Ehsize: 64, Phentsize: 56, Shentsize: 64}
	copy(header.Ident[:], []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	if err := binary.Write(&b, binary.LittleEndian, header); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func spec() Spec {
	return Spec{
		User:       "65532:65532",
		Entrypoint: []string{"/app"},
		Owners:     []int{0, 65532},
		Forbidden:  []string{"/home/dev", "execroot"},
	}
}

func TestProblemsAcceptsAConformingImage(t *testing.T) {
	// Arrange
	app := executable(t, elf.ET_EXEC)
	m := load(t, writeLayout(t, nil, []member{file("app", app, 0o755), directory("etc", 0o755), directory("usr/bin", 0o755), symlink("bin", "usr/bin")}))
	want := spec()
	want.Files = []File{{Path: "/app", Mode: 0o755, Same: app, Static: true}}
	want.Directories = []string{"/etc", "/usr"}
	want.Absent = []string{"/usr/bin/dpkg"}
	want.Links = map[string]string{"/bin": "usr/bin"}

	// Act
	got := problems(t, m, want)

	// Assert
	if len(got) != 0 {
		t.Fatalf("refused: %q", got)
	}
}

func TestProblemsRefusesEachDefect(t *testing.T) {
	// Arrange
	app := executable(t, elf.ET_EXEC)
	cases := []struct {
		name      string
		configure setup
		spec      func(*Spec)
		layers    [][]member
		want      string
	}{
		{name: "wrong architecture", configure: func(c *v1.ConfigFile) { c.Architecture = "arm64" }, want: "platform"},
		{name: "root user", configure: func(c *v1.ConfigFile) { c.Config.User = "0:0" }, want: "user"},
		{name: "entrypoint changed", configure: func(c *v1.ConfigFile) { c.Config.Entrypoint = []string{"/bin/sh"} }, want: "entrypoint"},
		{name: "cmd added", configure: func(c *v1.ConfigFile) { c.Config.Cmd = []string{"x"} }, want: "cmd"},
		{name: "working directory", configure: func(c *v1.ConfigFile) { c.Config.WorkingDir = "/tmp" }, want: "working directory"},
		{name: "environment missing", spec: func(s *Spec) { s.Env = []string{"HOME=/h"} }, want: "environment"},
		{name: "environment added", configure: func(c *v1.ConfigFile) { c.Config.Env = []string{"LD_PRELOAD=/x"} }, want: "environment"},
		{name: "unreadable file", spec: func(s *Spec) { s.Files = []File{{Path: "/app", Mode: 0o444}} }, want: "mode"},
		{name: "wrong owner", spec: func(s *Spec) { s.Files = []File{{Path: "/app", Mode: 0o755, UID: 7}} }, want: "owner"},
		{name: "changed bytes", spec: func(s *Spec) { s.Files = []File{{Path: "/app", Mode: 0o755, Same: []byte("x")}} }, want: "differs"},
		{name: "missing file", spec: func(s *Spec) { s.Files = []File{{Path: "/nope", Mode: 0o755}} }, want: "no such path"},
		{name: "directory for file", spec: func(s *Spec) { s.Files = []File{{Path: "/d", Mode: 0o755}} },
			layers: [][]member{{file("app", app, 0o755), directory("d", 0o755)}}, want: "not a regular file"},
		{name: "not static", spec: func(s *Spec) { s.Files = []File{{Path: "/app", Mode: 0o755, Static: true}} },
			layers: [][]member{{file("app", executable(t, elf.ET_DYN), 0o755)}}, want: "not a fixed executable"},
		{name: "untraversable directory", spec: func(s *Spec) { s.Directories = []string{"/d"} },
			layers: [][]member{{file("app", app, 0o755), directory("d", 0o700)}}, want: "not traversable"},
		{name: "explicitly inaccessible directory", spec: func(s *Spec) { s.Directories = []string{"/d"} },
			layers: [][]member{{file("app", app, 0o755), directory("d", 0)}}, want: "not traversable"},
		{name: "file for directory", spec: func(s *Spec) { s.Directories = []string{"/app"} }, want: "not a directory"},
		{name: "missing directory", spec: func(s *Spec) { s.Directories = []string{"/nope"} }, want: "no such path"},
		{name: "package manager visible", spec: func(s *Spec) { s.Absent = []string{"/app"} }, want: "must be absent"},
		{name: "directory replaced the merged-usr link", spec: func(s *Spec) { s.Links = map[string]string{"/bin": "usr/bin"} },
			layers: [][]member{{file("app", app, 0o755), symlink("bin", "usr/bin")}, {directory("bin", 0o755)}}, want: "not the link"},
		{name: "host path", layers: [][]member{{file("app", app, 0o755), file("home/dev/x", nil, 0o644)}}, want: "host path"},
		{name: "host path in a link", layers: [][]member{{file("app", app, 0o755), symlink("x", "/execroot/y")}}, want: "host path"},
		{name: "host owner", layers: [][]member{{{name: "app", kind: tar.TypeReg, mode: 0o755, uid: 1000}}}, want: "unexpected owner"},
	}

	// Act / Assert
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			layers := c.layers
			if layers == nil {
				layers = [][]member{{file("app", app, 0o755)}}
			}
			want := spec()
			if c.spec != nil {
				c.spec(&want)
			}
			got := problems(t, load(t, writeLayout(t, c.configure, layers...)), want)
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("got %q, want a problem containing %q", got, c.want)
			}
		})
	}
}

func TestFlattenedViewHonoursWhiteoutsAndLinks(t *testing.T) {
	// Arrange
	dir := writeLayout(t, nil,
		[]member{file("usr/bin/dpkg", []byte("x"), 0o755), file("usr/bin/tool", []byte("y"), 0o755), symlink("bin", "usr/bin"), file("opt/a/b", nil, 0o644), file("gone/c", nil, 0o644)},
		[]member{file("usr/bin/.wh.dpkg", nil, 0o644), file("opt/a/.wh..wh..opq", nil, 0o644), file("opt/a/new", nil, 0o644), file(".wh.gone", nil, 0o644)},
	)

	// Act
	m := load(t, dir)

	// Assert
	for _, name := range []string{"/usr/bin/dpkg", "/bin/dpkg", "/opt/a/b", "/gone/c"} {
		if _, _, err := m.Resolve(name); err == nil {
			t.Fatalf("%s survived its whiteout", name)
		}
	}
	got, err := m.Read("/bin/tool")
	if err != nil || string(got) != "y" {
		t.Fatalf("/bin/tool through the link: %q %v", got, err)
	}
	if _, _, err := m.Resolve("/opt/a/new"); err != nil {
		t.Fatal(err)
	}
}

func TestResolveAndReadRefuseWhatTheyCannotReach(t *testing.T) {
	// Arrange
	m := load(t, writeLayout(t, nil, []member{symlink("a", "b"), symlink("b", "a"), symlink("c", "missing"), file("kept", []byte("x"), 0o644)}))
	unkept, err := Load(writeLayout(t, nil, []member{file("data", []byte("x"), 0o644)}), t.TempDir(), func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}

	// Act / Assert
	if _, _, err := m.Resolve("/a"); err == nil || !strings.Contains(err.Error(), "too many links") {
		t.Fatalf("cycle: %v", err)
	}
	if _, _, err := m.Resolve("/c"); err == nil {
		t.Fatal("dangling link resolved")
	}
	if _, err := m.Read("/nope"); err == nil {
		t.Fatal("missing file read")
	}
	if _, err := unkept.Read("/data"); err == nil || !strings.Contains(err.Error(), "not kept") {
		t.Fatalf("unkept: %v", err)
	}
}

func TestLoadRefusesATamperedLayout(t *testing.T) {
	// Arrange
	dir := writeLayout(t, nil, []member{file("app", []byte("bytes"), 0o755)})
	blobs, err := filepath.Glob(filepath.Join(dir, "blobs", "sha256", "*"))
	if err != nil {
		t.Fatal(err)
	}

	// Act / Assert: flipping any byte of any blob is refused.
	for _, name := range blobs {
		good, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		bad := slices.Clone(good)
		bad[len(bad)-1] ^= 0xff
		if err := os.WriteFile(name, bad, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir, t.TempDir(), keepAll); err == nil {
			t.Fatalf("tampered %s accepted", filepath.Base(name))
		}
		if err := os.WriteFile(name, good, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadRefusesWhatIsNotOneOCIManifest(t *testing.T) {
	// Arrange
	two := writeLayout(t, nil, []member{file("a", nil, 0o644)})
	path, err := layout.FromPath(two)
	if err != nil {
		t.Fatal(err)
	}
	if err := path.AppendImage(empty.Image); err != nil {
		t.Fatal(err)
	}
	docker := t.TempDir()
	written, err := layout.Write(docker, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := written.AppendImage(empty.Image); err != nil {
		t.Fatal(err)
	}

	// Act / Assert
	if _, err := Load(t.TempDir(), t.TempDir(), keepAll); err == nil {
		t.Fatal("empty directory accepted")
	}
	if _, err := Load(two, t.TempDir(), keepAll); err == nil || !strings.Contains(err.Error(), "one manifest") {
		t.Fatalf("two manifests: %v", err)
	}
	if _, err := Load(docker, t.TempDir(), keepAll); err == nil || !strings.Contains(err.Error(), "manifest type") {
		t.Fatalf("Docker manifest: %v", err)
	}
}

func TestLoadFollowsTheSymbolicLinksBazelPresents(t *testing.T) {
	// Arrange: a layout whose every blob is a link, as in a runfiles tree.
	dir := writeLayout(t, nil, []member{file("app", []byte("bytes"), 0o755)})
	linked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linked, "blobs", "sha256"), 0o755); err != nil {
		t.Fatal(err)
	}
	blobs, err := filepath.Glob(filepath.Join(dir, "blobs", "sha256", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(blobs, filepath.Join(dir, "index.json"), filepath.Join(dir, "oci-layout")) {
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(name, filepath.Join(linked, rel)); err != nil {
			t.Fatal(err)
		}
	}

	// Act
	m := load(t, linked)

	// Assert
	if got, err := m.Read("/app"); err != nil || string(got) != "bytes" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestHardLinksResolveByName(t *testing.T) {
	// Arrange: the same-layer hard links Debian packages ship.
	m := load(t, writeLayout(t, nil, []member{
		file("usr/bin/tool", []byte("y"), 0o755),
		{name: "usr/bin/alias", kind: tar.TypeLink, link: "usr/bin/tool", mode: 0o755},
	}))

	// Act
	got, err := m.Read("/usr/bin/alias")

	// Assert
	if err != nil || string(got) != "y" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestProblemsRefusesAnUnreadableELF(t *testing.T) {
	// Arrange: ELF magic with nothing after it, named as a program to inspect.
	m := load(t, writeLayout(t, nil, []member{file("usr/bin/broken", []byte(elf.ELFMAG+"x"), 0o755)}))
	want := spec()
	want.LibraryDirs = []string{"/usr/lib"}

	// Act
	got := problems(t, m, want)

	// Assert
	if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, "/usr/bin/broken") }) {
		t.Fatalf("got %q", got)
	}
}

func TestLoadRefusesAnIncompleteLayout(t *testing.T) {
	for _, name := range []string{"index.json", "oci-layout"} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			dir := writeLayout(t, nil, []member{file("app", []byte("x"), 0o755)})
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}

			// Act
			_, err := Load(dir, t.TempDir(), keepAll)

			// Assert
			if err == nil {
				t.Fatal("incomplete layout accepted")
			}
		})
	}
}

func TestLoadRefusesACorruptIndexAndAnUnusableScratch(t *testing.T) {
	// Arrange
	corrupt := writeLayout(t, nil, []member{file("app", nil, 0o755)})
	if err := os.WriteFile(filepath.Join(corrupt, "index.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := writeLayout(t, nil, []member{file("app", nil, 0o755)})
	blobs, err := filepath.Glob(filepath.Join(missing, "blobs", "sha256", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range blobs {
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	notADirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADirectory, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Act / Assert
	if _, err := Load(corrupt, t.TempDir(), keepAll); err == nil {
		t.Fatal("corrupt index accepted")
	}
	if _, err := Load(missing, t.TempDir(), keepAll); err == nil {
		t.Fatal("layout without blobs accepted")
	}
	if _, err := Load(missing, notADirectory, keepAll); err == nil {
		t.Fatal("unusable scratch accepted")
	}
}

func TestNeededLibrariesMustExist(t *testing.T) {
	// Arrange: a real dynamic program from this host, whichever one it has.
	program, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := elf.NewFile(bytes.NewReader(program))
	if err != nil {
		t.Fatal(err)
	}
	needed, err := parsed.ImportedLibraries()
	if err != nil || len(needed) == 0 {
		t.Fatalf("/bin/sh is not dynamic: %q %v", needed, err)
	}
	libraries := []member{file("usr/bin/tool", program, 0o755)}
	for _, name := range needed {
		libraries = append(libraries, file("usr/lib/"+name, nil, 0o644))
	}
	want := spec()
	want.LibraryDirs = []string{"/usr/lib"}

	// Act
	without := problems(t, load(t, writeLayout(t, nil, libraries[:1])), want)
	with := problems(t, load(t, writeLayout(t, nil, libraries)), want)

	// Assert
	if !slices.ContainsFunc(without, func(p string) bool { return strings.Contains(p, "needs "+needed[0]) }) {
		t.Fatalf("missing library not reported: %q", without)
	}
	if len(with) != 0 {
		t.Fatalf("present libraries refused: %q", with)
	}
}

func TestBaseIs(t *testing.T) {
	// Arrange
	base := []member{file("a", []byte("a"), 0o644)}
	child := load(t, writeLayout(t, nil, base, []member{file("b", []byte("b"), 0o644)}))
	parent := load(t, writeLayout(t, nil, base))
	other := load(t, writeLayout(t, nil, []member{file("c", []byte("c"), 0o644)}))

	// Act / Assert
	if !child.BaseIs(parent) {
		t.Fatal("real parent refused")
	}
	if child.BaseIs(other) || parent.BaseIs(child) {
		t.Fatal("unrelated base accepted")
	}
}

func TestProblemsReportsAnOwnLayerOutOfRange(t *testing.T) {
	// Arrange
	m := load(t, writeLayout(t, nil, []member{file("a", nil, 0o644)}))
	want := spec()
	want.FirstOwnLayer = 9

	// Act
	_, err := Problems(m, want)

	// Assert
	if err == nil {
		t.Fatal("out of range accepted")
	}
}
