// These tests read the images Bazel actually built: every blob digest, the
// merged filesystem after whiteouts, and the bytes of what ships. They run
// under `bazel test //...` locally and in CI, and factory-build runs them
// before any push. They execute nothing inside an image; the pre-push smoke run
// (infra/image/worker/smoke.sh) is what starts its tools.
package image_test

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/selamy-labs/software-factory-engine/tools/deploy/ociimage"
)

const (
	rubricPath = "/specs/002-single-worker-batch-pilot/rubric.md"
	workspace  = "_main/"
)

func location(t *testing.T, rel string) string {
	t.Helper()
	root := os.Getenv("TEST_SRCDIR")
	if root == "" {
		t.Fatal("run this through bazel test")
	}
	return filepath.Join(root, rel)
}

func bytesOf(t *testing.T, rel string) []byte {
	t.Helper()
	got, err := os.ReadFile(location(t, rel))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func fromEnv(t *testing.T, name string) string {
	t.Helper()
	got := os.Getenv(name)
	if got == "" {
		t.Fatalf("%s is unset", name)
	}
	return got
}

func loadImage(t *testing.T, rel string, keep func(string) bool) *ociimage.Image {
	t.Helper()
	got, err := ociimage.Load(location(t, rel), t.TempDir(), keep)
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return got
}

func keepService(name string) bool {
	return !strings.HasPrefix(name, "/usr/") && !strings.HasPrefix(name, "/var/")
}

// keepWorker holds the programs, libraries and pinned text the checks read.
func keepWorker(name string) bool {
	for _, prefix := range []string{"/usr/bin/", "/usr/local/bin/", "/usr/lib/x86_64-linux-gnu/", "/usr/sbin/", "/usr/lib/python3.11/", "/usr/lib/gcc/", "/usr/lib/git-core/", "/etc/", "/var/lib/dpkg/status"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func assertNoProblems(t *testing.T, image *ociimage.Image, spec ociimage.Spec) {
	t.Helper()
	got, err := ociimage.Problems(image, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("%d problems, first 20: %q", len(got), got[:min(len(got), 20)])
	}
}

func assertBase(t *testing.T, image *ociimage.Image, base string, added int) int {
	t.Helper()
	parent := loadImage(t, base, func(string) bool { return false })
	if !image.BaseIs(parent) {
		t.Fatalf("does not start from the pinned base %s", base)
	}
	layers := len(parent.Config.RootFS.DiffIDs)
	if got := len(image.Config.RootFS.DiffIDs) - layers; got != added {
		t.Fatalf("%d own layers, want %d", got, added)
	}
	return layers
}

func serviceFiles(t *testing.T) []ociimage.File {
	t.Helper()
	return []ociimage.File{
		{Path: "/infra/profiles/tenants/example-partner.json", Mode: 0o444, Same: bytesOf(t, workspace+"infra/profiles/tenants/example-partner.json")},
		{Path: "/infra/profiles/tenants/example-org.json", Mode: 0o444, Same: bytesOf(t, workspace+"infra/profiles/tenants/example-org.json")},
		{Path: rubricPath, Mode: 0o444, Same: bytesOf(t, workspace+strings.TrimPrefix(rubricPath, "/"))},
	}
}

var serviceDirectories = []string{"/infra", "/infra/profiles", "/infra/profiles/tenants", "/specs", path.Dir(rubricPath)}

func serviceSpec(t *testing.T, name string, firstOwn int) ociimage.Spec {
	t.Helper()
	binary := bytesOf(t, fromEnv(t, strings.ToUpper(name)+"_BINARY"))
	return ociimage.Spec{
		User:          "65532:65532",
		Entrypoint:    []string{"/" + name},
		Env:           []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"},
		WorkingDir:    "/home/nonroot",
		Files:         append(serviceFiles(t), ociimage.File{Path: "/" + name, Mode: 0o755, Same: binary, Static: true}),
		Directories:   serviceDirectories,
		FirstOwnLayer: firstOwn,
		Owners:        []int{0},
		Forbidden:     []string{"/home/dev", "/tmp/", "execroot", "bazel-out"},
	}
}

func TestControllerImage(t *testing.T) {
	// Arrange
	image := loadImage(t, workspace+"infra/image/controller_image", keepService)
	first := assertBase(t, image, fromEnv(t, "DISTROLESS_BASE"), 4)
	spec := serviceSpec(t, "controller", first)
	spec.Files = append(spec.Files,
		ociimage.File{Path: "/infra/profiles/standard-v1.json", Mode: 0o444, Same: bytesOf(t, workspace+"infra/profiles/standard-v1.json")},
		ociimage.File{Path: "/infra/profiles/model-keys.json", Mode: 0o444, Same: bytesOf(t, workspace+"infra/profiles/model-keys.json")},
	)

	// Act / Assert
	assertNoProblems(t, image, spec)
}

func TestPublisherImage(t *testing.T) {
	// Arrange
	image := loadImage(t, workspace+"infra/image/publisher_image", keepService)
	first := assertBase(t, image, fromEnv(t, "DISTROLESS_BASE"), 3)
	spec := serviceSpec(t, "publisher", first)
	spec.Absent = []string{"/infra/profiles/standard-v1.json", "/infra/profiles/model-keys.json"}

	// Act / Assert
	assertNoProblems(t, image, spec)
}

// Check the actual one-shot runtime closure, including TLS for artifact downloads.
func assertELFNeededPresent(t *testing.T, image *ociimage.Image, binary string) {
	t.Helper()
	data, err := image.Read(binary)
	if err != nil {
		t.Fatalf("read %s: %v", binary, err)
	}
	file, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("parse ELF %s: %v", binary, err)
	}
	defer file.Close()
	libs, err := file.ImportedLibraries()
	if err != nil {
		t.Fatalf("imported libraries for %s: %v", binary, err)
	}
	for _, lib := range libs {
		if _, _, err := image.Resolve("/usr/lib/x86_64-linux-gnu/" + lib); err == nil {
			continue
		}
		if _, _, err := image.Resolve("/lib/x86_64-linux-gnu/" + lib); err != nil {
			t.Errorf("%s requires %s, which is missing from the image", binary, lib)
		}
	}
}

func TestRecordingPublisherImage(t *testing.T) {
	kept := map[string]bool{
		"/etc/ssl/certs/ca-certificates.crt": true,
		"/usr/bin/python3.11":                true,
		"/usr/lib/python3.11/lib-dynload/_ssl.cpython-311-x86_64-linux-gnu.so": true,
	}
	image := loadImage(t, workspace+"infra/image/recording_publisher_image", func(name string) bool {
		return kept[name]
	})
	assertBase(t, image, fromEnv(t, "DEBIAN_BASE"), 3)
	config := image.Config.Config
	if !slices.Equal(config.Entrypoint, []string{"/recording-publisher"}) || config.User != "65532:65532" {
		t.Fatal("unexpected recording publisher entrypoint or user")
	}
	for _, file := range []string{
		"/recording-publisher", "/usr/bin/python3", "/usr/lib/python3.11/zipfile.py",
		"/usr/lib/python3.11/lib-dynload/_ssl.cpython-311-x86_64-linux-gnu.so",
		"/usr/lib/x86_64-linux-gnu/libexpat.so.1",
		"/usr/lib/x86_64-linux-gnu/libssl.so.3", "/usr/lib/x86_64-linux-gnu/libcrypto.so.3",
		"/opt/factory/recording/publish_recording.py", "/opt/factory/recording/app_run.py", "/opt/factory/recording/app_writer.py",
		"/opt/factory/recording/comment_renderer.py", "/opt/factory/recording/evidence_schema.py",
	} {
		if _, _, err := image.Resolve(file); err != nil {
			t.Errorf("missing recording runtime file %s: %v", file, err)
		}
	}
	assertELFNeededPresent(t, image, "/usr/bin/python3.11")
	assertELFNeededPresent(t, image, "/usr/lib/python3.11/lib-dynload/_ssl.cpython-311-x86_64-linux-gnu.so")
	bundle, err := image.Read("/etc/ssl/certs/ca-certificates.crt")
	if err != nil || strings.Count(string(bundle), "BEGIN CERTIFICATE") < 100 {
		t.Fatal("image lacks a usable CA certificate bundle")
	}
}

func TestRecordingPollerImage(t *testing.T) {
	image := loadImage(t, workspace+"infra/image/recording_poller_image", keepService)
	first := assertBase(t, image, fromEnv(t, "DISTROLESS_BASE"), 1)
	binary := bytesOf(t, fromEnv(t, "RECORDING_POLLER_BINARY"))
	spec := ociimage.Spec{
		User:          "65532:65532",
		Entrypoint:    []string{"/recording-poller"},
		Env:           []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"},
		WorkingDir:    "/home/nonroot",
		Files:         []ociimage.File{{Path: "/recording-poller", Mode: 0o755, Same: binary, Static: true}},
		FirstOwnLayer: first,
		Owners:        []int{0},
		Forbidden:     []string{"/home/dev", "/tmp/", "execroot", "bazel-out"},
	}
	assertNoProblems(t, image, spec)
	bundle, err := image.Read("/etc/ssl/certs/ca-certificates.crt")
	if err != nil || strings.Count(string(bundle), "BEGIN CERTIFICATE") < 100 {
		t.Fatal("image lacks a usable CA certificate bundle")
	}
}

func tool(path string, t *testing.T, source []byte) ociimage.File {
	t.Helper()
	return ociimage.File{Path: path, Mode: 0o755, Same: source}
}

func workerSpec(t *testing.T, first int) ociimage.Spec {
	t.Helper()
	entrypoint := bytesOf(t, workspace+"infra/image/worker/entrypoint.sh")
	launcher := tool("/usr/local/bin/launcher", t, bytesOf(t, fromEnv(t, "LAUNCHER_BINARY")))
	launcher.Static = true
	var absent []string
	for _, name := range []string{
		"apt", "apt-cache", "apt-cdrom", "apt-config", "apt-get", "apt-key", "apt-mark", "dpkg", "dpkg-deb", "dpkg-divert",
		"dpkg-maintscript-helper", "dpkg-query", "dpkg-realpath", "dpkg-split", "dpkg-statoverride", "dpkg-trigger", "update-alternatives",
	} {
		absent = append(absent, "/usr/bin/"+name, "/bin/"+name)
	}
	for _, name := range []string{"dpkg-fsys-usrunmess", "dpkg-preconfigure", "dpkg-reconfigure"} {
		absent = append(absent, "/usr/sbin/"+name, "/sbin/"+name)
	}
	absent = append(absent, "/usr/lib/apt", "/usr/lib/apt/methods/http")
	return ociimage.Spec{
		User:       "65532:65532",
		Entrypoint: []string{"/usr/local/bin/entrypoint"},
		Env:        []string{"HOME=/home/nonroot", "USER=nonroot", "PATH=/usr/local/bin:/usr/bin:/bin"},
		WorkingDir: "/home/nonroot",
		Files: []ociimage.File{
			tool("/usr/local/bin/entrypoint", t, entrypoint),
			launcher,
			tool("/usr/local/bin/bazel", t, bytesOf(t, fromEnv(t, "BAZELISK"))),
			tool("/usr/local/bin/bazelisk", t, bytesOf(t, fromEnv(t, "BAZELISK"))),
			tool("/usr/local/bin/opencode", t, bytesOf(t, fromEnv(t, "OPENCODE"))),
			tool("/usr/local/bin/prek", t, bytesOf(t, fromEnv(t, "PREK"))),
		},
		Directories: []string{"/usr/local/bin", "/etc/ssl/certs", "/tmp"},
		Absent:      absent,
		Links: map[string]string{
			"/bin":   "usr/bin",
			"/lib":   "usr/lib",
			"/lib64": "usr/lib64",
			"/sbin":  "usr/sbin",
		},
		LibraryDirs:   []string{"/usr/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu/gconv", "/usr/lib/gcc/x86_64-linux-gnu/12"},
		FirstOwnLayer: first + 1,
		Owners:        []int{0, 65532},
		Forbidden:     []string{"/home/dev", "/tmp/", "execroot", "bazel-out"},
	}
}

func testWorkerCToolchain(t *testing.T, image *ociimage.Image) {
	for _, name := range []string{
		"/usr/include/stdio.h", "/usr/include/c++/12/vector", "/usr/lib/x86_64-linux-gnu/crt1.o",
		"/usr/lib/x86_64-linux-gnu/libc.so", "/usr/lib/gcc/x86_64-linux-gnu/12/libgcc.a", "/usr/lib/gcc/x86_64-linux-gnu/12/libstdc++.so",
		"/usr/lib/python3.11/ssl.py", "/usr/lib/python3.11/json/__init__.py", "/usr/lib/python3.11/lib-dynload/_ssl.cpython-311-x86_64-linux-gnu.so",
	} {
		if _, _, err := image.Resolve(name); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{
		"/usr/bin/cc", "/usr/bin/c++", "/usr/bin/cpp", "/usr/bin/ld", "/usr/bin/as", "/usr/bin/python3", "/usr/bin/git",
		"/usr/bin/curl", "/usr/bin/perl", "/usr/bin/openssl", "/usr/lib/gcc/x86_64-linux-gnu/12/cc1plus",
		"/usr/lib64/ld-linux-x86-64.so.2",
	} {
		if _, err := image.Read(name); err != nil {
			t.Error(err)
		}
	}
}

func testWorkerNonroot(t *testing.T, image *ociimage.Image) {
	passwd, err := image.Read("/etc/passwd")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(passwd), "nonroot:x:65532:65532::/home/nonroot:/bin/bash\n") {
		t.Fatalf("passwd: %s", passwd)
	}
	group, err := image.Read("/etc/group")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(group), "nonroot:x:65532:\n") {
		t.Fatalf("group: %s", group)
	}
	parent := image.Files["/home"]
	if parent == nil || parent.Header.Uid != 0 || parent.Header.Gid != 0 || parent.Header.Mode&0o7777 != 0o755 {
		t.Fatalf("/home: %+v", parent)
	}
	home := image.Files["/home/nonroot"]
	if home == nil || home.Header.Uid != 65532 || home.Header.Gid != 65532 || home.Header.Mode&0o7777 != 0o755 {
		t.Fatalf("home: %+v", home)
	}
}

func testWorkerOpenSSL(t *testing.T, image *ociimage.Image) {
	bundle, err := image.Read("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(bundle), "BEGIN CERTIFICATE"); got < 100 {
		t.Fatalf("%d certificates", got)
	}
	resolved, _, err := image.Resolve("/usr/lib/ssl/cert.pem")
	if err != nil || resolved != "/etc/ssl/certs/ca-certificates.crt" {
		t.Fatalf("cert.pem: %q %v", resolved, err)
	}
}

func testWorkerPackages(t *testing.T, image *ociimage.Image) {
	declared := declaredPackages(t)
	if len(declared) < 70 {
		t.Fatalf("%d packages declared in MODULE.bazel", len(declared))
	}
	for _, name := range declared {
		if _, err := image.Read("/var/lib/dpkg/status.d/" + name); err != nil {
			t.Error(err)
		}
	}
	listed := 0
	for name := range image.Files {
		if strings.HasPrefix(name, "/var/lib/dpkg/status.d/") && !strings.HasSuffix(name, ".md5sums") {
			listed++
		}
	}
	if listed != len(declared) {
		t.Fatalf("%d status.d entries for %d declared packages", listed, len(declared))
	}
}

func testWorkerLibcHeaders(t *testing.T, image *ociimage.Image) {
	status, err := image.Read("/var/lib/dpkg/status")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?m)^Package: libc6\n(?:.+\n)*?Version: (.+)$`).FindSubmatch(status)
	if found == nil {
		t.Fatal("base status has no libc6")
	}
	if got := pinnedVersions(t)["libc6-dev"]; got != string(found[1]) {
		t.Fatalf("libc6-dev %s, base libc6 %s", got, found[1])
	}
}

func TestWorkerImage(t *testing.T) {
	// Arrange
	image := loadImage(t, workspace+"infra/image/worker_image", keepWorker)
	first := assertBase(t, image, fromEnv(t, "DEBIAN_BASE"), 4)
	spec := workerSpec(t, first)

	// Act / Assert
	assertNoProblems(t, image, spec)

	t.Run("the C toolchain's inputs are present", func(t *testing.T) {
		testWorkerCToolchain(t, image)
	})

	t.Run("nonroot exists and owns its home", func(t *testing.T) {
		testWorkerNonroot(t, image)
	})

	t.Run("OpenSSL's default bundle is the generated one", func(t *testing.T) {
		testWorkerOpenSSL(t, image)
	})

	t.Run("every added package is in the scanner inventory", func(t *testing.T) {
		testWorkerPackages(t, image)
	})

	t.Run("libc headers match the base libc", func(t *testing.T) {
		testWorkerLibcHeaders(t, image)
	})
}

func TestABarePushRefuses(t *testing.T) {
	for _, name := range []string{"controller", "publisher", "worker"} {
		t.Run(name, func(t *testing.T) {
			// Arrange: the push program, with no --repository.
			program := location(t, workspace+"infra/image/push_"+name+"_push_"+name+".sh")
			if _, err := os.Stat(program); err != nil {
				program = location(t, workspace+"infra/image/push_push_"+name+".sh")
			}
			command := exec.Command(program)
			command.Env = append(os.Environ(), "RUNFILES_DIR="+os.Getenv("TEST_SRCDIR"))

			// Act
			output, err := command.CombinedOutput()

			// Assert
			if err == nil || !strings.Contains(string(output), "repository not set") {
				t.Fatalf("err %v, output %s", err, output)
			}
		})
	}
}

func runWorkerRegressionCase(t *testing.T, image *ociimage.Image, spec ociimage.Spec, corrupt func(map[string]*ociimage.Entry), want string) {
	t.Helper()
	broken := *image
	broken.Files = cloned(image.Files)
	corrupt(broken.Files)
	got, err := ociimage.Problems(&broken, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, want) }) {
		t.Fatalf("got %q, want %q", got[:min(len(got), 5)], want)
	}
}

type workerRegressionCase struct {
	name    string
	corrupt func(files map[string]*ociimage.Entry)
	want    string
}

func getWorkerRegressionCases() []workerRegressionCase {
	return []workerRegressionCase{
		{"a library git needs is lost", func(f map[string]*ociimage.Entry) {
			for name := range f {
				if strings.HasPrefix(name, "/usr/lib/x86_64-linux-gnu/libcurl-gnutls.so") {
					delete(f, name)
				}
			}
		}, "libcurl-gnutls"},
		{"a merged-usr link is replaced", func(f map[string]*ociimage.Entry) {
			f["/lib64"] = &ociimage.Entry{Header: &tar.Header{Typeflag: tar.TypeDir, Mode: 0o755}}
		}, "/lib64: is not the link"},
		{"the Python sqlite library is lost", func(f map[string]*ociimage.Entry) {
			for name := range f {
				if strings.HasPrefix(name, "/usr/lib/x86_64-linux-gnu/libsqlite3.so") {
					delete(f, name)
				}
			}
		}, "libsqlite3"},
		{"apt comes back", func(f map[string]*ociimage.Entry) {
			f["/usr/bin/apt-get"] = &ociimage.Entry{Header: &tar.Header{Typeflag: tar.TypeReg, Mode: 0o755}}
		}, "must be absent"},
		{"launcher replaced", func(f map[string]*ociimage.Entry) { f["/usr/local/bin/launcher"].Content = f["/usr/bin/git"].Content }, "differs"},
		{"prek replaced", func(f map[string]*ociimage.Entry) { f["/usr/local/bin/prek"].Content = f["/usr/bin/git"].Content }, "differs"},
		{"prek loses its x bit", func(f map[string]*ociimage.Entry) { f["/usr/local/bin/prek"].Header.Mode = 0o644 }, "mode"},
		{"entry point loses its x bit", func(f map[string]*ociimage.Entry) { f["/usr/local/bin/entrypoint"].Header.Mode = 0o644 }, "mode"},
	}
}

// A check that cannot fail on the real artifact proves nothing. Each case
// breaks the loaded worker image the way a real regression would.
func TestWorkerChecksCatchRealRegressions(t *testing.T) {
	// Arrange
	image := loadImage(t, workspace+"infra/image/worker_image", keepWorker)
	first := assertBase(t, image, fromEnv(t, "DEBIAN_BASE"), 4)
	spec := workerSpec(t, first)

	// Act / Assert
	for _, c := range getWorkerRegressionCases() {
		t.Run(c.name, func(t *testing.T) {
			runWorkerRegressionCase(t, image, spec, c.corrupt, c.want)
		})
	}
}

func cloned(files map[string]*ociimage.Entry) map[string]*ociimage.Entry {
	out := maps.Clone(files)
	for name, entry := range out {
		header := *entry.Header
		out[name] = &ociimage.Entry{Header: &header, Content: entry.Content}
	}
	return out
}

// declaredPackages reads the apt.install list out of MODULE.bazel, the one list
// infra/image/BUILD.bazel has to repeat.
func declaredPackages(t *testing.T) []string {
	t.Helper()
	module := string(bytesOf(t, workspace+"MODULE.bazel"))
	_, install, found := strings.Cut(module, "apt.install(")
	if !found {
		t.Fatal("MODULE.bazel has no apt.install")
	}
	_, install, _ = strings.Cut(install, "packages = [")
	install, _, _ = strings.Cut(install, "\n    ],")
	install += "\n"
	var out []string
	for _, match := range regexp.MustCompile(`(?m)^        "([^"]+)",$`).FindAllStringSubmatch(install, -1) {
		out = append(out, match[1])
	}
	return out
}

type lockedDeb struct {
	Attributes struct {
		PackageName string   `json:"package_name"`
		URLs        []string `json:"urls"`
		SHA256      string   `json:"sha256"`
	} `json:"attributes"`
}

func lockedDebs(t *testing.T) map[string]lockedDeb {
	t.Helper()
	var lock struct {
		ModuleExtensions map[string]struct {
			General struct {
				GeneratedRepoSpecs map[string]lockedDeb `json:"generatedRepoSpecs"`
			} `json:"general"`
		} `json:"moduleExtensions"`
	}
	if err := json.Unmarshal(bytesOf(t, workspace+"MODULE.bazel.lock"), &lock); err != nil {
		t.Fatal(err)
	}
	out := map[string]lockedDeb{}
	for _, spec := range lock.ModuleExtensions["@@rules_distroless+//apt:extensions.bzl%apt"].General.GeneratedRepoSpecs {
		if spec.Attributes.PackageName != "" {
			out[spec.Attributes.PackageName] = spec
		}
	}
	return out
}

var debName = regexp.MustCompile(`/[^/_]+_([^_]+)_(?:amd64|all)\.deb$`)

func pinnedVersions(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, deb := range lockedDebs(t) {
		found := debName.FindStringSubmatch(deb.Attributes.URLs[0])
		if found == nil {
			t.Fatalf("%s: unexpected URL %s", name, deb.Attributes.URLs[0])
		}
		out[name] = found[1]
	}
	return out
}

func TestEveryDebianPackageIsPinnedBySnapshotAndDigest(t *testing.T) {
	// Arrange
	debs := lockedDebs(t)

	// Act / Assert
	if len(debs) < 70 {
		t.Fatalf("%d packages in MODULE.bazel.lock", len(debs))
	}
	for name, deb := range debs {
		for _, url := range deb.Attributes.URLs {
			if !strings.HasPrefix(url, "https://snapshot.debian.org/archive/debian") {
				t.Errorf("%s comes from a moving archive: %s", name, url)
			}
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(deb.Attributes.SHA256) {
			t.Errorf("%s has no digest", name)
		}
	}
}

func TestWorkerToolVersionsAreThePinnedOnes(t *testing.T) {
	// Arrange: the versions the Dockerfile pinned, in the form the archive names
	// its files (an epoch appears as `%3a`).
	want := map[string]string{
		"ca-certificates": "20250419~deb12u2",
		"curl":            "7.88.1-10+deb12u15",
		"g++":             "12.2.0-3",
		"gcc":             "12.2.0-3",
		"git":             "2.39.5-0+deb12u3",
		"libc6-dev":       "2.36-9+deb12u14",
		"python3":         "3.11.2-1+b1",
	}

	// Act
	got := pinnedVersions(t)

	// Assert
	for name, version := range want {
		if got[name] != version {
			t.Errorf("%s: %q, want %q", name, got[name], version)
		}
	}
}

func declaredOCIImages(t *testing.T) []string {
	t.Helper()
	build := string(bytesOf(t, workspace+"infra/image/BUILD.bazel"))
	re := regexp.MustCompile(`(?ms)\boci_image\(\s*name\s*=\s*"([^"]+)"`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(build, -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	if len(out) == 0 {
		t.Fatal("infra/image/BUILD.bazel declared no oci_image targets")
	}
	return out
}

func loadSizeBudgets(t *testing.T) map[string]ociimage.SizeBudget {
	t.Helper()
	budgets, err := ociimage.ParseSizeBudgets(bytes.NewReader(bytesOf(t, workspace+"infra/image/size_budgets.json")))
	if err != nil {
		t.Fatal(err)
	}
	return budgets
}

// TestImageSizeBudgets enforces the declarative per-image size and layer caps
// in infra/image/size_budgets.json on every oci_image built by //infra/image.
func TestImageSizeBudgets(t *testing.T) {
	declared := declaredOCIImages(t)
	budgets := loadSizeBudgets(t)
	if probs := ociimage.InventoryProblems(declared, budgets); len(probs) != 0 {
		t.Fatalf("size budget inventory mismatch: %q", probs)
	}
	for _, name := range declared {
		t.Run(name, func(t *testing.T) {
			image := loadImage(t, workspace+"infra/image/"+name, func(string) bool { return false })
			got, err := ociimage.MeasureSize(image.Image)
			if err != nil {
				t.Fatalf("measure %s: %v", name, err)
			}
			budget := budgets[name]
			t.Logf("%s: compressed=%d B (budget %d B), uncompressed=%d B (budget %d B), layers=%d (budget %d)",
				name, got.CompressedBytes, budget.MaxCompressedBytes,
				got.UncompressedBytes, budget.MaxUncompressedBytes,
				got.Layers, budget.MaxLayers)
			if probs := ociimage.SizeBudgetProblems(name, got, budget); len(probs) != 0 {
				t.Fatalf("size budget exceeded:\n%s", strings.Join(probs, "\n"))
			}
		})
	}
}

// TestImageSizeBudgetsRejectPlantedViolation proves the budget gate fails on a
// real built image when a bloat layer or unbudgeted image target is planted.
func TestImageSizeBudgetsRejectPlantedViolation(t *testing.T) {
	budgets := loadSizeBudgets(t)
	budget := budgets["controller_image"]
	image := loadImage(t, workspace+"infra/image/controller_image", func(string) bool { return false })
	baseline, err := ociimage.MeasureSize(image.Image)
	if err != nil {
		t.Fatalf("measure baseline controller_image: %v", err)
	}
	if probs := ociimage.SizeBudgetProblems("controller_image", baseline, budget); len(probs) != 0 {
		t.Fatalf("baseline controller_image failed budget: %q", probs)
	}

	// Plant a 4 MiB incompressible layer on top of the real controller_image.
	payload := make([]byte, 4*1024*1024)
	var state uint32 = 0x5eed110
	for i := range payload {
		state = state*1664525 + 1013904223
		payload[i] = byte(state >> 24)
	}
	var rawTar bytes.Buffer
	tw := tar.NewWriter(&rawTar)
	if err := tw.WriteHeader(&tar.Header{Name: "planted-bloat.bin", Mode: 0o644, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	bloatLayer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(rawTar.Bytes())), nil
	}, tarball.WithMediaType(types.OCILayer))
	if err != nil {
		t.Fatal(err)
	}
	bloated, err := mutate.AppendLayers(image.Image, bloatLayer)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ociimage.MeasureSize(bloated)
	if err != nil {
		t.Fatal(err)
	}
	probs := ociimage.SizeBudgetProblems("controller_image", got, budget)
	t.Logf("planted violation diagnostics:\n%s", strings.Join(probs, "\n"))
	for _, want := range []string{"compressed size", "uncompressed size", "layer count"} {
		if !slices.ContainsFunc(probs, func(p string) bool { return strings.Contains(p, want) }) {
			t.Fatalf("planted violation missing %q diagnostic; got %q", want, probs)
		}
	}
	if inv := ociimage.InventoryProblems(append(declaredOCIImages(t), "unbudgeted_image"), budgets); len(inv) == 0 {
		t.Fatal("planted unbudgeted_image was not rejected")
	}
}
