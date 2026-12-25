package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeRouter answers HEAD the way switchboard does. An empty fleet header
// makes it an ordinary backend.
func fakeRouter(t *testing.T, fleet, slots, def string, states map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if m, ok := strings.CutPrefix(r.URL.Path, "/v1/models/"); ok {
			if states[m] == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("x-model-state", states[m])
			return
		}
		if fleet != "" {
			w.Header().Set("x-fleet", fleet)
			w.Header().Set("x-fleet-slots", slots)
			w.Header().Set("x-fleet-default", def)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUseResidentModels(t *testing.T) {
	t.Setenv("RESIDENT_TEST_KEY", "k")
	fleet := Fleet{
		"big":   {MaxInput: 200_000, Role: "coder", ThinkingMode: "hybrid"},
		"small": {MaxInput: 32_000, Role: "coder"},
		"judge": {MaxInput: 8_000, Role: "reasoner"},
		"tiny":  {MaxInput: 4_000, Role: "reasoner"},
	}
	off := false
	cases := []struct {
		name       string
		noFleet    bool
		slots, def string
		states     map[string]string
		selfHeal   *bool
		study      string // subagents.study.model
		wantModel  string
		wantWindow int
		wantStudy  string
		wantNote   string // "" means silent
	}{
		{name: "up: untouched", slots: "gpu=big", def: "big", states: map[string]string{"big": "ready"}, wantModel: "big", wantWindow: 64_000},
		{name: "swapped out: the router's default", slots: "gpu=small", def: "small", states: map[string]string{"big": "loadable", "small": "ready"},
			wantModel: "small", wantWindow: 32_000, wantNote: "big isn't loaded on the fleet (loadable), so this session uses small"},
		{name: "default is down: a loaded coder, never a judge", slots: "npu=judge, gpu=small", def: "gone", states: map[string]string{"big": "down", "judge": "ready", "small": "ready"},
			wantModel: "small", wantWindow: 32_000, wantNote: "uses small"},
		{name: "unknown to the router", slots: "gpu=small", def: "small", states: map[string]string{"small": "ready"},
			wantModel: "small", wantWindow: 32_000, wantNote: "(unknown)"},
		{name: "nothing else is up: keep it and say so", slots: "gpu=-", def: "small", states: map[string]string{"big": "loadable", "small": "loadable"},
			wantModel: "big", wantWindow: 64_000, wantNote: "no other coding model is up"},
		{name: "loading: wait for it", slots: "gpu=~big", def: "small", states: map[string]string{"big": "loading", "small": "ready"},
			wantModel: "big", wantWindow: 64_000, wantNote: "still loading"},
		{name: "not a fleet router", noFleet: true, wantModel: "big", wantWindow: 64_000},
		{name: "self_heal off", slots: "gpu=small", def: "small", states: map[string]string{"big": "loadable", "small": "ready"}, selfHeal: &off,
			wantModel: "big", wantWindow: 64_000},
		{name: "helper pin down: follows the code model", slots: "gpu=big", def: "big", states: map[string]string{"big": "ready", "tiny": "down"}, study: "tiny",
			wantModel: "big", wantWindow: 64_000, wantNote: "subagents.study is pinned to tiny"},
		{name: "helper pin up: kept", slots: "gpu=big", def: "big", states: map[string]string{"big": "ready", "tiny": "ready"}, study: "tiny",
			wantModel: "big", wantWindow: 64_000, wantStudy: "tiny"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "switchboard/0.4.0"
			if tc.noFleet {
				name = ""
			}
			srv := fakeRouter(t, name, tc.slots, tc.def, tc.states)
			cfg := &Config{
				Backend:   Backend{Type: "switchboard", Endpoint: srv.URL, KeyEnv: "RESIDENT_TEST_KEY"},
				Models:    map[string]ModelSpec{roleCode: {Model: "big", Window: 64_000}},
				Network:   NetworkConfig{SelfHeal: tc.selfHeal},
				Subagents: SubagentsConfig{Study: SubagentProfileConfig{Model: tc.study}},
			}
			var notes bytes.Buffer
			code, _ := useResidentModels(context.Background(), &notes, cfg, fleet, cfg.resolveBinding(roleCode, fleet), ModelSpec{}, t.TempDir())
			if code.Model != tc.wantModel || code.Window != tc.wantWindow {
				t.Errorf("code = %s window %d, want %s window %d", code.Model, code.Window, tc.wantModel, tc.wantWindow)
			}
			if got := cfg.jobModel(roleStudy); got != tc.wantStudy {
				t.Errorf("study pin = %q, want %q", got, tc.wantStudy)
			}
			if (tc.wantNote == "") != (notes.Len() == 0) || !strings.Contains(notes.String(), tc.wantNote) {
				t.Errorf("notes = %q, want %q", notes.String(), tc.wantNote)
			}
		})
	}
}

// TestResidentRouterUnreachable: no answer is not evidence that a model is down.
func TestResidentRouterUnreachable(t *testing.T) {
	cfg := &Config{Backend: Backend{Endpoint: "http://127.0.0.1:1"}}
	in := ModelSpec{Model: "big", Endpoint: "http://127.0.0.1:1"}
	var notes bytes.Buffer
	if got, _ := useResidentModels(context.Background(), &notes, cfg, Fleet{"big": {}}, in, ModelSpec{}, t.TempDir()); got.Model != "big" || notes.Len() != 0 {
		t.Errorf("got %s, notes %q", got.Model, notes.String())
	}
}
