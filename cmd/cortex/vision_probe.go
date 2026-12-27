package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// vision_probe.go asks a non-OpenRouter backend whether the bound model takes
// images. OpenRouter's catalog states it (applyCatalogVision); a local server
// states it too, in one of four places:
//
//   - a model router (LiteLLM, switchboard): `supports_vision` in /model/info
//   - Ollama: "vision" in /api/show's capabilities
//   - LM Studio: type "vlm" in /api/v0/models
//   - llama.cpp: modalities.vision in /props, which is false when the server
//     was started without the model's image projector, whatever the model
//     itself could do
//
// A server that says nothing leaves the verdict unset, which reads as "no".

// visionProbeTimeout bounds the whole question; a local server answers in
// milliseconds, and an unreachable one must not hold up a session start.
const visionProbeTimeout = 2 * time.Second

// serverVision returns what the backend states about model's image support,
// or nil when it states nothing.
func serverVision(ctx context.Context, client *http.Client, cfg *Config, fleet Fleet, endpoint, key, model string) *bool {
	if cfg == nil || cfg.isOpenRouter() || model == "" {
		return nil
	}
	if fleet != nil {
		// A router fronts many servers, so only its own listing can speak for
		// one model.
		return fleet[model].Vision
	}
	if cfg.Backend.Endpoint == "" || endpoint == "" {
		return nil // the zero-config default endpoint: nothing was set up to ask
	}
	ctx, cancel := context.WithTimeout(ctx, visionProbeTimeout)
	defer cancel()
	root := strings.TrimSuffix(strings.TrimRight(endpoint, "/"), "/v1")

	switch localServerKind(strings.ToLower(cfg.backendType())) {
	case kindOllama:
		info, err := ollamaShow(ctx, client, root, model)
		if err != nil || info.Capabilities == nil {
			return nil
		}
		v := false
		for _, c := range info.Capabilities {
			v = v || c == "vision"
		}
		return &v
	case kindLMStudio:
		var list struct {
			Data []struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"data"`
		}
		if !getJSONWithKey(ctx, client, root+"/api/v0/models", key, &list) {
			return nil
		}
		for _, m := range list.Data {
			if m.ID == model && m.Type != "" {
				v := m.Type == "vlm"
				return &v
			}
		}
		return nil
	default:
		// llama.cpp, or a type this code doesn't know. /props exists only on
		// llama.cpp, which serves its one model under any requested name.
		var props struct {
			Modalities struct {
				Vision *bool `json:"vision"`
			} `json:"modalities"`
		}
		if !getJSONWithKey(ctx, client, root+"/props", key, &props) {
			return nil
		}
		return props.Modalities.Vision
	}
}

// getJSONWithKey is getJSON with an optional bearer key; false means no
// usable answer.
func getJSONWithKey(ctx context.Context, client *http.Client, url, key string, v any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(v) == nil
}

// applyServerVision settles a binding's vision verdict from its server. An
// explicit `models.<role>.vision` arrives already set and is left alone.
func applyServerVision(ctx context.Context, client *http.Client, cfg *Config, fleet Fleet, spec *ModelSpec) {
	if spec == nil || spec.Vision != nil {
		return
	}
	spec.Vision = serverVision(ctx, client, cfg, fleet, spec.Endpoint, resolveKey(*spec), spec.Model)
}

// visionFor is the verdict for a /model switch: visionForModel's order, with
// the server's own statement standing in for the catalog off OpenRouter.
func (cs *CortexSession) visionFor(model string) bool {
	if cs.Request != nil && !cfgDeclaresVisionFor(cs.Config, roleCode, model) {
		if v := serverVision(context.Background(), httpClient, cs.Config, cs.Fleet, cs.Request.BaseURL, cs.Request.APIKey, model); v != nil {
			return *v
		}
	}
	return visionForModel(cs.Config, cs.catalog, model)
}
