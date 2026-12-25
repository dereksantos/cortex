package main

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/dereksantos/cortex/internal/agent"
	"github.com/dereksantos/cortex/internal/tools"
)

// subagent_profiles.go applies the "subagents" config section to subagent
// profiles (issue #327): overrides on the built-ins, and new profiles declared
// under subagents.profiles, each offered to the coder as a tool. Everything is
// resolved from the session's own config on a copy of the profile; the
// package-level built-ins and the process-wide registry never change, so
// sessions with different configs (serve, discord) can't affect each other.

// declaredBounds are a declared profile's defaults: Study's, since most will be
// read-only researchers too. MaxTokens must never be zero (the runaway backstop).
var declaredBounds = agent.Bounds{MaxTokens: 8_192, MaxIter: 12, ReadBudgetBytes: 96_000}

// profileNamePattern keeps a declared name valid as a tool name on every backend.
var profileNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

// subagentConfig returns the config block for a profile's role.
func (c *Config) subagentConfig(role string) SubagentProfileConfig {
	if c == nil {
		return SubagentProfileConfig{}
	}
	switch role {
	case roleStudy:
		return c.Subagents.Study
	case tools.FunctionAgent:
		return c.Subagents.Agent
	case roleLearn:
		return c.Subagents.Learn
	case roleLearnUser:
		return c.Subagents.LearnUser
	}
	return c.Subagents.Profiles[role]
}

// declaredProfileNames lists subagents.profiles in name order.
func (c *Config) declaredProfileNames() []string {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.Subagents.Profiles))
	for name := range c.Subagents.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// declareProfile builds the profile one subagents.profiles entry describes.
func declareProfile(name string, pc SubagentProfileConfig) (tools.Subagent, error) {
	if !profileNamePattern.MatchString(name) {
		return tools.Subagent{}, fmt.Errorf("name must be lowercase letters, digits and underscores, starting with a letter")
	}
	for _, t := range tools.All {
		if t.Function.Name == name {
			return tools.Subagent{}, fmt.Errorf("the name is already a tool")
		}
	}
	if name == roleLearn || name == roleLearnUser {
		return tools.Subagent{}, fmt.Errorf("the name is a built-in subagent; configure it as subagents.%s", name)
	}
	if strings.TrimSpace(pc.System) == "" {
		return tools.Subagent{}, fmt.Errorf("system is required")
	}
	if strings.TrimSpace(pc.Description) == "" {
		return tools.Subagent{}, fmt.Errorf("description is required: it's how the coder knows when to use it")
	}
	if len(pc.Tools) == 0 {
		return tools.Subagent{}, fmt.Errorf("tools is required")
	}
	granted, err := tools.GrantTools(pc.Tools)
	if err != nil {
		return tools.Subagent{}, err
	}
	return tools.Subagent{
		Name:         name,
		Role:         name,
		System:       pc.System,
		Tools:        granted,
		Bounds:       declaredBounds,
		Declaration:  tools.NewProfileTool(name, pc.Description),
		Seed:         tools.StudySeed,
		PathOptional: true,
	}, nil
}

// declaredProfile resolves one config-declared profile by name; ok is false for
// a name config doesn't declare or declares wrongly (offerDeclaredProfiles has
// already warned about the latter).
func (cs *CortexSession) declaredProfile(name string) (tools.Subagent, bool) {
	if cs == nil || cs.Config == nil {
		return tools.Subagent{}, false
	}
	pc, ok := cs.Config.Subagents.Profiles[name]
	if !ok {
		return tools.Subagent{}, false
	}
	sa, err := declareProfile(name, pc)
	return sa, err == nil
}

// SubagentProfile satisfies tools.ProfileResolver: a declared profile, or a
// built-in with this session's overrides applied.
func (cs *CortexSession) SubagentProfile(name string) (tools.Subagent, bool) {
	sa, ok := cs.declaredProfile(name)
	if !ok {
		if sa, ok = tools.Lookup(name); !ok {
			return tools.Subagent{}, false
		}
	}
	return cs.configuredProfile(sa), true
}

// configuredProfile applies the config block for sa to a copy of it. Applying
// it twice changes nothing, so the tool-call path (SubagentProfile) and the
// direct callers (runSubagentStats: study-eval, learn) can share it.
func (cs *CortexSession) configuredProfile(sa tools.Subagent) tools.Subagent {
	sa.Bounds = cs.Config.subagentBounds(sa.Role, sa.Bounds)
	pc := cs.Config.subagentConfig(sa.Role)
	if sa.Model == "" { // a per-call model has already been stamped
		sa.Model = pc.Model
	}
	if sa.Role != roleStudy && sa.Role != tools.FunctionAgent {
		return sa
	}
	if strings.TrimSpace(pc.System) != "" {
		sa.System = pc.System
	}
	// Bad names were reported at startup; the built-in toolset stays. A study
	// that was handed mutating tools loses them while the agent is disabled.
	if granted, err := tools.GrantTools(pc.Tools); err == nil && len(granted) > 0 {
		if sa.Role == tools.FunctionAgent || !tools.Mutates(granted) || cs.IsToolEnabled(tools.FunctionAgent) {
			sa.Tools = granted
		}
	}
	return sa
}

// offerDeclaredProfiles adds each valid declared profile's tool to the coder's
// toolset, in name order so the prompt prefix stays stable, and warns once
// about every setting it can't honor. A bad profile never blocks a session.
func (cs *CortexSession) offerDeclaredProfiles(w io.Writer) {
	if cs.Config == nil {
		return
	}
	warn := func(name string, err error) {
		printStartupWarning(w, fmt.Sprintf("warning: ignoring subagents.%s: %v", name, err))
	}
	sub := cs.Config.Subagents
	for _, b := range []struct {
		name string
		pc   SubagentProfileConfig
	}{{roleStudy, sub.Study}, {tools.FunctionAgent, sub.Agent}} {
		if _, err := tools.GrantTools(b.pc.Tools); err != nil {
			warn(b.name+".tools", err)
		}
	}
	for _, b := range []struct {
		name string
		pc   SubagentProfileConfig
	}{{roleLearn, sub.Learn}, {roleLearnUser, sub.LearnUser}} {
		if b.pc.System != "" || len(b.pc.Tools) > 0 {
			warn(b.name, fmt.Errorf("system and tools can't be changed for this one; its model and bounds can"))
		}
	}
	for _, name := range cs.Config.declaredProfileNames() {
		sa, err := declareProfile(name, sub.Profiles[name])
		if err != nil {
			warn("profiles."+name, err)
			continue
		}
		cs.Request.Tools = append(cs.Request.Tools, sa.AsTool())
	}
}
