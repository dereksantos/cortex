package main

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
)

// model_jobs.go decides which model each helper job runs on. There is one
// answer for all of them: the coder's live model, so a job always lands on a
// model that is actually loaded and follows /model. Two things override it:
//
//  1. subagents.<name>.model pins one job.
//  2. The deprecated models.study block (cs.Study) still binds the five jobs
//     that used to share the study role, so an existing config keeps working.

// Job names for the two helper calls that aren't tool-using subagents. They
// double as their config keys under "subagents".
const (
	jobSummarizer = "summarizer"
	jobShellRisk  = "shell_risk"
)

// sharedStudyJobs are the jobs the retired study role used to bind together.
var sharedStudyJobs = []string{roleStudy, roleLearn, roleLearnUser, jobSummarizer, jobShellRisk}

// jobModel returns the model config pins for a job, or "".
func (c *Config) jobModel(job string) string {
	if c == nil {
		return ""
	}
	switch job {
	case jobSummarizer:
		return c.Subagents.Summarizer.Model
	case jobShellRisk:
		return c.Subagents.ShellRisk.Model
	}
	return c.subagentConfig(job).Model
}

// pinnedJobs lists the jobs with a model of their own.
func (c *Config) pinnedJobs() []string {
	var out []string
	for _, job := range append([]string{roleStudy, "agent", roleLearn, roleLearnUser, jobSummarizer, jobShellRisk}, c.declaredProfileNames()...) {
		if c.jobModel(job) != "" {
			out = append(out, job)
		}
	}
	return out
}

// clearJobModel removes a job's pin from this in-memory config.
func (c *Config) clearJobModel(job string) {
	switch job {
	case roleStudy:
		c.Subagents.Study.Model = ""
	case "agent":
		c.Subagents.Agent.Model = ""
	case roleLearn:
		c.Subagents.Learn.Model = ""
	case roleLearnUser:
		c.Subagents.LearnUser.Model = ""
	case jobSummarizer:
		c.Subagents.Summarizer.Model = ""
	case jobShellRisk:
		c.Subagents.ShellRisk.Model = ""
	default:
		if p, ok := c.Subagents.Profiles[job]; ok {
			p.Model = ""
			c.Subagents.Profiles[job] = p
		}
	}
}

// usesLegacyStudy reports whether job is still bound by models.study.
func (cs *CortexSession) usesLegacyStudy(job string) bool {
	if cs.Study.Model == "" || cs.Config.jobModel(job) != "" {
		return false
	}
	return slices.Contains(sharedStudyJobs, job)
}

// shownRoles lists the models.<role> bindings worth showing, by name. The
// retired study role appears only while config still sets it.
func (c *Config) shownRoles() []string {
	roles := []string{roleCode, roleEmbed}
	if c != nil && c.Models[roleStudy].Model != "" {
		roles = append(roles, roleStudy)
	}
	return roles
}

// jobBinding is where a helper call goes.
type jobBinding struct {
	Endpoint, Model, Key string
	Window               int
	Temperature          float64
	Timeout              time.Duration
}

// bindingFor resolves the binding a job runs on right now.
func (cs *CortexSession) bindingFor(job string) jobBinding {
	if cs.usesLegacyStudy(job) || cs.Request == nil {
		return jobBinding{
			Endpoint: cs.Study.Endpoint, Model: cs.Study.Model, Key: resolveKey(cs.Study), Window: cs.Study.Window,
			Temperature: cs.Study.temperature(defaultTemperature), Timeout: cs.Study.timeout(requestTimeout),
		}
	}
	b := jobBinding{
		Endpoint: cs.Request.BaseURL, Model: cs.Request.Model, Key: cs.Request.APIKey, Window: cs.windowSize(),
		Temperature: cs.Request.Temperature, Timeout: cs.Request.Timeout,
	}
	if m := cs.Config.jobModel(job); m != "" && m != b.Model {
		b.Model = m
		b.Window = cs.Fleet[m].MaxInput
	}
	if b.Timeout <= 0 {
		b.Timeout = requestTimeout
	}
	return b
}

// jobNames lists every helper job, built-in ones first.
func (cs *CortexSession) jobNames() []string {
	jobs := []string{roleStudy, "agent", roleLearn, roleLearnUser, jobSummarizer, jobShellRisk}
	return append(jobs, cs.Config.declaredProfileNames()...)
}

// ownBinding returns a job's binding and whether it differs from the coder's.
func (cs *CortexSession) ownBinding(job string) (jobBinding, bool) {
	b := cs.bindingFor(job)
	return b, b.Model != cs.Request.Model || b.Endpoint != cs.Request.BaseURL
}

// jobsOn lists the jobs bound to model by something other than the default.
func (cs *CortexSession) jobsOn(model string) []string {
	var out []string
	for _, job := range cs.jobNames() {
		if b, own := cs.ownBinding(job); own && b.Model == model {
			out = append(out, job)
		}
	}
	return out
}

// describeBindings is the text /model shows: the code model, then any job that
// runs on something else, grouped by model.
func (cs *CortexSession) describeBindings() string {
	var b strings.Builder
	fmt.Fprintf(&b, "code: %s @ %s", cs.Request.Model, cs.Request.BaseURL)
	groups := map[string][]string{}
	var order []string
	for _, job := range cs.jobNames() {
		jb, own := cs.ownBinding(job)
		if !own {
			continue
		}
		where := jb.Model + " @ " + jb.Endpoint
		if groups[where] == nil {
			order = append(order, where)
		}
		groups[where] = append(groups[where], job)
	}
	for _, where := range order {
		fmt.Fprintf(&b, "\n%s: %s", strings.Join(groups[where], ", "), where)
	}
	if len(order) == 0 {
		b.WriteString("\nsubagents and helpers run on the code model")
	}
	return b.String()
}

// warnSharedSwapGroup warns about each model pinned for a helper job that
// shares a swap slot with the code model: they would evict each other every
// turn. Jobs on the code model itself can't.
func warnSharedSwapGroup(w io.Writer, cfg *Config, fleet Fleet, code, study ModelSpec) {
	pins := map[string][]string{}
	for _, job := range append(append([]string{}, sharedStudyJobs...), append([]string{"agent"}, cfg.declaredProfileNames()...)...) {
		if m := cfg.jobModel(job); m != "" {
			pins[m] = append(pins[m], job)
		} else if study.Model != "" && slices.Contains(sharedStudyJobs, job) {
			pins[study.Model] = append(pins[study.Model], job)
		}
	}
	models := make([]string, 0, len(pins))
	for m := range pins {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, m := range models {
		if g := sharedSwapGroup(fleet, code, ModelSpec{Model: m}); g != "" {
			printStartupWarning(w, fmt.Sprintf("warning: code (%s) and %s (%s) share swap_group %q — they evict each other every turn; drop the pin or route it to different silicon", code.Model, strings.Join(pins[m], ", "), m, g))
		}
	}
}
