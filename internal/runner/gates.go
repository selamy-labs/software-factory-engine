package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

const maxOutputBytes = 64 * 1024

// GateExecutionResult records the execution outcome of a single declared gate command.
type GateExecutionResult struct {
	Gate       string `json:"gate"`
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	Passed     bool   `json:"passed"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// GateExecutionReport records the outcome of executing declared gates inside the Batch container.
// In-job gates are an untrusted, advisory signal. Authoritative verification belongs to the
// target repository's protected CI on the resulting PR plus review gates before merge.
type GateExecutionReport struct {
	Advisory         bool                  `json:"advisory"`
	Passed           bool                  `json:"passed"`
	Results          []GateExecutionResult `json:"results"`
	BaseSha          string                `json:"base_sha,omitempty"`
	CommitSha        string                `json:"commit_sha,omitempty"`
	ParentSha        string                `json:"parent_sha,omitempty"`
	TreeSha          string                `json:"tree_sha,omitempty"`
	DefinitionDigest string                `json:"definition_digest,omitempty"`
	ArtifactDigest   string                `json:"artifact_digest,omitempty"`
	RunnerVersion    string                `json:"runner_version,omitempty"`
}

// ExecuteDeclaredGates runs the factory-owned declared gate commands in repoDir inside the container sandbox.
func ExecuteDeclaredGates(ctx context.Context, repoDir string, gates []GateDefinition, runnerBin, commitSha, parentSha, treeSha, baseSha, definitionDigest string, extraEnv ...string) (*GateExecutionReport, error) {
	report := &GateExecutionReport{
		Advisory:         true,
		Passed:           true,
		Results:          make([]GateExecutionResult, 0, len(gates)),
		BaseSha:          baseSha,
		CommitSha:        commitSha,
		ParentSha:        parentSha,
		TreeSha:          treeSha,
		DefinitionDigest: definitionDigest,
	}

	env := ScrubbedToolEnv()
	if runnerBin != "" {
		runnerDir := filepath.Dir(runnerBin)
		env = append(env, "PATH="+runnerDir+":"+credentials.Getenv(credentials.KeyPath))
	}
	env = append(env, extraEnv...)

	for _, g := range gates {
		res := executeSingleGate(ctx, repoDir, g, env)
		report.Results = append(report.Results, res)
		if !res.Passed {
			report.Passed = false
		}
	}

	digest, err := computeDirectoryDigest(repoDir)
	if err != nil {
		report.Passed = false
		return report, fmt.Errorf("failed to compute directory digest: %w", err)
	}
	report.ArtifactDigest = digest

	return report, nil
}

type cappedBuffer struct {
	buf       []byte
	limit     int
	truncated int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(c.buf)+len(p) <= c.limit {
		c.buf = append(c.buf, p...)
		return n, nil
	}
	if len(p) >= c.limit {
		c.truncated += int64(len(c.buf) + len(p) - c.limit)
		c.buf = append(c.buf[:0], p[len(p)-c.limit:]...)
		return n, nil
	}
	overflow := len(c.buf) + len(p) - c.limit
	c.truncated += int64(overflow)
	copy(c.buf, c.buf[overflow:])
	c.buf = c.buf[:len(c.buf)-overflow]
	c.buf = append(c.buf, p...)
	return n, nil
}

func (c *cappedBuffer) String() string {
	if c.truncated == 0 {
		return string(c.buf)
	}
	prefix := fmt.Sprintf("[... truncated %d bytes ...]\n", c.truncated)
	budget := c.limit - len(prefix)
	if budget <= 0 {
		return prefix
	}
	if len(c.buf) > budget {
		return prefix + string(c.buf[len(c.buf)-budget:])
	}
	return prefix + string(c.buf)
}

func capOutput(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	prefix := fmt.Sprintf("[... truncated %d bytes ...]\n", len(s)-maxOutputBytes)
	budget := maxOutputBytes - len(prefix)
	if budget < 0 {
		budget = 0
	}
	return prefix + s[len(s)-budget:]
}

func executeSingleGate(ctx context.Context, repoDir string, g GateDefinition, env []string) GateExecutionResult {
	res := GateExecutionResult{
		Gate:    g.Gate,
		Command: g.Command,
	}

	stdout := &cappedBuffer{limit: maxOutputBytes}
	stderr := &cappedBuffer{limit: maxOutputBytes}
	opt := procrun.Options{
		Dir:    repoDir,
		Env:    env,
		Stdout: stdout,
		Stderr: stderr,
	}

	pRes, err := procrun.Run(ctx, opt, procrun.NewShellProgram(), "-c", g.Command)
	res.DurationMs = pRes.Duration.Milliseconds()
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	res.ExitCode = pRes.ExitCode

	if err == nil {
		res.Passed = true
		return res
	}

	res.Passed = false
	return res
}

func hashFileEntryFramed(h io.Writer, rel string, mode os.FileMode, data []byte) {
	fmt.Fprintf(h, "F\x00len:%d\x00path:%s\x00mode:%o\x00size:%d\x00data:", len(rel), rel, mode.Perm(), len(data))
	h.Write(data)
	h.Write([]byte("\x00"))
}

// HashFileEntryFramed writes a framed entry for a single file into h.
func HashFileEntryFramed(h io.Writer, rel string, mode os.FileMode, data []byte) {
	hashFileEntryFramed(h, rel, mode, data)
}

func hashSingleFile(h io.Writer, dir, p string) error {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return fmt.Errorf("rel path failed: %w", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("stat failed: %w", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("read failed: %w", err)
	}
	hashFileEntryFramed(h, rel, info.Mode(), data)
	return nil
}

func collectRegularFiles(dir string) ([]string, error) {
	var paths []string
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() && (fi.Name() == ".git" || fi.Name() == ".cache") {
			return filepath.SkipDir
		}
		if fi.Mode().IsRegular() {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk directory for digest failed: %w", err)
	}
	sort.Strings(paths)
	return paths, nil
}

func computeDirectoryDigest(dir string) (string, error) {
	paths, err := collectRegularFiles(dir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, p := range paths {
		if err := hashSingleFile(h, dir, p); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeDirectoryDigest computes a collision-free framed directory digest over dir.
func ComputeDirectoryDigest(dir string) (string, error) {
	return computeDirectoryDigest(dir)
}

func collectDefinitionFiles(dir string, defPaths []string) []string {
	var files []string
	for _, p := range defPaths {
		fullPath := filepath.Join(dir, p)
		info, err := os.Lstat(fullPath)
		if err != nil {
			continue
		}
		if info.IsDir() {
			if regular, err := collectRegularFiles(fullPath); err == nil {
				files = append(files, regular...)
			}
		} else if info.Mode().IsRegular() {
			files = append(files, fullPath)
		}
	}
	sort.Strings(files)
	return files
}

// ComputeDefinitionDigest computes a collision-free framed digest over specified definition files in dir.
func ComputeDefinitionDigest(dir string, defPaths []string) (string, error) {
	files := collectDefinitionFiles(dir, defPaths)
	h := sha256.New()
	for _, f := range files {
		if err := hashSingleFile(h, dir, f); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
