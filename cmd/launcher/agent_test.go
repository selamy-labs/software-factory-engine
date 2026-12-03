package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestAgentVariant(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"openrouter/google/gemini-3.8-flash", "high"},
		{"google/gemini-3.8-flash", "high"},
		{"gemini-3.8-flash", "high"},
		{"openrouter/google/gemini-3.8-flash:thinking", "high"},
		{"  openrouter/google/gemini-3.8-flash  ", "high"},
		{"openrouter/test-model", ""},
		{"anthropic/claude-sonnet-4-6", ""},
		{"", ""},
	}
	for _, tc := range cases {
		got := agentVariant(tc.model)
		if got != tc.want {
			t.Errorf("agentVariant(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func hasArgPair(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}

func readAgentConfigVariant(t *testing.T, path string) string {
	t.Helper()
	cfgBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected opencode.json at %s: %v", path, err)
	}
	var cfg struct {
		Agent struct {
			Build struct {
				Variant string `json:"variant"`
			} `json:"build"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		t.Fatalf("failed to unmarshal opencode.json: %v", err)
	}
	return cfg.Agent.Build.Variant
}

func TestInvokeAgent_OpenRouterGeminiFlashPassesVariantHigh(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	h.req.Policy.AgentModel = "openrouter/google/gemini-3.8-flash"
	h.render()

	argsRecord := filepath.Join(t.TempDir(), "args")
	configRecord := filepath.Join(t.TempDir(), "config_seen")
	h.deps.OpenCode = fakeTool(t, "opencode", `
printf '%s\n' "$@" > `+argsRecord+`
if [ -f "$HOME/.config/opencode/opencode.json" ]; then
	cat "$HOME/.config/opencode/opencode.json" > `+configRecord+`
fi
git commit --allow-empty -m "agent commit

Software-Factory-Item: `+itemName+`
Software-Factory-Attempt: 2
Co-authored-by: `+coAuthor+`"
`)

	// Act
	code := h.run()

	// Assert
	if code != ExitOK {
		t.Fatalf("expected ExitOK, got %d; stderr: %s", code, h.err.String())
	}
	argsBytes, err := os.ReadFile(argsRecord)
	if err != nil {
		t.Fatalf("failed to read recorded args: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	if !hasArgPair(args, "--model", "openrouter/google/gemini-3.8-flash") {
		t.Fatalf("expected --model openrouter/google/gemini-3.8-flash in args: %v", args)
	}
	if !hasArgPair(args, "--variant", "high") {
		t.Fatalf("expected --variant high in args: %v", args)
	}
	if len(args) < 2 || args[len(args)-2] != "--" || args[len(args)-1] != agentInstructions {
		t.Fatalf("expected trailing -- and prompt message, got: %v", args)
	}
	if v := readAgentConfigVariant(t, configRecord); v != "high" {
		t.Fatalf("expected variant high in config, got %q", v)
	}
}

func TestInvokeAgent_DefaultModelOmitsVariant(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	h.req.Policy.AgentModel = "openrouter/test-model"
	h.render()

	argsRecord := filepath.Join(t.TempDir(), "args")
	configRecord := filepath.Join(t.TempDir(), "config_seen")
	h.deps.OpenCode = fakeTool(t, "opencode", `
printf '%s\n' "$@" > `+argsRecord+`
if [ -f "$HOME/.config/opencode/opencode.json" ]; then
	touch `+configRecord+`
fi
git commit --allow-empty -m "agent commit

Software-Factory-Item: `+itemName+`
Software-Factory-Attempt: 2
Co-authored-by: `+coAuthor+`"
`)

	// Act
	code := h.run()

	// Assert
	if code != ExitOK {
		t.Fatalf("expected ExitOK, got %d; stderr: %s", code, h.err.String())
	}
	argsBytes, err := os.ReadFile(argsRecord)
	if err != nil {
		t.Fatalf("failed to read recorded args: %v", err)
	}
	if strings.Contains(string(argsBytes), "--variant") {
		t.Fatalf("expected no --variant in args for default model: %s", string(argsBytes))
	}
	if _, err := os.Stat(configRecord); !os.IsNotExist(err) {
		t.Fatalf("expected no opencode.json for default model")
	}
}

func findRunfileBinary(envVar string) string {
	rel := os.Getenv(envVar)
	if rel == "" {
		return ""
	}
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append(candidates,
			filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel),
			filepath.Join(dir, rel),
			filepath.Join(dir, "_main", rel),
		)
	}
	for _, c := range candidates {
		if p, err := filepath.Abs(c); err == nil {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	return ""
}

func TestOpenCodeBinary_VariantSupportedInPinnedVersion(t *testing.T) {
	bin := findRunfileBinary("OPENCODE")
	if bin == "" {
		t.Skip("OPENCODE not set or binary not found in runfiles")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := procrun.CombinedOutput(ctx, procrun.Options{}, procrun.NewOpenCodeProgram(bin), "run", "--help")
	if err != nil {
		t.Fatalf("failed to run opencode run --help: %v; output: %s", err, string(out))
	}
	output := string(out)
	if !strings.Contains(output, "--variant") {
		t.Fatalf("pinned opencode binary does not document --variant in run --help: %s", output)
	}
	if !strings.Contains(output, "reasoning effort") {
		t.Fatalf("pinned opencode binary does not document reasoning effort for --variant: %s", output)
	}
}

type recordedOpenRouterReq struct {
	auth string
	body string
}

func startOpenRouterSSEStub(t *testing.T) (*httptest.Server, func() []recordedOpenRouterReq) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedOpenRouterReq
	const sse = "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedOpenRouterReq{auth: r.Header.Get("Authorization"), body: string(raw)})
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedOpenRouterReq {
		mu.Lock()
		defer mu.Unlock()
		out := make([]recordedOpenRouterReq, len(reqs))
		copy(out, reqs)
		return out
	}
}

func setupOpenCodeRealFixture(t *testing.T, baseURL string) (workdir, clone, taskPath, feedbackPath string, env []string) {
	t.Helper()
	workdir = t.TempDir()
	home := filepath.Join(workdir, "home")
	cache := filepath.Join(workdir, "cache")
	tmpDir := filepath.Join(workdir, "tmp")
	cfgDir := filepath.Join(home, ".config", "opencode")
	clone = filepath.Join(workdir, "work")
	for _, d := range []string{cfgDir, cache, tmpDir, clone} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (fixture.Git{Dir: clone}).Run(context.Background(), "init", "--quiet", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	taskPath = filepath.Join(workdir, "task.md")
	feedbackPath = filepath.Join(workdir, "feedback.json")
	if err := os.WriteFile(taskPath, []byte("# Factory task\nHello from task.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(feedbackPath, []byte("[{\"message\":\"Factory feedback fixture\"}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"openrouter": map[string]any{"options": map[string]any{"baseURL": baseURL + "/api/v1"}},
		},
		"agent": map[string]any{"build": map[string]any{"variant": "high"}},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	env = []string{
		"HOME=" + home, "XDG_CACHE_HOME=" + cache, "TMPDIR=" + tmpDir,
		// Match headless worker execution without consuming host watcher slots.
		"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER=1",
		"PATH=/usr/local/bin:/usr/bin:/bin", "LC_ALL=C", "GIT_TERMINAL_PROMPT=0",
		agentKeyVariable + "=" + childKey,
		"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost",
	}
	return workdir, clone, taskPath, feedbackPath, env
}

func hasRecordedBuildRequest(reqs []recordedOpenRouterReq, wantAuth string) bool {
	found := false
	for _, req := range reqs {
		if req.auth != wantAuth {
			return false
		}
		found = matchesBuildRequest(req.body) || found
	}
	return found
}

func matchesBuildRequest(body string) bool {
	var payload struct {
		Model     string
		Reasoning struct{ Effort string }
		Messages  []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return false
	}
	var userTexts []string
	for _, message := range payload.Messages {
		if message.Role == "user" {
			userTexts = append(userTexts, openRouterMessageText(message.Content))
		}
	}
	text := strings.Join(userTexts, "\n")
	return payload.Model == "google/gemini-3.8-flash" && payload.Reasoning.Effort == "high" &&
		strings.Contains(text, "Hello from task.md") && strings.Contains(text, "Factory feedback fixture") &&
		strings.Contains(text, agentInstructions)
}

func openRouterMessageText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct{ Text string }
	if json.Unmarshal(content, &parts) != nil {
		return ""
	}
	var texts []string
	for _, part := range parts {
		texts = append(texts, part.Text)
	}
	return strings.Join(texts, "\n")
}

func TestRecordedBuildRequestRequiresPromptFeedbackAndEveryAuthorization(t *testing.T) {
	complete := "Hello from task.md\nFactory feedback fixture\n" + agentInstructions
	cases := []struct {
		name         string
		content      any
		role         string
		trailingAuth string
		want         bool
	}{
		{name: "string content", content: complete, role: "user", want: true},
		{name: "text parts", content: []map[string]string{{"type": "text", "text": complete}}, role: "user", want: true},
		{name: "missing prompt", content: "Hello from task.md\nFactory feedback fixture", role: "user"},
		{name: "missing feedback", content: "Hello from task.md\n" + agentInstructions, role: "user"},
		{name: "assistant content is not user input", content: complete, role: "assistant"},
		{name: "later request has wrong authorization", content: complete, role: "user", trailingAuth: "Bearer wrong"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			body, err := json.Marshal(map[string]any{
				"model": "google/gemini-3.8-flash", "reasoning": map[string]string{"effort": "high"},
				"messages": []map[string]any{{"role": tc.role, "content": tc.content}},
			})
			if err != nil {
				t.Fatal(err)
			}
			reqs := []recordedOpenRouterReq{{auth: "Bearer " + childKey, body: string(body)}}
			if tc.trailingAuth != "" {
				reqs = append(reqs, recordedOpenRouterReq{auth: tc.trailingAuth, body: string(body)})
			}

			// Act
			got := hasRecordedBuildRequest(reqs, "Bearer "+childKey)

			// Assert
			if got != tc.want {
				t.Fatalf("request accepted = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestOpenCodeBinary_RunArgsWithAttachedFilesAndMessage(t *testing.T) {
	bin := findRunfileBinary("OPENCODE")
	if bin == "" {
		t.Fatal("OPENCODE binary not found in runfiles")
	}

	t.Run("opencodeRunArgs_succeeds_against_local_stub", func(t *testing.T) {
		// Arrange
		srv, getReqs := startOpenRouterSSEStub(t)
		workdir, clone, taskPath, feedbackPath, env := setupOpenCodeRealFixture(t, srv.URL)
		args := opencodeRunArgs(clone, "openrouter/google/gemini-3.8-flash", []string{taskPath, feedbackPath}, agentInstructions)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Act
		out, err := procrun.CombinedOutput(ctx, procrun.Options{Dir: workdir, Env: env}, procrun.NewOpenCodeProgram(bin), args...)

		// Assert
		if err != nil {
			t.Fatalf("opencode run failed with opencodeRunArgs: %v; output: %s", err, string(out))
		}
		reqs := getReqs()
		if len(reqs) == 0 {
			t.Fatalf("expected >= 1 OpenRouter HTTP request, got 0; output: %s", string(out))
		}
		if !hasRecordedBuildRequest(reqs, "Bearer "+childKey) {
			t.Fatalf("expected bearer auth, gemini-3.8-flash, effort=high, task, feedback, and exact prompt in %+v", reqs)
		}
	})

	t.Run("without_double_dash_swallows_message_into_file_flag", func(t *testing.T) {
		// Arrange
		srv, getReqs := startOpenRouterSSEStub(t)
		workdir, clone, taskPath, feedbackPath, env := setupOpenCodeRealFixture(t, srv.URL)
		badArgs := []string{"run", "--dir", clone, "--format", "json", "--auto", "--model", "openrouter/google/gemini-3.8-flash", "--variant", "high"}
		badArgs = append(badArgs, agentFileArgs([]string{taskPath, feedbackPath})...)
		badArgs = append(badArgs, agentInstructions)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Act
		out, err := procrun.CombinedOutput(ctx, procrun.Options{Dir: workdir, Env: env}, procrun.NewOpenCodeProgram(bin), badArgs...)

		// Assert
		if err == nil || !strings.Contains(string(out), "File not found: "+agentInstructions) {
			t.Fatalf("expected swallowed prompt to be the missing file, got err=%v output=%s", err, string(out))
		}
		if reqs := getReqs(); len(reqs) != 0 {
			t.Fatalf("expected argument parsing to fail before a model request, got %+v", reqs)
		}
	})
}
