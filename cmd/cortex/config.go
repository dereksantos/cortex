package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dereksantos/cortex/internal/agent"
	"github.com/dereksantos/cortex/internal/loops"
	"github.com/dereksantos/cortex/internal/projectcmd"
	"github.com/dereksantos/cortex/internal/shellrisk"
	"github.com/dereksantos/cortex/internal/tools"
	"github.com/dereksantos/cortex/internal/userhome"
	"github.com/dereksantos/cortex/pkg/llm"
)

// defaultEndpoint is a NEUTRAL local fallback — the conventional LiteLLM port.
const defaultEndpoint = "http://localhost:4000"

const defaultTemperature = 1.0

// Model roles. code (the agent) is the one role a user configures. Every
// other job — the subagents, the summarizer, the shell-risk classifier — runs
// on the coder's live model unless subagents.<name>.model says otherwise
// (model_jobs.go). roleStudy survives as the deprecated models.study block,
// which still binds the five jobs that used to share it, and as the study
// subagent's name. embed stays parsed-but-reserved for a future semantic
// memory_search: CortexSession.resolveEmbedder is the one
// resolveBinding(roleEmbed, ...) call site outside this file, and nothing
// calls it yet — memory_search is text-based today.
//
// hard-code/reason/fast/rerank/tools were audited 2026-07-18
// (docs/completion-roadmap.md E1: role collapse) and found dead — no
// resolveBinding call site anywhere outside rolePolicies/tests — and were
// removed from the configurable surface. An old config.json with one of
// those keys under "models" still loads without error; warnUnknownRoles
// prints a one-line stderr warning naming it, and the key is otherwise
// inert (never visited by resolveBinding/selectModel, which only iterate
// or accept keys present in rolePolicies).
const (
	roleCode  = "code"
	roleStudy = "study"
	roleEmbed = "embed"
	// roleLearn is NOT a models.<role> binding — there is no models.learn
	// config surface, and it is deliberately absent from rolePolicies below.
	// It names the Learn subagent (internal/tools.Learn,
	// docs/learning-loop.md), so subagents.learn resolves independently of
	// subagents.study. Mirrors tools.Learn.Role's literal "learn" string the
	// same way roleStudy mirrors tools.FunctionStudy.
	roleLearn = "learn"
	// roleLearnUser is LearnUser's role constant (docs/cross-source-learning.md
	// piece 1's promotion half, cmd/cortex/learn_user.go) — the machine-wide
	// cross-project promotion pass, mirroring roleLearn exactly: not a
	// models.<role> binding, just the name subagents.learn_user resolves by.
	roleLearnUser = "learn_user"
)

type rolePolicy struct {
	tag                string
	preferExperimental bool
	preferSwapFree     bool
	// effort is the role's default reasoning-effort intent
	// (docs/thinking-models.md §1); the zero value (llm.EffortUnset) means
	// "no policy opinion" — resolveBinding leaves the binding at whatever a
	// config override or applyFleet degradation settles on.
	effort llm.Effort
}

var rolePolicies = map[string]rolePolicy{
	roleCode:  {tag: "coder", effort: llm.Effort{Level: llm.EffortOn}},
	roleStudy: {tag: "reasoner", preferSwapFree: true, effort: llm.Effort{Level: llm.EffortOn}},
	roleEmbed: {tag: "embedder"},
}

// warnUnknownRoles prints a single stderr warning naming any models.<role>
// keys in cfg that the live config surface no longer reads (E1's role
// collapse — see the roleCode/roleStudy/roleEmbed doc comment above).
// Back-compat: this never errors, and cfg itself is left untouched — an
// unknown role simply sits inert in cfg.Models, unreachable from
// resolveBinding/selectModel (both keyed off rolePolicies). source names
// the config file the warning came from, for an operator with both a user
// and a project config to know which one to edit.
func warnUnknownRoles(cfg *Config, source string) {
	if cfg == nil || len(cfg.Models) == 0 {
		return
	}
	if m, ok := cfg.Models[roleStudy]; ok {
		if m.Model != "" {
			fmt.Fprintf(os.Stderr, "cortex: %s: models.study is deprecated; it still sets the model for %s. Use subagents.<name>.model, or remove it to run them on the code model\n",
				source, strings.Join(sharedStudyJobs, ", "))
		} else {
			fmt.Fprintf(os.Stderr, "cortex: %s: ignoring models.study: it names no model, and the study role is retired\n", source)
		}
	}
	var unknown []string
	for role := range cfg.Models {
		if !knownRole(role) {
			unknown = append(unknown, role)
		}
	}
	if len(unknown) == 0 {
		return
	}
	sort.Strings(unknown)
	fmt.Fprintf(os.Stderr, "cortex: %s: ignoring unknown config role(s) %s; the live role is code (embed reserved)\n",
		source, strings.Join(unknown, ", "))
}

func selectModel(fleet Fleet, role string) string {
	pol, ok := rolePolicies[role]
	if !ok {
		return ""
	}
	best, bestScore := "", -1
	for name, info := range fleet {
		if info.Role != pol.tag {
			continue
		}
		score := 0
		if info.Experimental == pol.preferExperimental {
			score += 2
		}
		if pol.preferSwapFree && info.SwapGroup == "" {
			score++
		}
		if score > bestScore || (score == bestScore && (best == "" || name < best)) {
			best, bestScore = name, score
		}
	}
	return best
}

const fallbackWindow = 32768

// ModelSpec is one role's binding: where to send, which model, and context size.
type ModelSpec struct {
	Endpoint    string   `json:"endpoint"`
	Model       string   `json:"model"`
	Window      int      `json:"window"`
	MaxTokens   int      `json:"max_tokens"`
	Temperature *float64 `json:"temperature"`
	KeyEnv      string   `json:"key_env"`
	KeyService  string   `json:"key_service"`
	// Thinking is the resolved reasoning-effort intent for this binding
	// (docs/thinking-models.md §1). JSON-compatible with the legacy bool
	// (false→off, true→on), a level string ("off"/"on"/"low"/"medium"/
	// "high"), or {"budget": N} — see llm.Effort's UnmarshalJSON. The zero
	// value means "unset" (JSON key absent).
	Thinking llm.Effort `json:"thinking"`

	// Vision declares that this role's model accepts image content parts
	// (issue #216's vision gate). Explicit config always wins; when unset
	// on an OpenRouter backend the live catalog's declared input
	// modalities decide (stampCatalogVision, fed by the startup
	// ListModels the preflight already makes), falling back to the
	// model id's capability tags (llm.InferCapabilities / CapVision)
	// when the catalog could not be fetched; anywhere else unset means
	// false — the gate refuses images with a clear error naming the
	// model rather than silently dropping them.
	Vision *bool `json:"vision,omitempty"`

	// RequestTimeoutSec / MaxSendAttempts / RetryBackoffMs are the P1 timeout-
	// unification config surface (docs/configuration.md): per-role overrides
	// for the transport knobs that used to be hardcoded (cmd/cortex's
	// requestTimeout/maxSendAttempts/retryBackoff, pkg/llm's
	// defaultCompatTimeoutSec). 0 means "not set" — same unset-sentinel
	// convention as MaxTokens/Window above, so an absent or explicit-0 key
	// both fall through to the next tier (env, then the historical default).
	// The coder's live request stamps these from the code role, and every
	// job that runs on the coder's binding inherits them with it.
	RequestTimeoutSec int `json:"request_timeout_sec,omitempty"`
	MaxSendAttempts   int `json:"max_send_attempts,omitempty"`
	RetryBackoffMs    int `json:"retry_backoff_ms,omitempty"`
}

// timeout resolves this spec's per-request HTTP timeout: an explicit
// request_timeout_sec wins, then CORTEX_COMPAT_TIMEOUT_SEC (the existing env
// knob pkg/llm's compat client already honored — P1 unifies cmd/cortex's
// transport path onto the same env override), then def (the caller's
// path-specific historical default). See resolveTimeout below — this method
// is the single place that precedence is encoded, called from every
// timeout-consuming call site so they can't drift apart.
func (s ModelSpec) timeout(def time.Duration) time.Duration {
	if s.RequestTimeoutSec > 0 {
		return time.Duration(s.RequestTimeoutSec) * time.Second
	}
	if v := strings.TrimSpace(os.Getenv("CORTEX_COMPAT_TIMEOUT_SEC")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return def
}

func (s ModelSpec) maxAttempts(def int) int {
	if s.MaxSendAttempts > 0 {
		return s.MaxSendAttempts
	}
	return def
}

func (s ModelSpec) backoff(def time.Duration) time.Duration {
	if s.RetryBackoffMs > 0 {
		return time.Duration(s.RetryBackoffMs) * time.Millisecond
	}
	return def
}

func (s ModelSpec) maxOut(def int) int {
	if s.MaxTokens > 0 {
		return s.MaxTokens
	}
	return def
}

func (s ModelSpec) temperature(def float64) float64 {
	if s.Temperature != nil {
		return *s.Temperature
	}
	return def
}

// TemplateKwargs translates m.Thinking to the chat_template_kwargs dialect
// (llama.cpp/LiteLLM — docs/thinking-models.md §2). Routed through
// llm.Translate so this and the OpenRouter dialect (Reasoning, below) share
// one translation function.
func (m ModelSpec) TemplateKwargs() map[string]any {
	kwargs, _ := llm.Translate(llm.DialectTemplateKwargs, m.Thinking)
	return kwargs
}

// Reasoning translates m.Thinking to OpenRouter's request-body `reasoning`
// dialect (docs/thinking-models.md §2). nil when there's nothing to say
// (unset or "on" — model default).
func (m ModelSpec) Reasoning() *llm.Reasoning {
	_, reasoning := llm.Translate(llm.DialectOpenRouter, m.Thinking)
	return reasoning
}

// thinkingLabel resolves a request's chat_template_kwargs into the
// eval-telemetry "thinking" attribution: "off" when enable_thinking is
// explicitly suppressed (ModelSpec.Thinking == false, via TemplateKwargs
// above), "on" otherwise — either the model always reasons, or thinking is
// left at its default. Takes the built kwargs map (not the spec) so it works
// uniformly for both a live ModelSpec and a request inherited/overridden
// elsewhere (subagentRequest).
func thinkingLabel(kwargs map[string]any) string {
	if v, ok := kwargs["enable_thinking"]; ok {
		if b, ok2 := v.(bool); ok2 && !b {
			return "off"
		}
	}
	return "on"
}

type ModelInfo struct {
	MaxInput int
	Role     string
	Silicon  string
	Thinking bool
	// ThinkingMode is the fleet's optional "none"|"hybrid"|"levels"|"always"
	// descriptor (docs/thinking-models.md §2) — omitempty so the JSON shape
	// is unchanged for every fleet response that doesn't send it (kept
	// empty; thinkingMode() derives it from the legacy Thinking bool).
	ThinkingMode string `json:",omitempty"`
	SwapGroup    string
	AlwaysWarm   bool
	Experimental bool
	// Vision is the router's statement on image input; nil = not stated.
	Vision *bool `json:",omitempty"`
}

// thinkingMode resolves the model's effective thinking_mode: the fleet's
// explicit value when it sent one, else derived from the legacy Thinking
// bool (true→hybrid, false→none) — so a /model/info response that only ever
// sends `"thinking": true/false` (today's shape) still degrades correctly.
func (info ModelInfo) thinkingMode() string {
	if info.ThinkingMode != "" {
		return info.ThinkingMode
	}
	if info.Thinking {
		return "hybrid"
	}
	return "none"
}

type Fleet map[string]ModelInfo

// defaultFleetDiscoveryTimeout is the immutable historical default —
// referenced ONLY by Config.fleetDiscoveryTimeout()'s fallback, never
// reassigned, so that resolver keeps returning the true zero-config value
// even after fleetDiscoveryTimeout (below) has been overridden by an
// earlier session in the same process (tests construct many sessions/
// configs per binary; a resolver that fell back to the mutable var would
// leak one test's override into the next test's "zero config" expectation).
const defaultFleetDiscoveryTimeout = 4 * time.Second

// fleetDiscoveryTimeout is the LIVE value discoverFleet's internal
// context.WithTimeout uses. NewCortexSession and runModelCLI set it once
// from network.fleet_discovery_timeout_sec (via the resolver above); unset,
// it stays defaultFleetDiscoveryTimeout.
var fleetDiscoveryTimeout = defaultFleetDiscoveryTimeout

// key is the backend's bearer token (Config.backendKey); LiteLLM has
// required one on /model/info since the proxy gained a master key, and an
// unauthenticated probe comes back 401/500, which read as "no fleet".
// Empty sends no Authorization header (tests, keyless proxies).
func discoverFleet(ctx context.Context, endpoint, key string) Fleet {
	ctx, cancel := context.WithTimeout(ctx, fleetDiscoveryTimeout)
	defer cancel()
	url := strings.TrimRight(endpoint, "/") + "/model/info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Data []struct {
			ModelName string `json:"model_name"`
			ModelInfo struct {
				MaxInputTokens int    `json:"max_input_tokens"`
				Role           string `json:"role"`
				Silicon        string `json:"silicon"`
				Thinking       bool   `json:"thinking"`
				// ThinkingMode is the optional "none"|"hybrid"|"levels"|
				// "always" descriptor (docs/thinking-models.md §2); a fleet
				// that only sends the legacy bool leaves this empty and
				// ModelInfo.thinkingMode() derives it (true→hybrid).
				ThinkingMode string `json:"thinking_mode"`
				SwapGroup    string `json:"swap_group"`
				AlwaysWarm   bool   `json:"always_warm"`
				Experimental bool   `json:"experimental"`
				// LiteLLM's field name; null or absent means "not stated".
				SupportsVision *bool `json:"supports_vision"`
			} `json:"model_info"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || len(body.Data) == 0 {
		return nil
	}
	f := make(Fleet, len(body.Data))
	for _, m := range body.Data {
		f[m.ModelName] = ModelInfo{
			MaxInput:     m.ModelInfo.MaxInputTokens,
			Role:         m.ModelInfo.Role,
			Silicon:      m.ModelInfo.Silicon,
			Thinking:     m.ModelInfo.Thinking,
			ThinkingMode: m.ModelInfo.ThinkingMode,
			SwapGroup:    m.ModelInfo.SwapGroup,
			AlwaysWarm:   m.ModelInfo.AlwaysWarm,
			Experimental: m.ModelInfo.Experimental,
			Vision:       m.ModelInfo.SupportsVision,
		}
	}
	return f
}

// VisionEnabled resolves this binding's vision verdict (issue #216): the
// verdict stamped on the spec — by explicit `models.<role>.vision`, by
// applyCatalogVision from the live catalog, or by the name heuristic in
// resolveBinding — with a nil verdict meaning "unknown", which resolves
// to false: the gate refuses images rather than silently dropping them.
// It never infers from the model id, so a caller that knows more about
// the target (SetModel on a /model switch) can compose its own
// precedence over it.
func (s ModelSpec) VisionEnabled() bool {
	return s.Vision != nil && *s.Vision
}

// applyCatalogVision stamps binding vision verdicts from the OpenRouter
// catalog's declared input modalities (issue #216) onto every spec at once,
// overwriting whatever verdict the spec carried — which is why the only
// specs it must NOT be handed are the ones config settled explicitly
// (`models.<role>.vision` on a role pinning that spec's model, per
// cfgDeclaresVisionFor): the catalog wins over the name heuristic and over
// any verdict carried over from a model the spec no longer binds, and a
// model it lists as text-only is stamped false on the spot so the heuristic
// can never contradict a statement the catalog made about that id.
//
// An empty catalog means none was fetched (network down, preflight timeout)
// or the backend is not OpenRouter: it is a no-op, which is what keeps the
// name heuristic as the fallback instead of silently asserting "no" for
// every model.
func applyCatalogVision(cfg *Config, catalog []llm.OpenRouterModel, specs ...*ModelSpec) {
	if len(catalog) == 0 {
		return
	}
	byID := make(map[string]bool, len(catalog))
	for _, m := range catalog {
		byID[m.ID] = m.AcceptsImages
	}
	for _, spec := range specs {
		if spec == nil || spec.Model == "" {
			continue
		}
		if cfgDeclaresVisionFor(cfg, "", spec.Model) {
			continue
		}
		// An id the listing contains settles to its declared modalities;
		// an id it doesn't contain settles to false — "not in the served
		// catalog" is no statement of image support, and this is also what
		// re-settles a substituted spec whose new id the listing carries.
		// An unlisted id keeps falling through to the name heuristic in
		// callers that apply it (applyHeuristicVision, visionForModel) only
		// when the whole catalog is absent, which the early return above
		// preserves.
		if _, listed := byID[spec.Model]; !listed {
			continue
		}
		v := byID[spec.Model]
		spec.Vision = &v
	}
}

// cfgDeclaresVisionFor reports whether config explicitly settled the vision
// verdict (`models.<role>.vision`) for a role pinning exactly model. role
// narrows the search to one role; the empty role means "any role", which is
// what applyCatalogVision wants — a spec handed to it carries a model id but
// not the role that configured it, and a flag declared against that pin
// describes the id either way. A model no role configures can have no
// declared verdict.
//
// substituteIfMissing uses the narrowed form (its role is known) to decide
// whether a spec's carried verdict describes the model being replaced.
func cfgDeclaresVisionFor(cfg *Config, role, model string) bool {
	if cfg == nil || model == "" {
		return false
	}
	if role != "" {
		m, ok := cfg.Models[role]
		return ok && m.Model == model && m.Vision != nil
	}
	for _, m := range cfg.Models {
		if m.Model == model && m.Vision != nil {
			return true
		}
	}
	return false
}

// visionForModel resolves the vision verdict (issue #216) for one model id
// on a /model-style switch, in the same precedence resolveBinding uses:
//
//  1. the code role's explicit `models.code.vision`, when the new model IS
//     the role's configured model — the config flag describes that pin, so
//     switching back to it must restore its declared verdict (and its
//     declared "false", just the same);
//  2. the live OpenRouter catalog's declared input modalities, when this
//     process fetched one and lists the id;
//  3. the model id's capability tags, when the backend is OpenRouter and
//     the catalog had nothing to say;
//  4. false otherwise — unknown means the gate refuses images, never
//     silently drops them.
//
// This is the one place that ordering lives, so a /model switch and the
// role-binding path can never disagree. catalog is the session's fetched
// catalog (nil when there isn't one, which simply skips step 2).
func visionForModel(cfg *Config, catalog []llm.OpenRouterModel, model string) bool {
	if cfg == nil || model == "" {
		return false
	}
	if cfgDeclaresVisionFor(cfg, roleCode, model) {
		return *cfg.Models[roleCode].Vision
	}
	if cfg.isOpenRouter() {
		spec := ModelSpec{Model: model}
		applyCatalogVision(cfg, catalog, &spec)
		if spec.Vision != nil {
			return *spec.Vision
		}
		return modelHasVisionTag(model)
	}
	return false
}

// modelHasVisionTag is the name-heuristic fallback of last resort: an id
// whose capability tags (llm.InferCapabilities) include CapVision — a
// `vision`-tagged id, e.g. one containing "vision", "-vl-", or "llava".
func modelHasVisionTag(model string) bool {
	for _, l := range llm.InferCapabilities(model) {
		if l == llm.CapVision {
			return true
		}
	}
	return false
}

// degradeForThinkingMode refuses an effort ask a model's thinking_mode can't
// satisfy (docs/thinking-models.md §2): "none" can't reason at all, so ANY
// ask — including an explicit "off", which would just be a no-op kwarg — is
// dropped to unset; "hybrid" (an on/off toggle, no real levels) degrades a
// level or budget ask to plain "on"; "always" (can never stop reasoning)
// degrades an explicit "off" ask to "on"; "levels" (and any unrecognized
// mode) needs no degradation. EffortOmit (issue #132) passes through in every
// mode: it is the explicit send-nothing state, and the catalog has no reason
// to second-guess a decision to send nothing (its wire translation is
// already nothing).
func degradeForThinkingMode(e llm.Effort, mode string) llm.Effort {
	if e.Level == llm.EffortOmit {
		return e
	}
	switch mode {
	case "none":
		return llm.Effort{}
	case "hybrid":
		if e.Level == llm.EffortLow || e.Level == llm.EffortMedium || e.Level == llm.EffortHigh ||
			(e.Level == llm.EffortUnset && e.Budget > 0) {
			return llm.Effort{Level: llm.EffortOn}
		}
		return e
	case "always":
		if e.Level == llm.EffortOff {
			return llm.Effort{Level: llm.EffortOn}
		}
		return e
	default: // "levels", or an unrecognized mode: no degradation
		return e
	}
}

func applyFleet(spec ModelSpec, fleet Fleet) ModelSpec {
	info, ok := fleet[spec.Model]
	if !ok {
		return spec
	}
	if info.MaxInput > 0 && spec.Window == 0 {
		spec.Window = info.MaxInput
	}
	spec.Thinking = degradeForThinkingMode(spec.Thinking, info.thinkingMode())
	return spec
}

func sharedSwapGroup(fleet Fleet, a, b ModelSpec) string {
	if fleet == nil || a.Model == b.Model {
		return ""
	}
	if g := fleet[a.Model].SwapGroup; g != "" && g == fleet[b.Model].SwapGroup {
		return g
	}
	return ""
}

func keychainKey(service string) string {
	if service == "" {
		return ""
	}
	out, err := exec.Command("security", "find-generic-password", "-s", service, "-w").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func resolveKey(m ModelSpec) string {
	if m.KeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(m.KeyEnv)); v != "" {
			return v
		}
	}
	return keychainKey(m.KeyService)
}

type Backend struct {
	Type       string `json:"type"`
	Endpoint   string `json:"endpoint"`
	KeyEnv     string `json:"key_env"`
	KeyService string `json:"key_service"`
	// Provider is OpenRouter's provider-routing object
	// (`{"order":["novita/fp8"],"allow_fallbacks":false}`), attached to
	// every model request cortex sends — coder, subagents, summarizer, shell
	// classifier — so one session is served by one pinned upstream. Only
	// honored when type is "openrouter"; ignored (never sent) otherwise.
	Provider *llm.ProviderRouting `json:"provider,omitempty"`
	// FleetControl is the base URL of a swap control plane for a fleet whose
	// GPU slots hold one model at a time (e.g. "http://chatterbox:4000",
	// switchboard). When set, /model loads the chosen model there and waits
	// for it with an in-place status line (fleetswap.go), sending the backend
	// key; a refused or failed load puts the previous model back. Unset:
	// /model only renames the request model, as before.
	FleetControl string `json:"fleet_control,omitempty"`
}

type Config struct {
	Backend     Backend              `json:"backend"`
	Models      map[string]ModelSpec `json:"models"`
	Tools       ToolConfig           `json:"tools"`
	Temperature *float64             `json:"temperature"`

	// Subagents configures the subagent profiles and helper model calls:
	// overrides on the built-ins, declared profiles, and per-job model pins
	// (subagent_profiles.go, model_jobs.go; docs/configuration.md).
	Subagents SubagentsConfig `json:"subagents"`

	// Limits, Network, Serve, Repl, and Discord are the remaining slices of
	// the full-configurability surface (docs/configuration.md): every field
	// is optional and 0/nil preserves today's hardcoded value.
	Limits  LimitsConfig  `json:"limits"`
	Network NetworkConfig `json:"network"`
	Serve   ServeConfig   `json:"serve"`
	Repl    ReplConfig    `json:"repl"`
	Discord DiscordConfig `json:"discord"`

	// Prompt customizes the system prompt (docs/configuration.md's
	// `prompt.*` section): File replaces the built-in base prompt
	// (unreadable/empty degrades to the built-in with a stderr warning —
	// see prompt.go's resolvePrompt), Append rides after the base and
	// before any AGENTS.md section.
	Prompt PromptConfig `json:"prompt"`

	// Context configures the two-zone working-set fractions
	// (docs/context-architecture.md's budgets: tail high/low watermark and
	// outline cap, expressed as fractions of the window W). Derek's decision
	// (option 2, 2026-07-19): ONE validated config group — the 0.8
	// compact-trigger threshold (compactThreshold, main.go) stays hardcoded,
	// not part of this surface. See ContextConfig's doc comment for the
	// bit-identical-defaults subtlety and validateContextConfig for the
	// enforced invariants.
	Context ContextConfig `json:"context"`

	// Skills configures Agent Skills discovery (agentskills.io) — coder-only
	// playbooks discovered under .cortex/skills et al and indexed at turn
	// start alongside the memory index (docs/configuration.md's `skills.*`
	// section; see internal/skills and cmd/cortex/skills.go).
	Skills SkillsConfig `json:"skills"`

	// Attribution configures markers for commits and PRs that Cortex
	// authors (docs/configuration.md's `attribution.*` section): a commit
	// trailer, and a PR-body footer the system prompt asks the agent to add.
	Attribution AttributionConfig `json:"attribution"`

	// Project holds project-scoped declarations (issue #129). Commands
	// declares the project's own format/lint/test/build commands and
	// OVERRIDES discovery from manifest files, field by field — see
	// internal/projectcmd.Resolve. A `## Commands` section in the repo's
	// RESOLVED instruction file (AGENTS.md, then CLAUDE.md, then
	// .github/copilot-instructions.md — the same file the system prompt's
	// seed loads, #152) declares the same keys and sits below this one
	// (config beats instruction file beats discovery).
	Project ProjectConfig `json:"project"`

	// Decide configures the parallel shadow decider (docs/decide.md). Parsed
	// here so a malformed block is reported like any other; it is HONORED
	// only from the user config (decideFromUserConfig) — never merged from a
	// project layer, which a repository controls.
	Decide DecideConfig `json:"decide"`
}

// AttributionConfig collects configurable attribution markers for Cortex-authored
// commits and PRs (docs/configuration.md's `attribution.*` section).
type AttributionConfig struct {
	// Enabled gates attribution entirely. Nil means enabled. When false, no
	// trailer is added and the system prompt carries no attribution line.
	Enabled *bool `json:"enabled"`
	// Commit is the trailer line (git "Key: value" form). The token
	// "<model>" is replaced with the code model's name unless IncludeModel
	// is false. Nil means the default "Co-Authored-By: Cortex (<model>)";
	// an explicit "" disables commit attribution only.
	Commit *string `json:"commit"`
	// PR is the line the system prompt asks the agent to end pull request
	// bodies with. Nil means the default "Generated with Cortex"; an
	// explicit "" disables PR attribution only. No model substitution.
	PR *string `json:"pr"`
	// IncludeModel controls "<model>" substitution in the commit trailer.
	// Nil means true; false strips " (<model>)" from the template.
	IncludeModel *bool `json:"include_model"`
}

// ProjectConfig declares project-level command overrides (issue #129).
// Every key optional: a field that is absent leaves that role to
// discovery (or to the AGENTS.md declaration below it).
type ProjectConfig struct {
	// Commands maps role ("format", "lint", "test", "build") to the
	// shell command line for that role. A command containing "{file}"
	// is per-file: the caller substitutes the file it just touched; a
	// command containing "{dir}" is per-package: the caller substitutes
	// the file's package directory. Unknown keys are ignored.
	Commands map[string]string `json:"commands"`
	// Trusted is the per-workspace trust list (issue #129's trust gate):
	// workspace root directories the OPERATOR has decided are trusted — the
	// gate for the post-edit hook (on an untrusted workspace it runs
	// nothing). It is a USER decision — read from the USER-level config
	// only: this field is INERT on the merged config's read path (the
	// accessor TrustedList always reads the user file directly), and
	// mergeConfig ignores the project-level (over) copy, so a repository
	// can never set trust for itself: the project's own .cortex/config.json,
	// and anything else the repo ships (AGENTS.md has no such key), cannot
	// put a workspace on its own trust list. Absent or empty means no
	// workspace is trusted — the safe default.
	Trusted []string `json:"trusted"`
	// CommandTimeoutSec is the per-command budget for the post-edit hook's
	// format/lint runs (issue #129 piece 2) — seconds, 0 = the historical
	// 10s (Config.toolLimits resolves it into the tools'
	// HookCommandBudgetSec). A slow formatter is cut off here, and
	// the hook's note reports how long it ran ("gofmt 0.2s", "eslint timed
	// out after 10s").
	CommandTimeoutSec int `json:"command_timeout_sec"`
	// TurnLintBudgetSec is the TOTAL budget for the turn-end lint pass
	// (issue #129 piece 3) — seconds, 0 = the default 60s (Config.toolLimits
	// resolves it into the tools' TurnLintBudgetSec). Lint runs once per
	// turn over the turn's distinct touched files (not per edit, where
	// clippy/eslint are slow and noisy), and the whole pass shares this
	// budget: a slow linter is cut off at the budget and the receipt says
	// so.
	TurnLintBudgetSec int `json:"turn_lint_budget_sec"`
}

// DeclaredProjectCommands projects the config's declared commands onto
// projectcmd's typed shape: unknown role keys are dropped, blank values
// ignored, so the declaration semantics live in one place
// (projectcmd.Declared).
func (c *Config) DeclaredProjectCommands() projectcmd.Declared {
	out := projectcmd.Declared{}
	if c == nil {
		return out
	}
	for key, cmd := range c.Project.Commands {
		trimmed := strings.TrimSpace(cmd)
		if trimmed == "" {
			continue // a blank value is a declaration of nothing
		}
		if role := projectcmd.Role(strings.ToLower(strings.TrimSpace(key))); projectcmd.RoleKnown(role) {
			out[role] = trimmed
		}
	}
	return out
}

// WorkspaceTrusted reports whether the workspace rooted at root is on the
// USER's trust list (issue #129's gate for the post-edit hook: on an
// untrusted workspace the hook runs nothing). The authoritative source is the user-level config file read
// DIRECTLY (trustFromUserConfig), so the repo-claim vector cannot exist in
// the first place: a project's own .cortex/config.json is never on the read
// path, regardless of what the merged config carries — the repo is the
// untrusted party and cannot mark itself trusted. (The merged config's
// Project.Trusted is the same user-level list, since mergeProject drops the
// project-level copy.) Matching is by absolute, slash-normalized
// path (symlinks resolved when possible, so a home directory reached via a
// symlink still matches the entry the operator typed), with an exact
// string compare as the last resort. An empty root or a nil/untrusted config
// returns false — untrusted is the safe default.
func (c *Config) WorkspaceTrusted(root string) bool {
	if c == nil || root == "" {
		return false
	}
	want := normalizeTrustPath(root)
	for _, e := range c.TrustedList() {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if e == root { // fast path: the entry is already identical
			return true
		}
		if normalizeTrustPath(e) == want {
			return true
		}
	}
	return false
}

// TrustedList returns the trust list in effect for this config: ALWAYS the
// USER-level config file's project.trusted, read DIRECTLY
// (trustFromUserConfig). This accessor never reads the in-memory
// Project.Trusted field: it is authoritative for nothing, because a
// merged config that was built from an ABSENT or MALFORMED user config
// carries the repo's claim in that field (loadMergedConfig's fallback) —
// and the repository is the untrusted party, so the direct user read is
// the only source (for the absent/malformed user cases it is exactly
// "no entries": untrusted).
func (c *Config) TrustedList() []string {
	return trustFromUserConfig(userConfigPath())
}

// normalizeTrustPath canonicalizes a workspace path for trust matching:
// absolute and symlinks resolved (EvalSymlinks — /home/alias and the real
// directory must compare equal), with a trailing slash removed (an operator
// may type a root with a trailing slash; the workspace root is stored
// without one). filepath.Clean is NOT used: it drops the trailing slash,
// and an exact string compare against the entry is the first compare tried
// anyway — Clean would make a typed trailing-slash entry never match. A
// path that cannot be canonicalized (it doesn't exist yet, or an error
// mid-resolution) falls back to abs + trailing-slash trim: still a fair
// compare, just without symlink resolution.
func normalizeTrustPath(p string) string {
	base := strings.TrimSuffix(p, "/")
	if abs, err := filepath.Abs(base); err == nil {
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return real
		}
		return strings.TrimSuffix(abs, "/")
	}
	return base
}

// SkillsConfig collects Agent Skills discovery tunables
// (docs/configuration.md's `skills.*` section).
type SkillsConfig struct {
	// Enabled gates discovery and index injection entirely. Nil means
	// enabled — an availability kill-switch (like tools.enable_web), not
	// consent.
	Enabled *bool `json:"enabled"`
	// IndexMax caps how many discovered skills the turn-start index lists;
	// 0/unset falls back to skillsIndexMaxDefault (20).
	IndexMax int `json:"index_max"`
	// Dirs overrides the four default discovery roots (./.cortex/skills,
	// ./.claude/skills, ./.agents/skills, ~/.cortex/skills) ENTIRELY when
	// non-empty — it does not merge with them. Earlier entries win on a name
	// collision (internal/skills.Discover's precedence rule).
	Dirs []string `json:"dirs"`
}

type ToolConfig struct {
	AllowDelete *bool  `json:"allow_delete"`
	DeleteRoot  string `json:"delete_root"`
	EnableWeb   *bool  `json:"enable_web"`
	// EnableAgent gates the general `agent` implementation subagent (GOAL.md §3
	// slice 3b, docs/agent-tool.md). Nil means enabled — a missing config key
	// must not disable a shipped tool, matching the EnableContext* precedent.
	EnableAgent *bool `json:"enable_agent"`
	// EnableScan gates the scan_landscape coder tool (cortex-web M2.6). Nil
	// means enabled: it is an availability kill-switch, not consent — consent
	// stays the user's in-conversation reply.
	EnableScan *bool `json:"enable_scan"`

	// Context window modification tools
	EnableContextEvict            *bool `json:"enable_context_evict"`
	EnableContextMerge            *bool `json:"enable_context_merge"`
	EnableContextAdjustWatermarks *bool `json:"enable_context_adjust_watermarks"`

	// EnableEffortEscalation gates the stuck-guard's one-shot reasoning-effort
	// escalation (docs/thinking-models.md §5c): nil/false means disabled — an
	// opt-in engine behavior change (per the doc: "opt-in"), unlike the
	// nil-means-enabled Enable* fields above, which gate already-shipped
	// tools rather than a new default-off behavior.
	EnableEffortEscalation *bool `json:"enable_effort_escalation"`

	// SteerShellReads restores the bash tool's previous file-access steering
	// (the result note on plain shell reads — cat/head/tail/tac/sed -n/grep —
	// pointing at read_file/outline/grep, and the edit_file/write_file note
	// on every shell-created file, scratch or not). nil/false means the
	// current default: shell reads carry no note and only shell rewrites of
	// tracked repository files are steered — an opt-in return to the old
	// behavior, like EnableEffortEscalation (Config.steerShellReads).
	SteerShellReads *bool `json:"steer_shell_reads"`

	// PostEditHook is the post-edit hook's MODE (issue #129 piece 2):
	// "off" | "format" | "all" — "" (absent) resolves to the default "all".
	// It turns the hook down or off when formatters are slow or the run
	// wants it quieter; an operator can LOWER it (the REPL's /hook, the
	// per-call `hook: "skip"`) but nothing RAISES it above this, and trust
	// is never affected. Precedence: the CORTEX_POST_EDIT_HOOK env var (same
	// values), then the project config, then the user config — resolved once
	// at session construction (Config.postEditHookMode).
	PostEditHook string `json:"post_edit_hook"`

	// EditFormat picks the coder's ONE file-edit tool (the Agent subagent
	// follows it): "replace" = edit_file (find/replace), "patch" =
	// apply_patch (the patch-envelope format some model families are
	// post-trained on), "auto" or absent = patch for those families
	// (editFormatPatchFamilies), replace for everything else. Resolved once
	// per session from the code model (Config.editFormat).
	EditFormat string `json:"edit_format"`

	// CurationBudgetTokens / MaxToolOutput / OutlineDefaultBudget override
	// internal/tools' same-named constants (0 = today's value).
	CurationBudgetTokens int `json:"curation_budget_tokens"`
	MaxToolOutput        int `json:"max_tool_output"`
	OutlineDefaultBudget int `json:"outline_default_budget"`

	Read      ReadConfig      `json:"read"`
	Grep      GrepConfig      `json:"grep"`
	FetchURL  FetchURLConfig  `json:"fetch_url"`
	WebSearch WebSearchConfig `json:"web_search"`
}

// ReadConfig overrides read_file's window/ceiling constants
// (internal/tools.DefaultRangeLines/MaxRangeLines/maxReadBytes).
type ReadConfig struct {
	DefaultRangeLines int `json:"default_range_lines"`
	MaxRangeLines     int `json:"max_range_lines"`
	MaxReadBytes      int `json:"max_read_bytes"`
	// ImageMaxBytes caps an image read_file may attach as an image part
	// (issue #217; internal/tools defaultImageMaxBytes).
	ImageMaxBytes int `json:"image_max_bytes"`
}

// GrepConfig overrides grep's caps (internal/tools grepMaxHits/grepLineCap/
// grepMaxOutputBytes).
type GrepConfig struct {
	MaxHits        int `json:"max_hits"`
	LineCap        int `json:"line_cap"`
	MaxOutputBytes int `json:"max_output_bytes"`
}

// FetchURLConfig overrides fetch_url's timeout/redirect/body caps
// (internal/tools fetchTimeout/fetchMaxRedirects/fetchMaxBodyBytes).
type FetchURLConfig struct {
	TimeoutSec   int `json:"timeout_sec"`
	MaxRedirects int `json:"max_redirects"`
	MaxBodyBytes int `json:"max_body_bytes"`
}

// WebSearchConfig overrides web_search's result-count defaults
// (internal/tools defaultSearchMax/maximumSearchMax).
type WebSearchConfig struct {
	DefaultMaxResults int `json:"default_max_results"`
	MaximumMaxResults int `json:"maximum_max_results"`
}

// SubagentProfileConfig configures one subagent profile: it overrides fields
// of a built-in (study, agent, learn, learn_user), or declares a new one under
// subagents.profiles. subagent_profiles.go applies it.
type SubagentProfileConfig struct {
	MaxTokens       int `json:"max_tokens"`
	MaxIter         int `json:"max_iter"`
	ReadBudgetBytes int `json:"read_budget_bytes"`
	// Model pins the model this profile runs on; empty keeps its default.
	Model string `json:"model,omitempty"`
	// System replaces the profile's system prompt, and Tools its toolset.
	// Not available for learn/learn_user: the harness depends on both there.
	System string   `json:"system,omitempty"`
	Tools  []string `json:"tools,omitempty"`
	// Description is what the coder reads when deciding to call a declared
	// profile. Only meaningful under subagents.profiles.
	Description string `json:"description,omitempty"`
	// Thinking sets this profile's reasoning effort, in models.code.thinking's
	// forms; unset keeps what its model binding carries.
	Thinking llm.Effort `json:"thinking"`
}

// ModelJobConfig configures a helper model call that isn't a tool-using
// subagent. Both always run with reasoning off, so a model is all they take.
type ModelJobConfig struct {
	Model string `json:"model,omitempty"`
}

// SubagentsConfig is the top-level "subagents" section (see the Config.Subagents
// doc comment for the naming deviation from the audited models.study.subagent
// nesting).
type SubagentsConfig struct {
	// SeedBudgetTokens overrides internal/tools.StudySeedBudget — the outline
	// budget used to seed EITHER subagent profile before its loop starts
	// (runSubagent calls deps.Outline(path, StudySeedBudget) once, shared by
	// Study and Agent). It lives here, not duplicated under .Study/.Agent,
	// because the underlying constant is genuinely shared, not per-profile.
	SeedBudgetTokens int                   `json:"seed_budget_tokens"`
	Study            SubagentProfileConfig `json:"study"`
	Agent            SubagentProfileConfig `json:"agent"`
	// Learn overrides the background learning-loop subagent's bounds
	// (internal/tools.Learn.Bounds) — docs/learning-loop.md. A separate
	// section from .Study: the two profiles' bounds are independently tunable (Learn's
	// budget is about background cost, Study's about foreground latency).
	Learn SubagentProfileConfig `json:"learn"`
	// LearnUser overrides the cross-project promotion subagent's bounds
	// (internal/tools.LearnUser.Bounds) — docs/cross-source-learning.md
	// piece 1's promotion half. A separate section from .Learn: LearnUser's per-call seed is one
	// candidate group (small), not a whole capture window, so its bounds are
	// independently tunable from the project-scope pass.
	LearnUser SubagentProfileConfig `json:"learn_user"`
	// Summarizer condenses compacted history and oversized shell output;
	// ShellRisk classifies the shell commands the safe path doesn't cover.
	Summarizer ModelJobConfig `json:"summarizer"`
	ShellRisk  ModelJobConfig `json:"shell_risk"`
	// Profiles declares additional subagents by name (issue #327). Each one
	// becomes a tool the coder can call.
	Profiles map[string]SubagentProfileConfig `json:"profiles,omitempty"`
}

// LimitsConfig collects the assorted byte/count ceilings that don't belong to
// a specific tool or subsystem (docs/configuration.md's `limits.*` section).
type LimitsConfig struct {
	MaxToolIterations   int `json:"max_tool_iterations"`
	MaxInstructionBytes int `json:"max_instruction_bytes"`
	MemoryIndexCapChars int `json:"memory_index_cap_chars"`
	// UserMemoryIndexCapChars caps the user-tier memory index injected ahead
	// of the project-tier one (docs/cross-source-learning.md piece 1) —
	// independently of MemoryIndexCapChars. Default 1500, deliberately
	// smaller than the project cap: the user tier is meant to stay few
	// (promotion only fires on cross-project recurrence), so a small cap also
	// doubles as a soft precision signal — an index that keeps hitting it
	// means promotion has gotten too permissive.
	UserMemoryIndexCapChars int `json:"user_memory_index_cap_chars"`
	CaptureExcerptCapChars  int `json:"capture_excerpt_cap_chars"`
	MaxTaskContextChars     int `json:"max_task_context_chars"`
	RouteMaxOutputTokens    int `json:"route_max_output_tokens"`
	MaxServedModelsShown    int `json:"max_served_models_shown"`
}

// NetworkConfig collects bounded-probe timeouts (docs/configuration.md's
// `network.*` section).
type NetworkConfig struct {
	FleetDiscoveryTimeoutSec int `json:"fleet_discovery_timeout_sec"`
	PreflightTimeoutSec      int `json:"preflight_timeout_sec"`
	// SelfHeal gates model self-healing (docs/model-self-healing.md):
	// mid-session fallback onto the curated :free suite when a model call
	// fails with a healable class, plus the startup preflight's willingness
	// to substitute a PINNED model missing from the live catalog. Default
	// true; set false to restore the strict "never touch my pin" posture.
	SelfHeal *bool `json:"self_heal"`
	// OllamaProbeTimeoutSec is parsed, merged, and validated like every
	// other field here, but has NO resolver method: the probe it would
	// configure (bootstrap_local.go's local-server listing) only ever runs
	// on a true first run — no config file can exist yet
	// at that point by construction (docs/configuration.md's "Interactive
	// first-run setup") — so there is no reachable call site to read this
	// field from. Kept in the schema for documentation parity with the rest
	// of `network.*`; see bootstrap_wire.go's defaultOllamaProbeTimeout doc
	// comment for the full explanation.
	OllamaProbeTimeoutSec int `json:"ollama_probe_timeout_sec"`
	// CompatTimeoutSec is a config surface for the existing
	// CORTEX_COMPAT_TIMEOUT_SEC env var's fallback default (pkg/llm's
	// defaultCompatTimeoutSec): unlike every other timeout field in this
	// audit, ENV WINS OVER CONFIG here, matching the env knob's
	// subprocess-boundary rationale (docs/configuration.md) — this field only
	// adjusts the baseline compatTimeout() falls back to when the env var is
	// unset AND no per-call EndpointConfig.Timeout override applies.
	CompatTimeoutSec int `json:"compat_timeout_sec"`
}

// ServeConfig collects `cortex serve` tunables (docs/configuration.md's
// `serve.*` section).
type ServeConfig struct {
	Port                   int `json:"port"`
	SessionIdleTimeoutMin  int `json:"session_idle_timeout_min"`
	LoopCadenceFloorMin    int `json:"loop_cadence_floor_min"`
	LoopAutoDisableStrikes int `json:"loop_auto_disable_strikes"`
	ProjectSessionsLimit   int `json:"project_sessions_limit"`
}

// ReplConfig collects the interactive REPL's display tunables
// (docs/configuration.md's `repl.*` section).
type ReplConfig struct {
	TickerIntervalMs int `json:"ticker_interval_ms"`
	// Gauge selects the prompt-row/context-report gauge style
	// (contextbar.go's resolveGaugeStyle): "zones" (default, unset also
	// means this — the two-zone numeric "<headK>|<tailK>" text, gray head
	// and divider, pressure-colored tail), "blocks", "braille", "ascii"
	// (the fixed-spatial bar in three ramps; /context always renders one of
	// these regardless of this setting when it's unset/"zones"), or
	// "numeric" (the pre-bar "used/window" text).
	Gauge string `json:"gauge"`
	// ProjectSummary opts in to the startup banner's "Project:" line. It
	// costs a full model turn before the first prompt, so nil/absent is off.
	ProjectSummary *bool `json:"project_summary"`
}

// PromptConfig customizes the system prompt (docs/configuration.md's
// `prompt.*` section); consumed by prompt.go's resolvePrompt.
type PromptConfig struct {
	File   string `json:"file"`
	Append string `json:"append"`
}

// DiscordConfig collects the Discord adapter's tunables
// (docs/configuration.md's `discord.*` section). RouteConfidenceThreshold is
// a pointer (like Temperature) so an explicit 0 is distinguishable from
// unset — 0 would otherwise be a legitimate (if unusual) "always continue"
// setting, unlike the other fields here where 0 unambiguously means "unset".
type DiscordConfig struct {
	TypingRefreshSec         int      `json:"typing_refresh_sec"`
	RiskApprovalTimeoutSec   int      `json:"risk_approval_timeout_sec"`
	ProgressEditIntervalMs   int      `json:"progress_edit_interval_ms"`
	RouteConfidenceThreshold *float64 `json:"route_confidence_threshold"`
}

// ContextConfig configures the two-zone working set's three fractions of the
// window W (docs/context-architecture.md): the tail's demote (high) and
// drain (low) watermarks, and the outline's fold cap. Fields are pointers —
// like ModelSpec.Temperature / DiscordConfig.RouteConfidenceThreshold — so an
// explicit-but-invalid 0.0 is distinguishable from "not set" (a plain float64
// zero value could never be rejected as out-of-range by validateContextConfig,
// since it would be indistinguishable from an absent field).
//
// BIT-IDENTICAL-DEFAULTS SUBTLETY: the fractions this section's defaults
// document (0.5, 1/3, 0.125) are NOT what the resolvers below compute when a
// field is unset. today's hardcoded watermarks are the INTEGER-DIVISION
// expressions windowSize()/2, windowSize()/3, windowSize()/8 — and integer
// division is not the same function as float multiplication (e.g. W=10:
// W/3=3 but int(10 * (1.0/3.0))=3 too, yet W=8: W/3=2 while
// int(8*(1.0/3.0))=2.666→2 — these happen to agree often but are not
// guaranteed to for every W, and drift is exactly what "bit-identical" rules
// out). So an unset field must fall back to the ORIGINAL integer-division
// expression verbatim, not to `windowSize() * defaultFraction` — see
// tailHighWatermark/tailDrainWatermark/outlineBudget below, which do exactly
// that. Float math only ever runs when a field is explicitly configured.
type ContextConfig struct {
	TailHighFraction  *float64 `json:"tail_high_fraction"`
	TailDrainFraction *float64 `json:"tail_drain_fraction"`
	OutlineFraction   *float64 `json:"outline_fraction"`
	// InTurnDemotion gates in-turn demotion (issue #171): before each main-loop
	// send, if the current turn's accumulated tool results have outgrown the
	// high watermark, the oldest are swapped for one-line recall-citable stubs
	// in the wire copy only (the transcript keeps the originals). Nil means
	// ENABLED — an availability kill-switch, matching the EnableContext* and
	// EnableWeb precedent that an absent config key must not disable a shipped
	// capability.
	InTurnDemotion *bool `json:"in_turn_demotion"`
	// InTurnKeepRecent sets how many of the turn's most-recent tool results
	// always stay verbatim under in-turn demotion (issue #171) — even over
	// budget, the newest few are what the model is actively working from. Nil
	// means the default (inTurnKeepRecentDefault, 6); a non-nil value ≤ 0 is
	// rejected by validateContextConfig.
	InTurnKeepRecent *int `json:"in_turn_keep_recent"`
	// KeepReasoning gates the reasoning round-trip: the current turn's
	// assistant reasoning (reasoning_content from a hybrid-thinking model) is
	// sent back on the next step's request, so the model continues its plan
	// instead of re-deriving it every tool call; prior turns' reasoning is
	// never sent. It is also persisted to the session transcript as a separate
	// reasoning_content field. Scoped to the OpenAI-compatible path (never sent
	// to the OpenRouter dialect). Nil means ENABLED — the same availability
	// kill-switch precedent as InTurnDemotion. false restores the previous
	// behavior byte for byte: nothing is sent and nothing is persisted.
	KeepReasoning *bool `json:"keep_reasoning"`
}

// defaultTailHighFraction / defaultTailDrainFraction / defaultOutlineFraction
// document, as floats, what today's hardcoded integer-division watermarks
// (W/2, W/3, W/8) are EQUIVALENT to. Used ONLY by validateContextConfig to
// evaluate the hysteresis/dormancy inequalities against an unconfigured
// field's effective fraction — so setting only ONE of the three fields still
// gets checked against the other two's real (default) behavior, not skipped.
// The runtime resolvers do NOT use these consts; see ContextConfig's doc
// comment for why.
const (
	defaultTailHighFraction  = 0.5
	defaultTailDrainFraction = 1.0 / 3.0
	defaultOutlineFraction   = 0.125
)

// contextPrefixHeadroom is the conservative fixed-fraction allowance the
// dormancy inequality (validateContextConfig) reserves for zone A's other two
// pieces — the system prompt (+ AGENTS.md, capped by maxInstructionBytes) and
// the memory index (capped by memoryIndexCap) — neither of which is one of
// the three configurable fractions. Both caps are byte/char ceilings, not
// fractions of W, so expressing them as "a fraction of W" requires picking a
// reference window; erring conservative means picking the SMALLEST window
// these caps would plausibly still run against (a smaller window makes the
// same absolute overhead a LARGER fraction of it), which is fallbackWindow
// (32768 — the zero-fleet-info default, main.go's config.go const):
//
//	(maxInstructionBytes + memoryIndexCap) / CharsPerToken / fallbackWindow
//	= (16384 + 4000) / 4 / 32768 ≈ 0.1555, rounded UP to 0.16 for margin.
//
// docs/context-architecture.md's own reasoning is that today's defaults
// (W/2 + W/8 = 0.625) leave the 0.8 compact trigger unreachable given the
// remaining zones — this const makes that implicit slack an explicit,
// checkable number: 0.5 + 0.125 + 0.16 = 0.785 <= 0.8, a deliberately thin
// (0.015) but real margin.
const contextPrefixHeadroom = 0.16

// validateContextConfig rejects a nonsensical context.* fraction group.
// Called by validateConfig ONLY when at least one field is explicitly set
// (matching this file's existing only-validate-what-was-set convention) —
// an absent "context" section is untouched. Unset individual fields resolve
// to their documented default fraction for the two cross-field inequalities
// below, so a config that sets only tail_high_fraction still gets checked
// against the DEFAULT drain and outline fractions, not skipped.
func validateContextConfig(c ContextConfig) error {
	// in_turn_keep_recent is independent of the fraction group, so it is
	// validated up front — a config that sets ONLY in_turn_keep_recent (no
	// fractions) must still be checked, so this guard runs before the
	// "all fractions unset → done" early return below.
	if c.InTurnKeepRecent != nil && *c.InTurnKeepRecent <= 0 {
		return fmt.Errorf("context.in_turn_keep_recent must be a positive integer (how many of the turn's newest tool results stay verbatim), got %d", *c.InTurnKeepRecent)
	}
	if c.TailHighFraction == nil && c.TailDrainFraction == nil && c.OutlineFraction == nil {
		return nil
	}
	high := defaultTailHighFraction
	if c.TailHighFraction != nil {
		high = *c.TailHighFraction
		if high <= 0 || high >= 1 {
			return fmt.Errorf("context.tail_high_fraction must be in (0, 1), got %v", high)
		}
	}
	drain := defaultTailDrainFraction
	if c.TailDrainFraction != nil {
		drain = *c.TailDrainFraction
		if drain <= 0 || drain >= 1 {
			return fmt.Errorf("context.tail_drain_fraction must be in (0, 1), got %v", drain)
		}
	}
	outline := defaultOutlineFraction
	if c.OutlineFraction != nil {
		outline = *c.OutlineFraction
		if outline <= 0 || outline >= 1 {
			return fmt.Errorf("context.outline_fraction must be in (0, 1), got %v", outline)
		}
	}
	if high <= drain {
		return fmt.Errorf("context: tail_high_fraction (%.4f) must be greater than tail_drain_fraction (%.4f) so demotion has hysteresis — the tail must be allowed to grow above the drain target before demoting fires, or every turn re-triggers demotion", high, drain)
	}
	if sum := high + outline + contextPrefixHeadroom; sum > compactThreshold {
		return fmt.Errorf("context: tail_high_fraction (%.4f) + outline_fraction (%.4f) + prefix_headroom (%.4f, system prompt + memory index slack) = %.4f exceeds the compact trigger (%.4f) — normal demotion could make the 80%% compact threshold reachable; lower tail_high_fraction and/or outline_fraction", high, outline, contextPrefixHeadroom, sum, compactThreshold)
	}
	return nil
}

// backendType is backend.type, "" for a nil config.
func (c *Config) backendType() string {
	if c == nil {
		return ""
	}
	return c.Backend.Type
}

func (c *Config) isOpenRouter() bool {
	return c != nil && strings.EqualFold(c.Backend.Type, "openrouter")
}

func (c *Config) deleteEnabled() bool {
	if c == nil || c.Tools.AllowDelete == nil {
		return true
	}
	return *c.Tools.AllowDelete
}

// scanEnabled reports whether the scan_landscape coder tool is enabled
// (GOAL.md M2.6: tools.enable_scan is an availability kill-switch, default
// enabled — absent or nil means the tool stays registered).
func (c *Config) scanEnabled() bool {
	if c == nil || c.Tools.EnableScan == nil {
		return true
	}
	return *c.Tools.EnableScan
}

// inTurnDemotionEnabled reports whether in-turn demotion (issue #171) is on.
// Default enabled: a nil/absent context.in_turn_demotion key keeps the shipped
// capability (the EnableContext*/EnableWeb availability-kill-switch precedent).
func (c *Config) inTurnDemotionEnabled() bool {
	if c == nil || c.Context.InTurnDemotion == nil {
		return true
	}
	return *c.Context.InTurnDemotion
}

// keepReasoningEnabled reports whether the current turn's reasoning is kept
// and round-tripped (context.keep_reasoning). Default enabled: a nil/absent
// key keeps the shipped capability (the inTurnDemotionEnabled precedent).
func (c *Config) keepReasoningEnabled() bool {
	if c == nil || c.Context.KeepReasoning == nil {
		return true
	}
	return *c.Context.KeepReasoning
}

// inTurnKeepRecentDefault is the count of the turn's most-recent tool results
// that always stay verbatim under in-turn demotion (issue #171) when
// context.in_turn_keep_recent is absent.
const inTurnKeepRecentDefault = 6

// inTurnKeepRecent resolves the in-turn keep-recent count (issue #171): an
// explicit context.in_turn_keep_recent wins, else the default (6). A nil config
// or nil field returns the default — same posture as inTurnDemotionEnabled.
func (c *Config) inTurnKeepRecent() int {
	if c == nil || c.Context.InTurnKeepRecent == nil {
		return inTurnKeepRecentDefault
	}
	return *c.Context.InTurnKeepRecent
}

func (c *Config) backendEndpoint() string {
	if c != nil && c.Backend.Endpoint != "" {
		return c.Backend.Endpoint
	}
	if v := os.Getenv("CORTEX_BACKEND"); v != "" {
		return v
	}
	return defaultEndpoint
}

// backendKey resolves the backend-level API key (backend.key_env, then
// backend.key_service — resolveKey's precedence); "" when none is configured.
func (c *Config) backendKey() string {
	if c == nil {
		return ""
	}
	return resolveKey(ModelSpec{KeyEnv: c.Backend.KeyEnv, KeyService: c.Backend.KeyService})
}

// resolveBinding resolves one role's ModelSpec: role policy first, config
// override second, and the backend's catalog (fleet) last — the catalog
// only degrades what the role or config decided is unsendable (a level ask
// on a hybrid toggle, any ask at all on a non-thinker; see
// applyFleet/degradeForThinkingMode). It has no opinion of its own about
// whether to send reasoning: a backend whose catalog is absent (a hosted
// OpenRouter endpoint, a pinned model the fleet doesn't know) can't say
// whether the model supports the field, so the role's "on" default is what
// ships — and that is precisely what breaks when the model doesn't
// support it (issue #132: every request 404'd on a provider with parameter
// checks enabled). The escape hatch is explicit: config "thinking": "omit"
// (llm.EffortOmit) says send nothing and survives the catalog untouched.
func (c *Config) resolveBinding(role string, fleet Fleet) ModelSpec {
	pol := rolePolicies[role]
	spec := ModelSpec{Endpoint: c.backendEndpoint(), Thinking: pol.effort}
	if c != nil && c.Temperature != nil {
		spec.Temperature = c.Temperature
	}
	if c != nil {
		if m, ok := c.Models[role]; ok {
			spec.Model = m.Model
			if m.Endpoint != "" {
				spec.Endpoint = m.Endpoint
			}
			if m.Window > 0 {
				spec.Window = m.Window
			}
			if m.Temperature != nil {
				spec.Temperature = m.Temperature
			}
			if m.KeyEnv != "" {
				spec.KeyEnv = m.KeyEnv
			}
			if m.KeyService != "" {
				spec.KeyService = m.KeyService
			}
			if !m.Thinking.IsZero() {
				spec.Thinking = m.Thinking
			}
			if m.Vision != nil {
				spec.Vision = m.Vision
			}
		}
		if spec.KeyEnv == "" {
			spec.KeyEnv = c.Backend.KeyEnv
		}
		if spec.KeyService == "" {
			spec.KeyService = c.Backend.KeyService
		}
	}
	if spec.Model == "" {
		spec.Model = selectModel(fleet, role)
	}
	if spec.Model == "" && c.isOpenRouter() && (role == roleCode || role == roleStudy) {
		// E2: curated is the PRIMARY default — an OpenRouter backend with no
		// models.<role> entry at all (the true zero-config case: just
		// "backend": {"type": "openrouter", "key_env": "..."}) gets the
		// curated table's top pick rather than an empty model id, which
		// OpenRouter would otherwise reject outright. This is also what
		// makes the startup preflight (preflight.go) reachable for a
		// zero-config user: it only acts on a binding isCuratedModel
		// recognizes.
		pick := curatedTopPick()
		spec.Model = pick.ID
		if spec.Window == 0 {
			spec.Window = pick.Window
		}
	}
	spec = applyFleet(spec, fleet)
	if c != nil {
		// Re-stamp an EXPLICIT config override after applyFleet's
		// thinking_mode degradation: a user who pinned "thinking" for this
		// role always wins, even over a fleet that reports the model can't
		// honor it (docs/thinking-models.md known regression: a config
		// override must not be silently stripped).
		if m, ok := c.Models[role]; ok && !m.Thinking.IsZero() {
			spec.Thinking = m.Thinking
		}
		// Leave the vision verdict UNSET here when config didn't set it
		// (#216): resolveBinding has no catalog, and stamping a non-nil
		// name-heuristic verdict here would make applyCatalogVision — which
		// runs later, once the session's preflight fetched the live listing
		// — skip this binding entirely, so the startup path would disagree
		// with the /model switch path. The session settles the verdict after
		// preflight: catalog where it has one, else applyHeuristicVision.
		// (Config settling it here at all is what keeps a litellm binding
		// from carrying a nil verdict out — VisionEnabled reads nil as
		// false either way.)
	}
	return spec
}

// applyHeuristicVision is the name-heuristic tier of the #216 precedence,
// applied to finished bindings AFTER the startup preflight had its chance
// to settle verdicts from the live catalog: an OpenRouter binding whose
// verdict is still nil — config set no flag and the catalog had nothing to
// say (or none was fetched) — falls back to the model id's capability tags.
// A verdict applyCatalogVision settled, or config declared, is left alone.
// Non-OpenRouter configs are left alone entirely: the heuristic never
// applied to them (VisionEnabled reads a nil verdict as false).
func applyHeuristicVision(cfg *Config, specs ...*ModelSpec) {
	if cfg == nil || !cfg.isOpenRouter() {
		return
	}
	for _, spec := range specs {
		if spec == nil || spec.Vision != nil {
			continue
		}
		v := modelHasVisionTag(spec.Model)
		spec.Vision = &v
	}
}

// findUp walks upward from the process CWD looking for rel (a name or a
// relative path like ".cortex/config.json") and returns the first
// existing match, or "" when the filesystem root is reached.
func findUp(rel string) string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		p := filepath.Join(dir, rel)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// findProjectUp is findUp for paths under a PROJECT's .cortex dir (rel is
// ".cortex" or ".cortex/<file>"). It differs in one way: an ANCESTOR's
// .cortex that is a user-level directory (isUserCortexDir) is skipped, so a
// workspace under $HOME with no .cortex of its own never adopts ~/.cortex
// (or $CORTEX_HOME) as its project dir — that would mix the project's
// sessions/journal/memory into the user tier and inject the user's notes
// into an unrelated project. The CWD's OWN .cortex is always accepted, even
// when it is the user-level dir: with CWD == $HOME the workspace is $HOME
// itself and its .cortex genuinely coincides with ~/.cortex.
func findProjectUp(rel string) string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	dir := wd
	for {
		p := filepath.Join(dir, rel)
		if _, err := os.Stat(p); err == nil {
			if dir == wd || !isUserCortexDir(filepath.Join(dir, ".cortex")) {
				return p
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// isUserCortexDir reports whether dir is a user-level Cortex directory:
// the resolved user home (userhome.Dir — $CORTEX_HOME when set, else
// ~/.cortex), or the default ~/.cortex even when $CORTEX_HOME points
// elsewhere (it is still the machine's user tier, never a project's).
// Comparison is by file identity (os.SameFile), so symlinked spellings of
// the same directory match.
func isUserCortexDir(dir string) bool {
	var candidates []string
	if d, err := userhome.Dir(); err == nil && d != "" {
		candidates = append(candidates, d)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".cortex"))
	}
	return sameFileAsAny(dir, candidates)
}

// sameFileAsAny reports whether p names the same existing file as any of
// candidates.
func sameFileAsAny(p string, candidates []string) bool {
	pi, err := os.Stat(p)
	if err != nil {
		return false
	}
	for _, c := range candidates {
		if ci, err := os.Stat(c); err == nil && os.SameFile(pi, ci) {
			return true
		}
	}
	return false
}

// findConfigPath returns the PROJECT config layer's path, or "" when there
// is none. It walks up like findProjectUp and additionally returns "" when
// the match is the user config itself (CWD == $HOME: the CWD's own
// .cortex/config.json is ~/.cortex/config.json), so the user config is
// never layered twice — once as user, once as project.
func findConfigPath() string {
	p := findProjectUp(filepath.Join(".cortex", "config.json"))
	if p == "" {
		return ""
	}
	if u := userConfigPath(); u != "" && sameFileAsAny(p, []string{u}) {
		return ""
	}
	return p
}

// agentInstructionFiles is the priority-ordered list of agent-instruction
// files a repo may keep its conventions in. resolveInstructionFile returns
// the FIRST one present at a given root — no concatenation, so a repo with
// several still loads exactly one (AGENTS.md, the cross-harness convention,
// always wins). Keep the list short and documented: each entry is a file a
// real repo ships, and the order encodes intent.
var agentInstructionFiles = []string{
	"AGENTS.md",
	"CLAUDE.md",
	filepath.Join(".github", "copilot-instructions.md"),
}

// resolveInstructionFile returns the path of the first entry in
// agentInstructionFiles that exists as a regular file under root (or "" when
// none do). root is taken as given — this is the per-root half of instruction
// resolution: projectInstructions walks it upward from the CWD (findUp
// semantics) and Workspace.Instructions applies it to an explicit root.
func resolveInstructionFile(root string) string {
	for _, rel := range agentInstructionFiles {
		if p := filepath.Join(root, rel); regular(p) {
			return p
		}
	}
	return ""
}

// maxInstructionBytes is the historical AGENTS.md truncation default.
// instructionBytesCap is the LIVE value readInstructions actually uses — a
// package var (not this const directly) so NewCortexSession can set it once
// from limits.max_instruction_bytes before the first AGENTS.md read
// (CortexArgs.Request(), which runs before the rest of session construction
// — see NewCortexSession's ordering comment). Unset (every test, every
// caller that predates config.limits), it equals maxInstructionBytes —
// today's behavior exactly.
const maxInstructionBytes = 16384

var instructionBytesCap = maxInstructionBytes

// projectInstructions resolves and reads the CWD-implicit project
// instructions: starting at the working directory and walking up to the
// filesystem root, the NEAREST directory from the CWD upward holding any
// entry of agentInstructionFiles (AGENTS.md, then CLAUDE.md, then
// .github/copilot-instructions.md) wins, and within that directory the first
// file in priority order is read — exactly findUp semantics with the
// priority list applied per level (a deeper dir's CLAUDE.md beats an
// ancestor's AGENTS.md; no concatenation: exactly one file is ever
// loaded). It returns the resolved file's path ("" when none exists) alongside
// its body, so the caller can name the file in the system-prompt section
// header (systemPromptContent's label) — the seed shows which file it came
// from (#147).
func projectInstructions() (path, instructions string) {
	dir := wd()
	for {
		if p := resolveInstructionFile(dir); p != "" {
			return p, readInstructions(p)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// fileLabel renders a resolved instruction file's path as the name
// systemPromptContent's "# Project instructions (<file>)" header and the
// /context system legend row show: the path relative to the given workspace
// root when the file lies under one (a copilot-instructions.md at the root's
// .github/ subdir → ".github/copilot-instructions.md"), the basename
// otherwise ("AGENTS.md", "CLAUDE.md"). The caller passes the root the file
// was resolved against — WorkspaceFromCWD().Root on the CWD-implicit leg,
// ws.Root on the explicit --project leg — so both legs label the same file
// identically ("" when no file resolved). Pure function of (root, path) —
// never a filesystem read.
func fileLabel(root, path string) string {
	if path == "" {
		return ""
	}
	if root != "" {
		if rel, err := filepath.Rel(root, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(path)
}

// wd is os.Getwd() or "" — a tiny seam so a failure can't propagate into
// instruction resolution (an unreadable CWD degrades to "no CWD files").
func wd() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

// regular reports whether path exists and is a regular file (os.Stat
// follows symlinks, so a linked-to file counts).
func regular(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// readInstructions reads and trims the instruction file at an exact path (no
// upward search), truncating at instructionBytesCap with a marker that names
// the file (basename) it came from — so the system prompt and anything that
// echoes the seed can say which file was loaded (#147). The shared body
// projectInstructions() (CWD-implicit root) and Workspace.Instructions()
// (explicit root, workspace.go) both use after resolveInstructionFile, so
// the two stay provably identical for the same resolved path. An empty path
// (no file resolved) or an unreadable file yields "".
func readInstructions(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(data))
	if len(s) > instructionBytesCap {
		s = s[:instructionBytesCap] + "\n...[" + filepath.Base(path) + " truncated]"
	}
	return s
}

func LoadConfig() *Config {
	return loadMergedConfig(userConfigPath(), findConfigPath())
}

// loadMergedConfig layers user config under project config
// (field-by-field; a missing file is an absent layer). The instruction
// file's `## Commands` declaration is NOT read here — it is parsed at
// resolution time (session_core.go's resolveProjectCommands, from the
// root's RESOLVED instruction file: AGENTS.md, then CLAUDE.md, then
// .github/copilot-instructions.md — the same file the system prompt's
// project-instructions seed loads, #152), so there is exactly one parsing
// path for it (issue #129): config commands beat instruction-file commands,
// which beat discovery.
func loadMergedConfig(userPath, projectPath string) *Config {
	user := readConfigFile(userPath)
	project := readConfigFile(projectPath)
	switch {
	case user == nil:
		return project
	case project == nil:
		return user
	default:
		return mergeConfig(user, project)
	}
}

// trustFromUserConfig reads the trust list straight from the USER-level
// config — the layer a repository can never write (issue #129's trust
// gate). It deliberately does NOT go through loadMergedConfig/readConfigFile:
// those treat a malformed file as "absent" and fall back to the layer below
// (the project's own config), and loadMergedConfig with no user config at
// all returns the project config verbatim — either fallback would let a
// repo shipping a .cortex/config.json with its own root in project.trusted
// mark itself trusted. A user config that is missing or unreadable yields
// no entries (the safe default: nothing trusted). A malformed user config
// yields a warning and no entries: it CANNOT degrade into the repo's list,
// and the repo list is never read — the operator who broke their user
// config is not silently untrusted-and-then-retrusted by the repo.
func trustFromUserConfig(userPath string) []string {
	if userPath == "" {
		return nil
	}
	data, err := os.ReadFile(userPath)
	if err != nil {
		return nil
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintf(os.Stderr, "cortex: %s: ignoring malformed config: %v\n", userPath, err)
		return nil
	}
	return cfg.Project.Trusted
}

func readConfigFile(path string) *Config {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		// An absent file is a choice; a malformed one is a mistake, and
		// silently treating the two alike let a user config with one missing
		// brace sit inert for weeks while cortex quietly served the
		// zero-config fallback. Warn and fall back to the lower layer rather
		// than exiting the way validateConfig does below — a syntax slip
		// should not lock anyone out of their own REPL. stderr, never stdout,
		// so `turn --json` stays machine-clean.
		fmt.Fprintf(os.Stderr, "cortex: %s: ignoring malformed config: %v\n", path, err)
		return nil
	}
	warnUnknownRoles(&cfg, path)
	if err := validateConfig(&cfg); err != nil {
		fmt.Fprintf(os.Stderr, "cortex: %s: invalid config: %v\n", path, err)
		os.Exit(1)
	}
	return &cfg
}

// validateConfig rejects nonsensical values in the full-configurability
// surface (docs/configuration.md) — but ONLY fields the config file actually
// set: every field here uses 0/nil as its "not set" sentinel (matching the
// pre-existing MaxTokens/Window convention), so a config that never mentions
// a field can never trip this. A negative int is always nonsensical (every
// field in this surface is a byte count, token count, duration, or attempt
// count); route_confidence_threshold is checked against its own domain,
// (0, 1]. readConfigFile calls this and exits fatally with the returned
// error — kept a separate testable function (rather than folded into
// readConfigFile) so config_test.go can exercise the rejection paths without
// killing the test binary.
func validateConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if err := validateContextConfig(cfg.Context); err != nil {
		return err
	}
	if err := validateDecideConfig(cfg.Decide); err != nil {
		return err
	}
	switch cfg.Tools.EditFormat {
	case "", editFormatAuto, editFormatReplace, editFormatPatch:
	default:
		return fmt.Errorf("tools.edit_format must be %q, %q or %q, got %q", editFormatAuto, editFormatReplace, editFormatPatch, cfg.Tools.EditFormat)
	}
	for role, m := range cfg.Models {
		if err := nonNegative("models."+role+".request_timeout_sec", m.RequestTimeoutSec); err != nil {
			return err
		}
		if err := nonNegative("models."+role+".max_send_attempts", m.MaxSendAttempts); err != nil {
			return err
		}
		if err := nonNegative("models."+role+".retry_backoff_ms", m.RetryBackoffMs); err != nil {
			return err
		}
	}
	intFields := map[string]int{
		"tools.curation_budget_tokens":         cfg.Tools.CurationBudgetTokens,
		"tools.max_tool_output":                cfg.Tools.MaxToolOutput,
		"tools.outline_default_budget":         cfg.Tools.OutlineDefaultBudget,
		"tools.read.default_range_lines":       cfg.Tools.Read.DefaultRangeLines,
		"tools.read.max_range_lines":           cfg.Tools.Read.MaxRangeLines,
		"tools.read.max_read_bytes":            cfg.Tools.Read.MaxReadBytes,
		"tools.read.image_max_bytes":           cfg.Tools.Read.ImageMaxBytes,
		"tools.grep.max_hits":                  cfg.Tools.Grep.MaxHits,
		"tools.grep.line_cap":                  cfg.Tools.Grep.LineCap,
		"tools.grep.max_output_bytes":          cfg.Tools.Grep.MaxOutputBytes,
		"tools.fetch_url.timeout_sec":          cfg.Tools.FetchURL.TimeoutSec,
		"tools.fetch_url.max_redirects":        cfg.Tools.FetchURL.MaxRedirects,
		"tools.fetch_url.max_body_bytes":       cfg.Tools.FetchURL.MaxBodyBytes,
		"tools.web_search.default_max_results": cfg.Tools.WebSearch.DefaultMaxResults,
		"tools.web_search.maximum_max_results": cfg.Tools.WebSearch.MaximumMaxResults,

		"subagents.seed_budget_tokens":      cfg.Subagents.SeedBudgetTokens,
		"subagents.study.max_tokens":        cfg.Subagents.Study.MaxTokens,
		"subagents.study.max_iter":          cfg.Subagents.Study.MaxIter,
		"subagents.study.read_budget_bytes": cfg.Subagents.Study.ReadBudgetBytes,
		"subagents.agent.max_tokens":        cfg.Subagents.Agent.MaxTokens,
		"subagents.agent.max_iter":          cfg.Subagents.Agent.MaxIter,
		"subagents.agent.read_budget_bytes": cfg.Subagents.Agent.ReadBudgetBytes,
		"subagents.learn.max_tokens":        cfg.Subagents.Learn.MaxTokens,
		"subagents.learn.max_iter":          cfg.Subagents.Learn.MaxIter,
		"subagents.learn.read_budget_bytes": cfg.Subagents.Learn.ReadBudgetBytes,

		"limits.max_tool_iterations":         cfg.Limits.MaxToolIterations,
		"limits.max_instruction_bytes":       cfg.Limits.MaxInstructionBytes,
		"limits.memory_index_cap_chars":      cfg.Limits.MemoryIndexCapChars,
		"limits.user_memory_index_cap_chars": cfg.Limits.UserMemoryIndexCapChars,
		"limits.capture_excerpt_cap_chars":   cfg.Limits.CaptureExcerptCapChars,
		"limits.max_task_context_chars":      cfg.Limits.MaxTaskContextChars,
		"limits.route_max_output_tokens":     cfg.Limits.RouteMaxOutputTokens,
		"limits.max_served_models_shown":     cfg.Limits.MaxServedModelsShown,

		"network.fleet_discovery_timeout_sec": cfg.Network.FleetDiscoveryTimeoutSec,
		"network.preflight_timeout_sec":       cfg.Network.PreflightTimeoutSec,
		"network.ollama_probe_timeout_sec":    cfg.Network.OllamaProbeTimeoutSec,
		"network.compat_timeout_sec":          cfg.Network.CompatTimeoutSec,

		"serve.port":                      cfg.Serve.Port,
		"serve.session_idle_timeout_min":  cfg.Serve.SessionIdleTimeoutMin,
		"serve.loop_cadence_floor_min":    cfg.Serve.LoopCadenceFloorMin,
		"serve.loop_auto_disable_strikes": cfg.Serve.LoopAutoDisableStrikes,
		"serve.project_sessions_limit":    cfg.Serve.ProjectSessionsLimit,

		"repl.ticker_interval_ms": cfg.Repl.TickerIntervalMs,

		"discord.typing_refresh_sec":        cfg.Discord.TypingRefreshSec,
		"discord.risk_approval_timeout_sec": cfg.Discord.RiskApprovalTimeoutSec,
		"discord.progress_edit_interval_ms": cfg.Discord.ProgressEditIntervalMs,

		"skills.index_max": cfg.Skills.IndexMax,
	}
	for name, p := range cfg.Subagents.Profiles {
		intFields["subagents.profiles."+name+".max_tokens"] = p.MaxTokens
		intFields["subagents.profiles."+name+".max_iter"] = p.MaxIter
		intFields["subagents.profiles."+name+".read_budget_bytes"] = p.ReadBudgetBytes
	}
	// Deterministic order so a config with multiple bad fields always reports
	// the same one first (map iteration order is randomized in Go).
	keys := make([]string, 0, len(intFields))
	for k := range intFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := nonNegative(k, intFields[k]); err != nil {
			return err
		}
	}
	if t := cfg.Discord.RouteConfidenceThreshold; t != nil && (*t <= 0 || *t > 1) {
		return fmt.Errorf("discord.route_confidence_threshold must be in (0, 1], got %v", *t)
	}
	switch cfg.Repl.Gauge {
	case "", "zones", "blocks", "braille", "ascii", "numeric":
	default:
		return fmt.Errorf("repl.gauge must be one of \"zones\", \"blocks\", \"braille\", \"ascii\", \"numeric\", got %q", cfg.Repl.Gauge)
	}
	return nil
}

// nonNegative rejects an explicit negative value for a field whose only
// sentinel is 0 ("not set") — every field validateConfig checks is a count,
// byte size, or millisecond/second duration, none of which can be negative.
func nonNegative(field string, v int) error {
	if v < 0 {
		return fmt.Errorf("%s must be positive, got %d", field, v)
	}
	return nil
}

func userConfigPath() string {
	p, err := userhome.Path("config.json")
	if err != nil {
		return ""
	}
	return p
}

func mergeConfig(base, over *Config) *Config {
	if base == nil {
		return over
	}
	if over == nil {
		return base
	}
	out := *base
	out.Backend = mergeBackend(base.Backend, over.Backend)
	out.Models = mergeModels(base.Models, over.Models)
	out.Tools = mergeTools(base.Tools, over.Tools)
	if over.Temperature != nil {
		out.Temperature = over.Temperature
	}
	out.Subagents = mergeSubagents(base.Subagents, over.Subagents)
	out.Limits = mergeLimits(base.Limits, over.Limits)
	out.Network = mergeNetwork(base.Network, over.Network)
	out.Serve = mergeServe(base.Serve, over.Serve)
	out.Repl = mergeRepl(base.Repl, over.Repl)
	out.Discord = mergeDiscord(base.Discord, over.Discord)
	out.Context = mergeContext(base.Context, over.Context)
	out.Prompt = mergePrompt(base.Prompt, over.Prompt)
	out.Skills = mergeSkills(base.Skills, over.Skills)
	out.Attribution = mergeAttribution(base.Attribution, over.Attribution)
	out.Project = mergeProject(base.Project, over.Project)
	return &out
}

// mergeProject threads project-level declarations over user-level ones,
// field-by-field like every other section: a key the project config
// names wins (a blank value still shadows the user-level key for that
// role), keys it doesn't name inherit. DeclaredProjectCommands then
// reads blanks as "not declared".
//
// EXCEPT project.trusted: it is a USER decision (issue #129) and the
// project-level (over) copy is ignored — the repository is the untrusted
// party and must not be able to mark itself trusted. Only the user-level
// config's list survives the merge.
func mergeProject(base, over ProjectConfig) ProjectConfig {
	out := base
	if len(over.Commands) > 0 {
		cmds := map[string]string{}
		for k, v := range base.Commands {
			cmds[k] = v
		}
		for k, v := range over.Commands {
			cmds[k] = v
		}
		out.Commands = cmds
	}
	out.CommandTimeoutSec = mergeIntField(base.CommandTimeoutSec, over.CommandTimeoutSec)
	out.Trusted = base.Trusted
	return out
}

// mergeIntField overrides base with over when over is non-zero — the shared
// field-by-field rule every new int config field in this audit follows (0 =
// "not set in this file", matching the pre-existing MaxTokens/Window
// convention on ModelSpec).
func mergeIntField(base, over int) int {
	if over != 0 {
		return over
	}
	return base
}

func mergeSubagentProfile(base, over SubagentProfileConfig) SubagentProfileConfig {
	return SubagentProfileConfig{
		MaxTokens:       mergeIntField(base.MaxTokens, over.MaxTokens),
		MaxIter:         mergeIntField(base.MaxIter, over.MaxIter),
		ReadBudgetBytes: mergeIntField(base.ReadBudgetBytes, over.ReadBudgetBytes),
		Model:           mergeStringField(base.Model, over.Model),
		System:          mergeStringField(base.System, over.System),
		Description:     mergeStringField(base.Description, over.Description),
		Tools:           mergeStringList(base.Tools, over.Tools),
		Thinking:        mergeEffort(base.Thinking, over.Thinking),
	}
}

func mergeEffort(base, over llm.Effort) llm.Effort {
	if over.IsZero() {
		return base
	}
	return over
}

func mergeStringField(base, over string) string {
	if over != "" {
		return over
	}
	return base
}

func mergeStringList(base, over []string) []string {
	if len(over) > 0 {
		return over
	}
	return base
}

// mergeProfiles overlays declared profiles by name, field by field, into a new
// map so neither layer's config is changed.
func mergeProfiles(base, over map[string]SubagentProfileConfig) map[string]SubagentProfileConfig {
	if len(base) == 0 && len(over) == 0 {
		return nil
	}
	out := make(map[string]SubagentProfileConfig, len(base)+len(over))
	for name, p := range base {
		out[name] = p
	}
	for name, p := range over {
		out[name] = mergeSubagentProfile(out[name], p)
	}
	return out
}

func mergeSubagents(base, over SubagentsConfig) SubagentsConfig {
	return SubagentsConfig{
		SeedBudgetTokens: mergeIntField(base.SeedBudgetTokens, over.SeedBudgetTokens),
		Study:            mergeSubagentProfile(base.Study, over.Study),
		Agent:            mergeSubagentProfile(base.Agent, over.Agent),
		Learn:            mergeSubagentProfile(base.Learn, over.Learn),
		LearnUser:        mergeSubagentProfile(base.LearnUser, over.LearnUser),
		Summarizer:       ModelJobConfig{Model: mergeStringField(base.Summarizer.Model, over.Summarizer.Model)},
		ShellRisk:        ModelJobConfig{Model: mergeStringField(base.ShellRisk.Model, over.ShellRisk.Model)},
		Profiles:         mergeProfiles(base.Profiles, over.Profiles),
	}
}

func mergeLimits(base, over LimitsConfig) LimitsConfig {
	return LimitsConfig{
		MaxToolIterations:       mergeIntField(base.MaxToolIterations, over.MaxToolIterations),
		MaxInstructionBytes:     mergeIntField(base.MaxInstructionBytes, over.MaxInstructionBytes),
		MemoryIndexCapChars:     mergeIntField(base.MemoryIndexCapChars, over.MemoryIndexCapChars),
		UserMemoryIndexCapChars: mergeIntField(base.UserMemoryIndexCapChars, over.UserMemoryIndexCapChars),
		CaptureExcerptCapChars:  mergeIntField(base.CaptureExcerptCapChars, over.CaptureExcerptCapChars),
		MaxTaskContextChars:     mergeIntField(base.MaxTaskContextChars, over.MaxTaskContextChars),
		RouteMaxOutputTokens:    mergeIntField(base.RouteMaxOutputTokens, over.RouteMaxOutputTokens),
		MaxServedModelsShown:    mergeIntField(base.MaxServedModelsShown, over.MaxServedModelsShown),
	}
}

func mergeNetwork(base, over NetworkConfig) NetworkConfig {
	return NetworkConfig{
		FleetDiscoveryTimeoutSec: mergeIntField(base.FleetDiscoveryTimeoutSec, over.FleetDiscoveryTimeoutSec),
		PreflightTimeoutSec:      mergeIntField(base.PreflightTimeoutSec, over.PreflightTimeoutSec),
		OllamaProbeTimeoutSec:    mergeIntField(base.OllamaProbeTimeoutSec, over.OllamaProbeTimeoutSec),
		CompatTimeoutSec:         mergeIntField(base.CompatTimeoutSec, over.CompatTimeoutSec),
		SelfHeal:                 mergeBoolPtr(base.SelfHeal, over.SelfHeal),
	}
}

// mergeBoolPtr is field-by-field override for optional bools: an explicit
// project-level value (non-nil) wins, else the user-level value survives.
func mergeBoolPtr(base, over *bool) *bool {
	if over != nil {
		return over
	}
	return base
}

// selfHealEnabled reports whether model self-healing is on
// (docs/model-self-healing.md) — default true when the config or the field
// is absent, mirroring deleteEnabled's posture.
func (c *Config) selfHealEnabled() bool {
	if c == nil || c.Network.SelfHeal == nil {
		return true
	}
	return *c.Network.SelfHeal
}

func mergeServe(base, over ServeConfig) ServeConfig {
	return ServeConfig{
		Port:                   mergeIntField(base.Port, over.Port),
		SessionIdleTimeoutMin:  mergeIntField(base.SessionIdleTimeoutMin, over.SessionIdleTimeoutMin),
		LoopCadenceFloorMin:    mergeIntField(base.LoopCadenceFloorMin, over.LoopCadenceFloorMin),
		LoopAutoDisableStrikes: mergeIntField(base.LoopAutoDisableStrikes, over.LoopAutoDisableStrikes),
		ProjectSessionsLimit:   mergeIntField(base.ProjectSessionsLimit, over.ProjectSessionsLimit),
	}
}

func mergeRepl(base, over ReplConfig) ReplConfig {
	gauge := base.Gauge
	if over.Gauge != "" {
		gauge = over.Gauge
	}
	return ReplConfig{
		TickerIntervalMs: mergeIntField(base.TickerIntervalMs, over.TickerIntervalMs),
		Gauge:            gauge,
		ProjectSummary:   mergeBoolPtr(base.ProjectSummary, over.ProjectSummary),
	}
}

func mergeDiscord(base, over DiscordConfig) DiscordConfig {
	out := DiscordConfig{
		TypingRefreshSec:         mergeIntField(base.TypingRefreshSec, over.TypingRefreshSec),
		RiskApprovalTimeoutSec:   mergeIntField(base.RiskApprovalTimeoutSec, over.RiskApprovalTimeoutSec),
		ProgressEditIntervalMs:   mergeIntField(base.ProgressEditIntervalMs, over.ProgressEditIntervalMs),
		RouteConfidenceThreshold: base.RouteConfidenceThreshold,
	}
	if over.RouteConfidenceThreshold != nil {
		out.RouteConfidenceThreshold = over.RouteConfidenceThreshold
	}
	return out
}

// mergeContext threads a project-level override over the user-level default,
// field-by-field like mergeDiscord's RouteConfidenceThreshold (a pointer
// override — a project config that sets one fraction doesn't clobber the
// other two from the user config).
func mergeContext(base, over ContextConfig) ContextConfig {
	out := base
	if over.TailHighFraction != nil {
		out.TailHighFraction = over.TailHighFraction
	}
	if over.TailDrainFraction != nil {
		out.TailDrainFraction = over.TailDrainFraction
	}
	if over.OutlineFraction != nil {
		out.OutlineFraction = over.OutlineFraction
	}
	if over.InTurnDemotion != nil {
		out.InTurnDemotion = over.InTurnDemotion
	}
	if over.InTurnKeepRecent != nil {
		out.InTurnKeepRecent = over.InTurnKeepRecent
	}
	if over.KeepReasoning != nil {
		out.KeepReasoning = over.KeepReasoning
	}
	return out
}

// mergeSkills overrides field-by-field like every other section, EXCEPT
// Dirs: an explicit project-level `skills.dirs` replaces the user-level list
// wholesale rather than appending to it (matching SkillsConfig.Dirs's own
// doc comment — "entirely", not merged).
func mergeSkills(base, over SkillsConfig) SkillsConfig {
	dirs := base.Dirs
	if len(over.Dirs) > 0 {
		dirs = over.Dirs
	}
	return SkillsConfig{
		Enabled:  mergeBoolPtr(base.Enabled, over.Enabled),
		IndexMax: mergeIntField(base.IndexMax, over.IndexMax),
		Dirs:     dirs,
	}
}

// mergeAttribution threads a project-level override over the user-level default,
// field-by-field. Every field is a pointer override: a set project field
// wins, an absent one inherits — so a project's explicit "" for Commit or PR
// survives the merge and disables that surface.
func mergeAttribution(base, over AttributionConfig) AttributionConfig {
	out := base
	if over.Enabled != nil {
		out.Enabled = over.Enabled
	}
	// Overriding with a non-nil pointer (including empty string) takes precedence
	if over.Commit != nil {
		out.Commit = over.Commit
	}
	// Overriding with a non-nil pointer (including empty string) takes precedence
	if over.PR != nil {
		out.PR = over.PR
	}
	if over.IncludeModel != nil {
		out.IncludeModel = over.IncludeModel
	}
	return out
}

func mergeRead(base, over ReadConfig) ReadConfig {
	return ReadConfig{
		DefaultRangeLines: mergeIntField(base.DefaultRangeLines, over.DefaultRangeLines),
		MaxRangeLines:     mergeIntField(base.MaxRangeLines, over.MaxRangeLines),
		MaxReadBytes:      mergeIntField(base.MaxReadBytes, over.MaxReadBytes),
		ImageMaxBytes:     mergeIntField(base.ImageMaxBytes, over.ImageMaxBytes),
	}
}

func mergeGrep(base, over GrepConfig) GrepConfig {
	return GrepConfig{
		MaxHits:        mergeIntField(base.MaxHits, over.MaxHits),
		LineCap:        mergeIntField(base.LineCap, over.LineCap),
		MaxOutputBytes: mergeIntField(base.MaxOutputBytes, over.MaxOutputBytes),
	}
}

func mergeFetchURL(base, over FetchURLConfig) FetchURLConfig {
	return FetchURLConfig{
		TimeoutSec:   mergeIntField(base.TimeoutSec, over.TimeoutSec),
		MaxRedirects: mergeIntField(base.MaxRedirects, over.MaxRedirects),
		MaxBodyBytes: mergeIntField(base.MaxBodyBytes, over.MaxBodyBytes),
	}
}

func mergeWebSearch(base, over WebSearchConfig) WebSearchConfig {
	return WebSearchConfig{
		DefaultMaxResults: mergeIntField(base.DefaultMaxResults, over.DefaultMaxResults),
		MaximumMaxResults: mergeIntField(base.MaximumMaxResults, over.MaximumMaxResults),
	}
}

func mergeBackend(base, over Backend) Backend {
	if over.Type != "" {
		base.Type = over.Type
	}
	if over.Endpoint != "" {
		base.Endpoint = over.Endpoint
	}
	if over.KeyEnv != "" {
		base.KeyEnv = over.KeyEnv
	}
	if over.KeyService != "" {
		base.KeyService = over.KeyService
	}
	// The routing object replaces wholesale rather than merging field by
	// field: a project pinning {order:[X], allow_fallbacks:false} must not
	// inherit a user-level `only`/`ignore` list that could contradict it.
	if !over.Provider.IsZero() {
		base.Provider = over.Provider
	}
	if over.FleetControl != "" {
		base.FleetControl = over.FleetControl
	}
	return base
}

// secretEnvNames lists every environment variable this config names as an
// API key source (backend.key_env and each models.<role>.key_env), plus the
// Discord adapter's bot token (discord.go reads it from the environment). The
// bash tool strips these from its shell's environment (internal/tools/shellenv.go)
// so a model's `env` can never copy cortex's own credential into a transcript.
func (c *Config) secretEnvNames() []string {
	out := []string{discordTokenEnv}
	if c == nil {
		return out
	}
	if c.Backend.KeyEnv != "" {
		out = append(out, c.Backend.KeyEnv)
	}
	for _, m := range c.Models {
		if m.KeyEnv != "" {
			out = append(out, m.KeyEnv)
		}
	}
	return out
}

// providerRouting is the OpenRouter provider-routing object to attach to
// every model request, or nil when none is configured or the backend is not
// OpenRouter (a local/LiteLLM endpoint must never see the unknown field).
func (c *Config) providerRouting() *llm.ProviderRouting {
	if !c.isOpenRouter() || c.Backend.Provider.IsZero() {
		return nil
	}
	return c.Backend.Provider
}

func mergeModels(base, over map[string]ModelSpec) map[string]ModelSpec {
	if len(base) == 0 {
		return over
	}
	out := make(map[string]ModelSpec, len(base)+len(over))
	for role, spec := range base {
		out[role] = spec
	}
	for role, o := range over {
		if b, ok := out[role]; ok {
			out[role] = mergeSpec(b, o)
		} else {
			out[role] = o
		}
	}
	return out
}

func mergeSpec(base, over ModelSpec) ModelSpec {
	if over.Endpoint != "" {
		base.Endpoint = over.Endpoint
	}
	if over.Model != "" {
		base.Model = over.Model
	}
	if over.Window > 0 {
		base.Window = over.Window
	}
	if over.Temperature != nil {
		base.Temperature = over.Temperature
	}
	if over.KeyEnv != "" {
		base.KeyEnv = over.KeyEnv
	}
	if over.KeyService != "" {
		base.KeyService = over.KeyService
	}
	if !over.Thinking.IsZero() {
		base.Thinking = over.Thinking
	}
	base.RequestTimeoutSec = mergeIntField(base.RequestTimeoutSec, over.RequestTimeoutSec)
	base.MaxSendAttempts = mergeIntField(base.MaxSendAttempts, over.MaxSendAttempts)
	base.RetryBackoffMs = mergeIntField(base.RetryBackoffMs, over.RetryBackoffMs)
	return base
}

func mergeTools(base, over ToolConfig) ToolConfig {
	if over.AllowDelete != nil {
		base.AllowDelete = over.AllowDelete
	}
	if over.DeleteRoot != "" {
		base.DeleteRoot = over.DeleteRoot
	}
	if over.EnableWeb != nil {
		base.EnableWeb = over.EnableWeb
	}
	if over.SteerShellReads != nil {
		base.SteerShellReads = over.SteerShellReads
	}
	if over.EnableAgent != nil {
		base.EnableAgent = over.EnableAgent
	}
	if over.EnableScan != nil {
		base.EnableScan = over.EnableScan
	}
	if over.EnableContextEvict != nil {
		base.EnableContextEvict = over.EnableContextEvict
	}
	if over.EnableContextMerge != nil {
		base.EnableContextMerge = over.EnableContextMerge
	}
	if over.EnableContextAdjustWatermarks != nil {
		base.EnableContextAdjustWatermarks = over.EnableContextAdjustWatermarks
	}
	if over.EnableEffortEscalation != nil {
		base.EnableEffortEscalation = over.EnableEffortEscalation
	}
	if over.EditFormat != "" {
		base.EditFormat = over.EditFormat
	}
	base.CurationBudgetTokens = mergeIntField(base.CurationBudgetTokens, over.CurationBudgetTokens)
	base.MaxToolOutput = mergeIntField(base.MaxToolOutput, over.MaxToolOutput)
	base.OutlineDefaultBudget = mergeIntField(base.OutlineDefaultBudget, over.OutlineDefaultBudget)
	base.Read = mergeRead(base.Read, over.Read)
	base.Grep = mergeGrep(base.Grep, over.Grep)
	base.FetchURL = mergeFetchURL(base.FetchURL, over.FetchURL)
	base.WebSearch = mergeWebSearch(base.WebSearch, over.WebSearch)
	return base
}

// effortEscalationEnabled reports whether the stuck-guard's one-shot effort
// escalation is enabled (docs/thinking-models.md §5c) — opt-in, defaulting
// off when the config or the flag itself is absent.
func (c *Config) effortEscalationEnabled() bool {
	return c != nil && c.Tools.EnableEffortEscalation != nil && *c.Tools.EnableEffortEscalation
}

// --- resolver methods -----------------------------------------------------
//
// Every method below returns the config-set value when explicit (non-zero),
// else the parameter EXACTLY matching today's hardcoded constant — so a nil
// *Config or a config that never mentions the field reproduces the old
// behavior byte-for-byte. Grouped here rather than beside each call site so
// the "what does 0/nil resolve to" answer lives in one place per field.

func resolveInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func (c *Config) maxToolIterations() int {
	if c == nil {
		return maxToolIterations
	}
	return resolveInt(c.Limits.MaxToolIterations, maxToolIterations)
}

// postEditHookMode resolves the post-edit hook's MODE (issue #129 piece 2):
// off | format | all. Precedence: the CORTEX_POST_EDIT_HOOK env var (same
// values) — env wins because it is per-process, the way every other
// CORTEX_* override does — then the merged config's tools.post_edit_hook
// (project config over user config, like every other field), then the
// default all. An unrecognized value resolves to the SAFE off (a typo must
// never enable a hook the operator did not name). Resolved once at session
// construction (NewCortexSession) and installed as the process-wide
// ceiling via tools.SetHookCeiling; a REPL /hook command may then lower the
// session below it but never raise it above it.
func (c *Config) postEditHookMode() tools.HookMode {
	if v, ok := os.LookupEnv("CORTEX_POST_EDIT_HOOK"); ok && v != "" {
		return tools.ParseHookMode(v)
	}
	if c == nil {
		return tools.HookModeAll
	}
	return tools.ParseHookMode(c.Tools.PostEditHook)
}

const (
	editFormatAuto    = "auto"
	editFormatReplace = "replace"
	editFormatPatch   = "patch"
)

// editFormatPatchFamilies are the model-id fragments of families post-trained
// on the patch envelope (the OpenAI Codex harness's apply_patch): gpt-oss,
// GPT-4.1, GPT-5 and Codex models. Matched case-insensitively anywhere in the
// id, so a provider prefix (openai/…) or a local alias (gpt-oss-20b) matches.
var editFormatPatchFamilies = []string{"gpt-oss", "gpt-4.1", "gpt-5", "codex"}

// editFormat resolves tools.edit_format for a session whose code model is
// model: an explicit "replace"/"patch" wins; "auto" or absent picks patch for
// editFormatPatchFamilies and replace otherwise.
func (c *Config) editFormat(model string) string {
	if c != nil {
		switch c.Tools.EditFormat {
		case editFormatReplace, editFormatPatch:
			return c.Tools.EditFormat
		}
	}
	id := strings.ToLower(model)
	for _, f := range editFormatPatchFamilies {
		if strings.Contains(id, f) {
			return editFormatPatch
		}
	}
	return editFormatReplace
}

func (c *Config) instructionBytesCap() int {
	if c == nil {
		return maxInstructionBytes
	}
	return resolveInt(c.Limits.MaxInstructionBytes, maxInstructionBytes)
}

func (c *Config) memoryIndexCapChars() int {
	if c == nil {
		return memoryIndexCap
	}
	return resolveInt(c.Limits.MemoryIndexCapChars, memoryIndexCap)
}

// userMemoryIndexCapChars resolves the user-tier memory index's cap,
// independently of the project-tier one — docs/cross-source-learning.md
// piece 1, config field limits.user_memory_index_cap_chars.
func (c *Config) userMemoryIndexCapChars() int {
	if c == nil {
		return userMemoryIndexCap
	}
	return resolveInt(c.Limits.UserMemoryIndexCapChars, userMemoryIndexCap)
}

func (c *Config) captureExcerptCapChars() int {
	if c == nil {
		return captureExcerptCap
	}
	return resolveInt(c.Limits.CaptureExcerptCapChars, captureExcerptCap)
}

func (c *Config) maxTaskContextChars() int {
	if c == nil {
		return shellrisk.DefaultMaxTaskContextChars
	}
	return resolveInt(c.Limits.MaxTaskContextChars, shellrisk.DefaultMaxTaskContextChars)
}

func (c *Config) routeMaxOutputTokens() int {
	if c == nil {
		return routeMaxOutputTokens
	}
	return resolveInt(c.Limits.RouteMaxOutputTokens, routeMaxOutputTokens)
}

func (c *Config) maxServedModelsShown() int {
	if c == nil {
		return maxServedModelsShown
	}
	return resolveInt(c.Limits.MaxServedModelsShown, maxServedModelsShown)
}

func (c *Config) fleetDiscoveryTimeout() time.Duration {
	if c == nil || c.Network.FleetDiscoveryTimeoutSec <= 0 {
		return defaultFleetDiscoveryTimeout
	}
	return time.Duration(c.Network.FleetDiscoveryTimeoutSec) * time.Second
}

func (c *Config) preflightTimeout() time.Duration {
	if c == nil || c.Network.PreflightTimeoutSec <= 0 {
		return defaultOpenRouterPreflightTimeout
	}
	return time.Duration(c.Network.PreflightTimeoutSec) * time.Second
}

func (c *Config) servePort(def int) int {
	if c == nil {
		return def
	}
	return resolveInt(c.Serve.Port, def)
}

func (c *Config) sessionIdleTimeout() time.Duration {
	if c == nil || c.Serve.SessionIdleTimeoutMin <= 0 {
		return defaultSessionIdleTimeout
	}
	return time.Duration(c.Serve.SessionIdleTimeoutMin) * time.Minute
}

func (c *Config) loopCadenceFloorMin() int {
	if c == nil {
		return loops.DefaultCadenceFloorMinutes
	}
	return resolveInt(c.Serve.LoopCadenceFloorMin, loops.DefaultCadenceFloorMinutes)
}

func (c *Config) loopAutoDisableStrikes() int {
	if c == nil {
		return defaultLoopAutoDisableStrikes
	}
	return resolveInt(c.Serve.LoopAutoDisableStrikes, defaultLoopAutoDisableStrikes)
}

func (c *Config) projectSessionsLimit() int {
	if c == nil {
		return defaultProjectSessionsLimit
	}
	return resolveInt(c.Serve.ProjectSessionsLimit, defaultProjectSessionsLimit)
}

func (c *Config) tickerInterval() time.Duration {
	if c == nil || c.Repl.TickerIntervalMs <= 0 {
		return time.Second
	}
	return time.Duration(c.Repl.TickerIntervalMs) * time.Millisecond
}

func (c *Config) discordTypingRefresh() time.Duration {
	if c == nil || c.Discord.TypingRefreshSec <= 0 {
		return defaultTypingRefresh
	}
	return time.Duration(c.Discord.TypingRefreshSec) * time.Second
}

func (c *Config) discordRiskApprovalTimeout() time.Duration {
	if c == nil || c.Discord.RiskApprovalTimeoutSec <= 0 {
		return defaultRiskApprovalTimeout
	}
	return time.Duration(c.Discord.RiskApprovalTimeoutSec) * time.Second
}

func (c *Config) discordProgressEditInterval() time.Duration {
	if c == nil || c.Discord.ProgressEditIntervalMs <= 0 {
		return defaultProgressEditInterval
	}
	return time.Duration(c.Discord.ProgressEditIntervalMs) * time.Millisecond
}

func (c *Config) discordRouteConfidenceThreshold() float64 {
	if c == nil || c.Discord.RouteConfidenceThreshold == nil {
		return routeConfidenceThreshold
	}
	return *c.Discord.RouteConfidenceThreshold
}

// curationBudgetTokensCfg / maxToolOutputCfg / outlineDefaultBudgetCfg /
// readCfg / grepCfg / fetchURLCfg / webSearchCfg resolve the internal/tools
// caps (curation_budget_tokens, max_tool_output, outline_default_budget,
// read.*, grep.*, fetch_url.*, web_search.*). internal/tools exposes these
// as package vars (tools.CurationBudgetTokens etc. become tools.Limits, see
// tools/limits.go) defaulting to the historical constants; NewCortexSession
// calls tools.Configure(...) once at session construction with the resolved
// values so every tool call site reads the same override without a second
// config-plumbing path into internal/tools.
func (c *Config) toolLimits() tools.Limits {
	def := tools.DefaultLimits()
	if c == nil {
		return def
	}
	return tools.Limits{
		CurationBudgetTokens: resolveInt(c.Tools.CurationBudgetTokens, def.CurationBudgetTokens),
		MaxToolOutput:        resolveInt(c.Tools.MaxToolOutput, def.MaxToolOutput),
		OutlineDefaultBudget: resolveInt(c.Tools.OutlineDefaultBudget, def.OutlineDefaultBudget),
		DefaultRangeLines:    resolveInt(c.Tools.Read.DefaultRangeLines, def.DefaultRangeLines),
		MaxRangeLines:        resolveInt(c.Tools.Read.MaxRangeLines, def.MaxRangeLines),
		MaxReadBytes:         resolveInt(c.Tools.Read.MaxReadBytes, def.MaxReadBytes),
		ImageMaxBytes:        resolveInt(c.Tools.Read.ImageMaxBytes, def.ImageMaxBytes),
		GrepMaxHits:          resolveInt(c.Tools.Grep.MaxHits, def.GrepMaxHits),
		GrepLineCap:          resolveInt(c.Tools.Grep.LineCap, def.GrepLineCap),
		GrepMaxOutputBytes:   resolveInt(c.Tools.Grep.MaxOutputBytes, def.GrepMaxOutputBytes),
		FetchTimeoutSec:      resolveInt(c.Tools.FetchURL.TimeoutSec, def.FetchTimeoutSec),
		FetchMaxRedirects:    resolveInt(c.Tools.FetchURL.MaxRedirects, def.FetchMaxRedirects),
		FetchMaxBodyBytes:    resolveInt(c.Tools.FetchURL.MaxBodyBytes, def.FetchMaxBodyBytes),
		DefaultSearchMax:     resolveInt(c.Tools.WebSearch.DefaultMaxResults, def.DefaultSearchMax),
		MaximumSearchMax:     resolveInt(c.Tools.WebSearch.MaximumMaxResults, def.MaximumSearchMax),
		HookCommandBudgetSec: resolveInt(c.Project.CommandTimeoutSec, def.HookCommandBudgetSec),
		TurnLintBudgetSec:    resolveInt(c.Project.TurnLintBudgetSec, def.TurnLintBudgetSec),
		SteerShellReads:      c.steerShellReads(),
	}
}

// steerShellReads reports whether tools.steer_shell_reads restores the bash
// tool's previous read/create steering notes. Default off: nil/absent keeps
// the current behavior (shell reads un-noted, scratch creates un-noted).
func (c *Config) steerShellReads() bool {
	return c != nil && c.Tools.SteerShellReads != nil && *c.Tools.SteerShellReads
}

// subagentBounds resolves one profile's agent.Bounds overrides
// (subagents.study / subagents.agent), starting from the profile's own
// registered defaults so an unset field falls back to the profile's shipped
// value, not a generic zero.
func (c *Config) subagentBounds(role string, def agent.Bounds) agent.Bounds {
	if c == nil {
		return def
	}
	pc := c.subagentConfig(role)
	def.MaxTokens = resolveInt(pc.MaxTokens, def.MaxTokens)
	def.MaxIter = resolveInt(pc.MaxIter, def.MaxIter)
	def.ReadBudgetBytes = resolveInt(pc.ReadBudgetBytes, def.ReadBudgetBytes)
	return def
}

// tailHighWatermark / tailDrainWatermark / outlineBudget resolve the two-zone
// working set's three fractions (docs/context-architecture.md, docs/configuration.md's
// `context.*` section) against a resolved window w. Per ContextConfig's doc
// comment: an unset field falls back to the ORIGINAL integer-division
// expression (w/2, w/3, w/8) verbatim — NOT `int(float64(w) * defaultFraction)`
// — so omitted config reproduces today's watermarks bit-for-bit; only an
// EXPLICIT fraction switches to float math.
func (c *Config) tailHighWatermark(w int) int {
	if c == nil || c.Context.TailHighFraction == nil {
		return w / 2
	}
	return int(float64(w) * *c.Context.TailHighFraction)
}

func (c *Config) tailDrainWatermark(w int) int {
	if c == nil || c.Context.TailDrainFraction == nil {
		return w / 3
	}
	return int(float64(w) * *c.Context.TailDrainFraction)
}

func (c *Config) outlineBudget(w int) int {
	if c == nil || c.Context.OutlineFraction == nil {
		return w / 8
	}
	return int(float64(w) * *c.Context.OutlineFraction)
}

func (c *Config) seedBudget() int {
	if c == nil {
		return tools.StudySeedBudget
	}
	return resolveInt(c.Subagents.SeedBudgetTokens, tools.StudySeedBudget)
}

// mergePrompt overlays prompt.* field-by-field: a set field in the project
// config wins over the user config, empty preserves.
func mergePrompt(base, over PromptConfig) PromptConfig {
	out := base
	if over.File != "" {
		out.File = over.File
	}
	if over.Append != "" {
		out.Append = over.Append
	}
	return out
}

// skillsIndexMaxDefault is how many discovered skills the turn-start index
// lists before falling back to an "N more omitted" line — config-overridable
// via skills.index_max (cmd/cortex/skills.go).
const skillsIndexMaxDefault = 20

// projectSummaryEnabled reports whether startup asks the model to summarize
// the project (repl.project_summary). Nil/absent means off.
func (c *Config) projectSummaryEnabled() bool {
	return c != nil && c.Repl.ProjectSummary != nil && *c.Repl.ProjectSummary
}

// skillsEnabled reports whether Agent Skills discovery+injection is on.
// Nil/absent means enabled — an availability kill-switch, not consent,
// matching scanEnabled/deleteEnabled's posture.
func (c *Config) skillsEnabled() bool {
	if c == nil || c.Skills.Enabled == nil {
		return true
	}
	return *c.Skills.Enabled
}

// skillsIndexMax resolves skills.index_max, falling back to
// skillsIndexMaxDefault when unset.
func (c *Config) skillsIndexMax() int {
	if c == nil {
		return skillsIndexMaxDefault
	}
	return resolveInt(c.Skills.IndexMax, skillsIndexMaxDefault)
}

// skillsDirsOverride returns skills.dirs verbatim; nil c or an empty list
// means "use the four defaults" (cmd/cortex/skills.go's skillsDirs).
func (c *Config) skillsDirsOverride() []string {
	if c == nil {
		return nil
	}
	return c.Skills.Dirs
}

// attributionEnabled reports whether attribution is on. Nil/absent means
// enabled — an availability kill-switch, not consent.
func (c *Config) attributionEnabled() bool {
	if c == nil || c.Attribution.Enabled == nil {
		return true
	}
	return *c.Attribution.Enabled
}

// attributionCommit returns the commit trailer, with the model name
// substituted for the "<model>" token. It is nil-safe: a nil config behaves
// like an empty one (attribution enabled, default template). Returns "" when
// attribution is disabled or the commit template is explicitly "".
func (c *Config) attributionCommit(model string) string {
	if c == nil {
		c = &Config{}
	}
	// Check if attribution is enabled (nil/absent = enabled)
	if !c.attributionEnabled() {
		return ""
	}

	// Use default commit template if not set
	commit := "Co-Authored-By: Cortex (<model>)"
	if c.Attribution.Commit != nil {
		// An explicit "" disables commit attribution only.
		if *c.Attribution.Commit == "" {
			return ""
		}
		commit = *c.Attribution.Commit
	}

	if model != "" && (c.Attribution.IncludeModel == nil || *c.Attribution.IncludeModel) {
		return strings.ReplaceAll(commit, "<model>", model)
	}
	// Model excluded (include_model=false) or unknown (zero-config fleet
	// default): drop the placeholder — the conventional " (<model>)" form
	// first, then any bare token — so no literal "<model>" lands in a commit.
	commit = strings.ReplaceAll(commit, " (<model>)", "")
	return strings.TrimSpace(strings.ReplaceAll(commit, "<model>", ""))
}

// attributionPR returns the PR footer. It is nil-safe like
// attributionCommit. Returns "" when attribution is disabled or the PR
// footer is explicitly ""; the default footer is "Generated with Cortex".
func (c *Config) attributionPR() string {
	if c == nil {
		c = &Config{}
	}
	// Check if attribution is enabled (nil/absent = enabled)
	if !c.attributionEnabled() {
		return ""
	}

	// Use default PR footer if not set
	pr := "Generated with Cortex"
	if c.Attribution.PR != nil {
		// An explicit "" disables PR attribution only.
		if *c.Attribution.PR == "" {
			return ""
		}
		pr = *c.Attribution.PR
	}
	return pr
}
