package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// routes serves fixed JSON bodies by path (status 200), 404 for the rest.
// A route whose value is an int answers that status with an empty body.
func routes(t *testing.T, r map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		v, ok := r[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		if code, isCode := v.(int); isCode {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// keyedServer refuses /v1/models the way switchboard and LiteLLM do: 401
// with an OpenAI-style JSON error.
func keyedServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"missing or wrong Bearer key","type":"authentication_error"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDiscoveryHosts: /etc/hosts, ssh config, and online Tailscale peers
// (sorted), kept apart from this machine's own names, deduplicated, loopback and git hosts and
// wildcards dropped — and the same inputs always give the same list.
func TestDiscoveryHosts(t *testing.T) {
	dir := t.TempDir()
	env := discoveryEnv{
		EtcHosts: writeFile(t, dir, "hosts", `
127.0.0.1   localhost
::1         localhost
255.255.255.255 broadcasthost
192.168.1.40  gpubox gpubox.lan   # the 3090
10.0.0.9      shared
`),
		SSHConfig: writeFile(t, dir, "ssh_config", `
Host *
  ServerAliveInterval 30
Host github.com
  User git
Host chatterbox cb
  HostName 192.168.1.50
  User derek
Host shared
Host work-*
  User me
Match host foo
  HostName ignored.example
Host=tunnel
  HostName=jump
`),
		DockerEnv: filepath.Join(dir, "no-dockerenv"),
		Tailscale: func(context.Context) ([]byte, error) {
			return []byte(`{"Peer":{
				"k2":{"DNSName":"zeta.tail1.ts.net.","HostName":"zeta","Online":true},
				"k1":{"DNSName":"gibson.tail1.ts.net.","HostName":"gibson","TailscaleIPs":["fd7a:115c::5","100.70.1.2"],"Online":true},
				"k3":{"DNSName":"off.tail1.ts.net.","HostName":"off","Online":false},
				"k4":{"DNSName":"","HostName":"noname","TailscaleIPs":["100.64.0.7"],"Online":true}}}`), nil
		},
	}
	want := []discoveryHost{
		{Addr: "gpubox", Origin: "/etc/hosts", Remote: true},
		{Addr: "shared", Origin: "/etc/hosts", Remote: true},
		{Addr: "192.168.1.50", Label: "chatterbox", Origin: "ssh config", Remote: true},
		{Addr: "jump", Label: "tunnel", Origin: "ssh config", Remote: true},
		{Addr: "100.64.0.7", Label: "noname", Origin: "tailscale", Remote: true},
		{Addr: "100.70.1.2", Label: "gibson", Origin: "tailscale", Remote: true},
		{Addr: "zeta.tail1.ts.net", Label: "zeta", Origin: "tailscale", Remote: true},
	}
	if got := thisMachineHosts(env); fmt.Sprint(got) != fmt.Sprint([]discoveryHost{{Addr: "localhost", Origin: "this machine"}}) {
		t.Errorf("this machine = %v, want only localhost", got)
	}
	for run := 0; run < 3; run++ {
		got := otherHosts(t.Context(), env)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("run %d:\n got %v\nwant %v", run, got, want)
		}
	}

	t.Run("same address is one host", func(t *testing.T) {
		env := env
		env.Resolve = func(_ context.Context, host string) ([]string, error) {
			switch host {
			case "gpubox":
				return []string{"192.168.1.50"}, nil // same box as chatterbox's HostName
			case "shared":
				return []string{"127.0.0.1"}, nil // loopback: this machine again
			case "jump":
				return nil, errors.New("no such host")
			}
			return []string{"100.64.9." + fmt.Sprint(len(host))}, nil
		}
		got := otherHosts(t.Context(), env)
		var addrs []string
		for _, h := range got {
			addrs = append(addrs, h.Addr+"/"+h.label())
		}
		want := "gpubox/chatterbox 100.64.0.7/noname 100.70.1.2/gibson zeta.tail1.ts.net/zeta"
		if strings.Join(addrs, " ") != want {
			t.Errorf("got  %s\nwant %s", strings.Join(addrs, " "), want)
		}
	})
	t.Run("docker host is local", func(t *testing.T) {
		env := discoveryEnv{DockerEnv: writeFile(t, t.TempDir(), ".dockerenv", "")}
		got := thisMachineHosts(env)
		if len(got) != 2 || got[1].Addr != "host.docker.internal" || got[1].Remote {
			t.Errorf("got %v, want localhost then a local host.docker.internal", got)
		}
	})
	t.Run("tailscale failure is no peers", func(t *testing.T) {
		env := discoveryEnv{Tailscale: func(context.Context) ([]byte, error) { return nil, errors.New("not running") }}
		if got := otherHosts(t.Context(), env); len(got) != 0 {
			t.Errorf("got %v, want no hosts", got)
		}
	})
	t.Run("remote hosts are capped", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < maxDiscoveryHosts+10; i++ {
			fmt.Fprintf(&b, "10.1.0.%d host%02d\n", i+1, i)
		}
		env := discoveryEnv{EtcHosts: writeFile(t, t.TempDir(), "hosts", b.String())}
		if got := otherHosts(t.Context(), env); len(got) != maxDiscoveryHosts {
			t.Errorf("got %d hosts, want %d", len(got), maxDiscoveryHosts)
		}
	})
}

// TestDiscoverySpecs: host-major, ports in table order, remote carried.
func TestDiscoverySpecs(t *testing.T) {
	specs := discoverySpecs([]discoveryHost{
		{Addr: "localhost", Origin: "this machine"},
		{Addr: "100.64.0.7", Label: "gibson", Origin: "tailscale", Remote: true},
	})
	if len(specs) != 2*len(discoveryPorts) {
		t.Fatalf("got %d specs, want %d", len(specs), 2*len(discoveryPorts))
	}
	if specs[0].Root != "http://localhost:11434" || specs[0].Remote || specs[0].Kind != kindAuto {
		t.Errorf("first spec = %+v, want local auto localhost:11434", specs[0])
	}
	second := specs[len(discoveryPorts)]
	if second.Root != "http://100.64.0.7:11434" || !second.Remote || second.Host != "gibson" || second.Origin != "tailscale" {
		t.Errorf("first remote spec = %+v", second)
	}
	v6 := discoverySpecs([]discoveryHost{{Addr: "fd7a::1"}})
	if v6[0].Root != "http://[fd7a::1]:11434" {
		t.Errorf("IPv6 root = %q", v6[0].Root)
	}
}

// TestFingerprintServer: each server is told apart by what it answers.
func TestFingerprintServer(t *testing.T) {
	tests := []struct {
		name     string
		root     func(t *testing.T) string
		ok       bool
		kind     localServerKind
		needsKey bool
		models   int
		served   int
	}{
		{"ollama", func(t *testing.T) string { return standardOllama().server(t).URL }, true, kindOllama, false, 4, 0},
		{"lm studio", func(t *testing.T) string {
			return routes(t, map[string]any{"/api/v0/models": map[string]any{"data": []map[string]any{{"id": "qwen2.5-coder-7b-instruct", "type": "llm"}}}})
		}, true, kindLMStudio, false, 1, 0},
		{"llama.cpp", func(t *testing.T) string {
			return routes(t, map[string]any{
				"/v1/models": map[string]any{"data": []map[string]any{{"id": "m.gguf", "meta": map[string]any{"n_params": 7e9}}}},
				"/props":     map[string]any{"default_generation_settings": map[string]any{"n_ctx": 32768}},
			})
		}, true, kindLlamaCpp, false, 1, 32768},
		{"vllm", func(t *testing.T) string {
			return routes(t, map[string]any{"/v1/models": map[string]any{"data": []map[string]any{{"id": "Qwen/Qwen3-Coder-30B", "owned_by": "vllm", "max_model_len": 65536}}}})
		}, true, kindVLLM, false, 1, 65536},
		{"generic", func(t *testing.T) string {
			return routes(t, map[string]any{"/v1/models": map[string]any{"data": []map[string]any{{"id": "coder"}}}})
		}, true, kindOpenAI, false, 1, 0},
		{"needs a key", func(t *testing.T) string { return keyedServer(t) }, true, kindOpenAI, true, 0, 0},
		{"bare 403 is not an API", func(t *testing.T) string { return routes(t, map[string]any{"/v1/models": http.StatusForbidden}) }, false, "", false, 0, 0},
		{"some other web server", func(t *testing.T) string { return routes(t, map[string]any{"/": "hello"}) }, false, "", false, 0, 0},
		{"nothing listening", closedURL, false, "", false, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ok := fingerprintServer(t.Context(), &http.Client{}, localServerSpec{Kind: kindAuto, Root: tt.root(t)})
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tt.ok, s)
			}
			if !ok {
				return
			}
			if s.Spec.Kind != tt.kind || s.NeedsKey != tt.needsKey || len(s.Models) != tt.models {
				t.Errorf("got kind %q needsKey %v models %d, want %q %v %d", s.Spec.Kind, s.NeedsKey, len(s.Models), tt.kind, tt.needsKey, tt.models)
			}
			if tt.served > 0 && s.Models[0].ServedContext != tt.served {
				t.Errorf("served context = %d, want %d", s.Models[0].ServedContext, tt.served)
			}
		})
	}
}

// chatServer is a generic OpenAI server listing one model whose chat
// endpoint answers status (200 with one choice when status is 200).
func chatServer(t *testing.T, model string, status int, calls *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/v1/chat/completions":
			if calls != nil {
				calls.Add(1)
			}
			var body struct {
				Model     string `json:"model"`
				MaxTokens int    `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Model != model || body.MaxTokens != 1 {
				http.Error(w, "bad test request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(status)
			if status == http.StatusOK {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func withRealSmoke(t *testing.T) {
	t.Helper()
	orig := smokeOffer
	smokeOffer = chatSmoke
	t.Cleanup(func() { smokeOffer = orig })
}

// TestDetectLocalTriesBeforeOffering: a server whose test request fails is
// skipped with a hint, the next one is offered, a server needing a key only
// gets a hint, and a remote server's model is not held to this machine's
// RAM cap. The pick is the same on every run.
func TestDetectLocalTriesBeforeOffering(t *testing.T) {
	withRealSmoke(t)
	var brokenCalls atomic.Int32
	keyed := keyedServer(t)
	broken := chatServer(t, "qwen2.5-coder-7b", http.StatusInternalServerError, &brokenCalls)
	remote := chatServer(t, "qwen3-coder-480b", http.StatusOK, nil)
	specs := []localServerSpec{
		{Kind: kindAuto, Root: keyed},
		{Kind: kindAuto, Root: broken},
		{Kind: kindAuto, Root: closedURL(t)},
		{Kind: kindAuto, Root: remote, Host: "gibson", Origin: "tailscale", Remote: true},
	}
	var first string
	for run := 0; run < 3; run++ {
		var progress strings.Builder
		det := detectLocal(t.Context(), &http.Client{}, specs, mediumTier(), &progress)
		if det.Offer == nil {
			t.Fatalf("run %d: no offer; hints %q", run, det.Hints)
		}
		o := det.Offer
		if o.BaseModel != "qwen3-coder-480b" || !o.Spec.Remote || o.Source() != "openai-network" {
			t.Fatalf("run %d: offer %+v (source %s), want the remote 480b", run, o, o.Source())
		}
		if !strings.Contains(progress.String(), "trying qwen2.5-coder-7b on a model server (:") ||
			!strings.Contains(progress.String(), "trying qwen3-coder-480b on a model server on gibson (:") {
			t.Errorf("progress = %q", progress.String())
		}
		if first == "" {
			first = o.Model
		} else if o.Model != first {
			t.Errorf("run %d picked %s, run 0 picked %s", run, o.Model, first)
		}
	}
	if brokenCalls.Load() != 3 {
		t.Errorf("broken server got %d test requests, want 1 per run", brokenCalls.Load())
	}

	det := detectLocal(t.Context(), &http.Client{}, specs[:3], mediumTier(), nil)
	if det.Offer != nil {
		t.Fatalf("offer %+v, want none without the remote", det.Offer)
	}
	all := strings.Join(det.Hints, "\n")
	for _, want := range []string{"needs an API key", "a test request failed"} {
		if !strings.Contains(all, want) {
			t.Errorf("hints %q, want one containing %q", det.Hints, want)
		}
	}
}

// TestLocalServerStageRemoteNeedsYes: a server on another machine is never
// seated headless, and interactively only on an explicit yes (default no).
func TestLocalServerStageRemoteNeedsYes(t *testing.T) {
	offer := localOffer{
		Spec:      localServerSpec{Kind: kindOpenAI, Name: "a model server", Root: "http://100.64.0.7:8000", Host: "gibson", Origin: "tailscale", Remote: true},
		BaseModel: "coder", Model: "coder", Window: 32768,
	}
	tests := []struct {
		name        string
		interactive bool
		input       string
		seated      bool
		outHas      string
	}{
		{"headless", false, "", false, "on another machine. Run cortex in a terminal once to confirm it, or set CORTEX_BACKEND=http://100.64.0.7:8000/v1"},
		{"enter means no", true, "\n", false, "Skipped a model server on gibson (:8000)."},
		{"n", true, "n\n", false, "Skipped"},
		{"yes", true, "y\n", true, "your prompts and code will be sent to it. Use it? [y/N]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			stage := localServerStage{Detection: localDetection{Offer: &offer}, Interactive: tt.interactive, In: strings.NewReader(tt.input), Out: &out, Client: &http.Client{}}
			rb, ok := stage.Probe()
			if ok != tt.seated {
				t.Fatalf("seated = %v, want %v (out %q)", ok, tt.seated, out.String())
			}
			if !strings.Contains(out.String(), tt.outHas) {
				t.Errorf("out = %q, want to contain %q", out.String(), tt.outHas)
			}
			if ok && (rb.Source != "openai-network" || rb.Endpoint != "http://100.64.0.7:8000/v1" || rb.Model != "coder") {
				t.Errorf("resolved %+v", rb)
			}
		})
	}
}

// TestRouterContextsAndRemoteWindow: a LiteLLM-style router's /model/info
// gives each model its context size, and a remote server's window is that
// size — not this machine's RAM-tier window (32k on the 16 GiB tier).
func TestRouterContextsAndRemoteWindow(t *testing.T) {
	root := routes(t, map[string]any{
		"/v1/models": map[string]any{"data": []map[string]any{{"id": "qwen3.8-27b"}, {"id": "devstral"}}},
		"/model/info": map[string]any{"data": []map[string]any{
			{"model_name": "qwen3.8-27b", "model_info": map[string]any{"max_input_tokens": 131072}},
			{"model_name": "devstral", "model_info": map[string]any{"max_input_tokens": 32768}},
		}},
	})
	s, ok := fingerprintServer(t.Context(), &http.Client{}, localServerSpec{Kind: kindAuto, Root: root})
	if !ok || len(s.Models) != 2 || s.Models[0].ContextLength != 131072 || s.Models[1].ContextLength != 32768 {
		t.Fatalf("fingerprint = %+v %v", s, ok)
	}
	tier := mediumTier()
	for _, tt := range []struct {
		name   string
		remote bool
		want   int
	}{
		{"remote: the server's window", true, 131072},
		{"this machine: capped by the RAM tier", false, tier.Code.Window},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := s
			srv.Spec.Remote = tt.remote
			srv.Models = s.Models[:1]
			o, ok := offerFor(t.Context(), &http.Client{}, srv, tier)
			if !ok || o.Window != tt.want {
				t.Errorf("window = %d (%v), want %d", o.Window, ok, tt.want)
			}
		})
	}
}
