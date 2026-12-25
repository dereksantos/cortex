package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dereksantos/cortex/internal/tools"
	"github.com/dereksantos/cortex/pkg/llm"
)

func jobSession(cfg *Config) *CortexSession {
	return &CortexSession{quiet: true, Config: cfg, Window: 100_000, Request: &AgentRequest{
		Model: "coder-m", BaseURL: "http://fleet", APIKey: "coder-key", Temperature: 0.3, Timeout: 90 * time.Second,
		Effort: llm.Effort{Level: llm.EffortHigh},
	}}
}

var allJobs = []string{roleStudy, "agent", roleLearn, roleLearnUser, jobSummarizer, jobShellRisk}

// TestEveryJobFollowsTheCoder: with only a code model configured, every helper
// lands on it, and keeps landing on it after /model.
func TestEveryJobFollowsTheCoder(t *testing.T) {
	cs := jobSession(&Config{})
	for _, model := range []string{"coder-m", "north"} {
		cs.Request.Model = model
		for _, job := range allJobs {
			b := cs.bindingFor(job)
			if b.Model != model || b.Endpoint != "http://fleet" || b.Key != "coder-key" || b.Timeout != 90*time.Second || b.Window != 100_000 {
				t.Errorf("%s on %s: binding = %+v", job, model, b)
			}
		}
		for _, sa := range []tools.Subagent{tools.Study, tools.Agent, tools.Learn, tools.LearnUser} {
			req := cs.subagentRequest(cs.configuredProfile(sa), "seed")
			if req.Model != model || req.BaseURL != "http://fleet" || req.APIKey != "coder-key" || req.Effort.Level != llm.EffortHigh {
				t.Errorf("%s request = %s @ %s effort=%v", sa.Name, req.Model, req.BaseURL, req.Effort)
			}
		}
	}
}

func TestJobModelPins(t *testing.T) {
	cs := jobSession(&Config{Subagents: SubagentsConfig{
		Study:     SubagentProfileConfig{Model: "tiny"},
		ShellRisk: ModelJobConfig{Model: "judge"},
	}})
	cs.Fleet = Fleet{"judge": {MaxInput: 4096}}
	want := map[string]string{roleStudy: "tiny", jobShellRisk: "judge"}
	for _, job := range allJobs {
		w := want[job]
		if w == "" {
			w = "coder-m"
		}
		if got := cs.bindingFor(job); got.Model != w || got.Endpoint != "http://fleet" {
			t.Errorf("%s: %+v, want model %s on the coder's backend", job, got, w)
		}
	}
	if got := cs.bindingFor(jobShellRisk).Window; got != 4096 {
		t.Errorf("a pinned model should use its own window, got %d", got)
	}
}

// TestLegacyStudyBlockStillBinds: an existing config keeps its five shared jobs
// on models.study, never the agent, and a per-job pin beats it.
func TestLegacyStudyBlockStillBinds(t *testing.T) {
	cs := jobSession(&Config{Subagents: SubagentsConfig{Learn: SubagentProfileConfig{Model: "learner"}}})
	cs.Study = ModelSpec{Model: "old-study", Endpoint: "http://other", Window: 9000}
	for _, job := range sharedStudyJobs {
		want, at := "old-study", "http://other"
		if job == roleLearn {
			want, at = "learner", "http://fleet"
		}
		if got := cs.bindingFor(job); got.Model != want || got.Endpoint != at {
			t.Errorf("%s: %s @ %s, want %s @ %s", job, got.Model, got.Endpoint, want, at)
		}
	}
	if got := cs.bindingFor("agent").Model; got != "coder-m" {
		t.Errorf("agent never used models.study, got %q", got)
	}
	req := cs.subagentRequest(cs.configuredProfile(tools.Study), "seed")
	if req.Model != "old-study" || req.BaseURL != "http://other" {
		t.Errorf("study request = %s @ %s", req.Model, req.BaseURL)
	}
	if req.APIKey == "coder-key" {
		t.Error("the coder's key must not be sent to the legacy study endpoint")
	}
}

func TestSubagentThinkingSetting(t *testing.T) {
	cs := jobSession(&Config{Subagents: SubagentsConfig{Study: SubagentProfileConfig{Thinking: llm.Effort{Level: llm.EffortOff}}}})
	off := cs.subagentRequest(tools.Study, "s")
	if off.ChatTemplateKwargs["enable_thinking"] != false {
		t.Errorf("study kwargs = %v, want thinking off", off.ChatTemplateKwargs)
	}
	if other := cs.subagentRequest(tools.Learn, "s"); other.Effort.Level != llm.EffortHigh {
		t.Errorf("learn should keep the coder's effort, got %v", other.Effort)
	}
}

func TestStudyDeprecationWarning(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"with a model", `{"models":{"study":{"model":"y"}}}`, "models.study is deprecated"},
		{"without one", `{"models":{"study":{"window":4096}}}`, "names no model"},
		{"absent", `{"models":{"code":{"model":"x"}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := captureStderr(t, func() { loadMergedConfig(path, "") })
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) || strings.Count(got, "\n") > 1 {
				t.Errorf("stderr = %q, want one line containing %q", got, tc.want)
			}
		})
	}
}

func TestDescribeBindings(t *testing.T) {
	cs := jobSession(&Config{})
	if got, want := cs.describeBindings(), "code: coder-m @ http://fleet\nsubagents and helpers run on the code model"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	cs.Config.Subagents.Study.Model, cs.Config.Subagents.Learn.Model = "tiny", "tiny"
	if got, want := cs.describeBindings(), "code: coder-m @ http://fleet\nstudy, learn: tiny @ http://fleet"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestModelCommandShowsNoStudyRole(t *testing.T) {
	if got := strings.Join(modelRoles(&Config{}), ","); got != "code" {
		t.Errorf("roles = %q, want only code", got)
	}
	cfg := &Config{Models: map[string]ModelSpec{roleStudy: {Model: "y"}}, Subagents: SubagentsConfig{ShellRisk: ModelJobConfig{Model: "judge"}}}
	if got := strings.Join(modelRoles(cfg), ","); got != "code,study,subagents.shell_risk" {
		t.Errorf("roles = %q", got)
	}
}

func TestSharedSwapGroupWarning(t *testing.T) {
	fleet := Fleet{"coder-m": {SwapGroup: "gpu"}, "tiny": {SwapGroup: "gpu"}, "npu": {}}
	code := ModelSpec{Model: "coder-m"}
	warn := func(cfg *Config, study ModelSpec) string {
		var b bytes.Buffer
		warnSharedSwapGroup(&b, cfg, fleet, code, study)
		return b.String()
	}
	if got := warn(&Config{}, ModelSpec{}); got != "" {
		t.Errorf("jobs on the code model can't evict it: %q", got)
	}
	if got := warn(&Config{Subagents: SubagentsConfig{Study: SubagentProfileConfig{Model: "tiny"}, Learn: SubagentProfileConfig{Model: "npu"}}}, ModelSpec{}); !strings.Contains(got, "study (tiny)") || strings.Contains(got, "npu") {
		t.Errorf("warning = %q, want only the pin that shares the slot", got)
	}
	if got := warn(&Config{}, ModelSpec{Model: "tiny"}); !strings.Contains(got, "shell_risk (tiny)") {
		t.Errorf("legacy study in the coder's slot should still warn, got %q", got)
	}
}
