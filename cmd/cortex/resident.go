package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/dereksantos/cortex/internal/journal"
)

// resident.go makes a session start on a model that is actually up (issue
// #323). A fleet router such as switchboard refuses a request for a model it
// hasn't loaded, so a config that names a swapped-out model would fail on its
// first request. The router describes itself in HEAD responses:
//
//	HEAD /              x-fleet, x-fleet-default, x-fleet-slots ("cuda=m1, igpu=~m2")
//	HEAD /v1/models/<m> x-model-state: ready | loading | loadable | down (404: unknown)
//
// The switch is for this session only, always printed, and never written to
// config. A backend without x-fleet is left alone, and network.self_heal=false
// turns this off along with every other automatic model change: a benchmark must
// fail on a missing model, not measure a different one.

// fleetHead sends one HEAD request; ok is false on any transport failure.
func fleetHead(ctx context.Context, endpoint, key, path string) (h http.Header, status int, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, fleetDiscoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(endpoint, "/")+path, nil)
	if err != nil {
		return nil, 0, false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, false
	}
	_ = res.Body.Close()
	return res.Header, res.StatusCode, true
}

// modelState reads one model's state: the router's word for it, "unknown" for
// a model it doesn't serve, or "" when it didn't say.
func modelState(ctx context.Context, endpoint, key, model string) string {
	h, status, ok := fleetHead(ctx, endpoint, key, "/v1/models/"+url.PathEscape(model))
	switch {
	case !ok:
		return ""
	case status == http.StatusNotFound:
		return "unknown"
	}
	return h.Get("x-model-state")
}

// residentCandidates lists what the router says is up: its default first, then
// whatever each slot holds ("~m" is still loading, "-" is empty).
func residentCandidates(h http.Header) []string {
	var out []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && m != "-" && !strings.HasPrefix(m, "~") && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	add(h.Get("x-fleet-default"))
	for _, slot := range strings.Split(h.Get("x-fleet-slots"), ",") {
		_, m, _ := strings.Cut(slot, "=")
		add(m)
	}
	return out
}

// useResidentModels checks the code model and every pinned helper model against
// the router. A code model that isn't up is replaced by a coder that is; a
// helper pin that isn't up is dropped, so the job follows the code model. It
// returns the bindings to use and edits cfg's pins, which belong to this
// session alone.
func useResidentModels(ctx context.Context, w io.Writer, cfg *Config, fleet Fleet, code, study ModelSpec, journalDir string) (ModelSpec, ModelSpec) {
	if cfg == nil || cfg.isOpenRouter() || !cfg.selfHealEnabled() || len(fleet) == 0 {
		return code, study
	}
	endpoint, key := cfg.backendEndpoint(), cfg.backendKey()
	h, _, ok := fleetHead(ctx, endpoint, key, "/")
	if !ok || h.Get("x-fleet") == "" {
		return code, study
	}
	states := map[string]string{}
	state := func(m string) string {
		if s, seen := states[m]; seen {
			return s
		}
		states[m] = modelState(ctx, endpoint, key, m)
		return states[m]
	}
	// Only a definite answer moves anything; "" (no answer) leaves the choice alone.
	notUp := func(m string) bool { s := state(m); return s != "" && s != "ready" }

	if code.Endpoint == endpoint && (code.Model == "" || notUp(code.Model)) {
		switch pick := residentCoder(h, fleet, state); {
		case code.Model != "" && state(code.Model) == "loading":
			printStartupWarning(w, fmt.Sprintf("note: %s is still loading on the fleet; requests answer once it's ready", code.Model))
		case pick != "":
			if code.Model != "" {
				_ = appendModelSubstitution(journalDir, journal.ModelSubstitutionPayload{
					Role: roleCode, Old: code.Model, New: pick, Reason: "not loaded on the fleet (" + state(code.Model) + ")"})
				printStartupWarning(w, fmt.Sprintf("note: %s isn't loaded on the fleet (%s), so this session uses %s. Your config is unchanged; /model %s switches back.", code.Model, state(code.Model), pick, code.Model))
			}
			code.Model, code.Window, code.Vision = pick, 0, nil
			code = applyFleet(code, fleet)
		case code.Model != "":
			printStartupWarning(w, fmt.Sprintf("warning: %s isn't loaded on the fleet (%s), and no other coding model is up; /model can load one", code.Model, state(code.Model)))
		}
	}

	dropped := func(what, model string) {
		printStartupWarning(w, fmt.Sprintf("note: %s is pinned to %s, which isn't up on the fleet (%s); using the code model instead", what, model, state(model)))
	}
	if study.Model != "" && study.Endpoint == endpoint && notUp(study.Model) {
		dropped("models.study", study.Model)
		study = ModelSpec{}
	}
	for _, job := range cfg.pinnedJobs() {
		if m := cfg.jobModel(job); notUp(m) {
			dropped("subagents."+job, m)
			cfg.clearJobModel(job)
		}
	}
	return code, study
}

// residentCoder picks the model to stand in for the code model: the first
// candidate that is ready and that the fleet calls a coder. A fleet's other
// loaded models (a judge, an embedder) can't do this job.
func residentCoder(h http.Header, fleet Fleet, state func(string) string) string {
	for _, m := range residentCandidates(h) {
		if role := fleet[m].Role; (role == "" || role == rolePolicies[roleCode].tag) && state(m) == "ready" {
			return m
		}
	}
	return ""
}
