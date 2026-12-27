package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// visionServer answers each path in routes with its body and 404s the rest.
func visionServer(t *testing.T, routes map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func verdict(v *bool) string {
	switch {
	case v == nil:
		return "unstated"
	case *v:
		return "yes"
	}
	return "no"
}

func TestServerVision(t *testing.T) {
	const lmList = `{"data":[{"id":"see","type":"vlm"},{"id":"read","type":"llm"}]}`
	tests := []struct {
		name, backend, model string
		routes               map[string]string
		want                 string
	}{
		{"llama.cpp with a projector", "llamacpp", "m", map[string]string{"/props": `{"modalities":{"vision":true,"audio":false}}`}, "yes"},
		{"llama.cpp without one", "llamacpp", "m", map[string]string{"/props": `{"modalities":{"vision":false,"audio":false}}`}, "no"},
		{"older llama.cpp says nothing", "llamacpp", "m", map[string]string{"/props": `{}`}, "unstated"},
		{"ollama vision model", "ollama", "m", map[string]string{"/api/show": `{"capabilities":["completion","vision"]}`}, "yes"},
		{"ollama text model", "ollama", "m", map[string]string{"/api/show": `{"capabilities":["completion","tools"]}`}, "no"},
		{"older ollama says nothing", "ollama", "m", map[string]string{"/api/show": `{}`}, "unstated"},
		{"lm studio vlm", "lmstudio", "see", map[string]string{"/api/v0/models": lmList}, "yes"},
		{"lm studio llm", "lmstudio", "read", map[string]string{"/api/v0/models": lmList}, "no"},
		{"lm studio unlisted", "lmstudio", "other", map[string]string{"/api/v0/models": lmList}, "unstated"},
		{"untyped backend that is llama.cpp", "", "m", map[string]string{"/props": `{"modalities":{"vision":true}}`}, "yes"},
		{"untyped backend that is not", "", "m", nil, "unstated"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := visionServer(t, tt.routes)
			cfg := &Config{Backend: Backend{Type: tt.backend, Endpoint: srv.URL}}
			got := serverVision(context.Background(), srv.Client(), cfg, nil, srv.URL+"/v1", "", tt.model)
			if verdict(got) != tt.want {
				t.Errorf("serverVision = %s, want %s", verdict(got), tt.want)
			}
		})
	}
}

func TestRouterStatesVisionPerModel(t *testing.T) {
	srv := visionServer(t, map[string]string{"/model/info": `{"data":[
		{"model_name":"see","model_info":{"supports_vision":true}},
		{"model_name":"read","model_info":{"supports_vision":false}},
		{"model_name":"quiet","model_info":{"supports_vision":null}}]}`})
	fleet := discoverFleet(context.Background(), srv.URL, "")
	cfg := &Config{Backend: Backend{Type: "switchboard", Endpoint: srv.URL}}
	for model, want := range map[string]string{"see": "yes", "read": "no", "quiet": "unstated", "missing": "unstated"} {
		if got := serverVision(context.Background(), srv.Client(), cfg, fleet, srv.URL, "", model); verdict(got) != want {
			t.Errorf("%s = %s, want %s", model, verdict(got), want)
		}
	}

	// A /model switch follows the router's statement in both directions.
	cs := &CortexSession{Config: cfg, Fleet: fleet, Request: CortexArgs{}.Request()}
	for _, step := range []struct {
		model string
		want  bool
	}{{"see", true}, {"read", false}, {"see", true}, {"quiet", false}} {
		cs.SetModel(step.model)
		if cs.Request.Vision != step.want {
			t.Errorf("after switching to %s: Vision=%v, want %v", step.model, cs.Request.Vision, step.want)
		}
	}
}

func TestConfigVisionBeatsTheServer(t *testing.T) {
	srv := visionServer(t, map[string]string{"/props": `{"modalities":{"vision":true}}`})
	no := false
	cfg := &Config{
		Backend: Backend{Type: "llamacpp", Endpoint: srv.URL},
		Models:  map[string]ModelSpec{roleCode: {Model: "m", Vision: &no}},
	}
	spec := cfg.resolveBinding(roleCode, nil)
	applyServerVision(context.Background(), srv.Client(), cfg, nil, &spec)
	if spec.VisionEnabled() {
		t.Error("startup: explicit vision:false must win over the server")
	}
	cs := &CortexSession{Config: cfg, Request: CortexArgs{}.Request()}
	cs.Request.BaseURL = srv.URL
	cs.SetModel("m")
	if cs.Request.Vision {
		t.Error("/model: explicit vision:false must win over the server")
	}
	cs.SetModel("other")
	if !cs.Request.Vision {
		t.Error("/model to a model config says nothing about should follow the server")
	}
}
