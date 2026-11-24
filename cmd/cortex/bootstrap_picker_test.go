package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dereksantos/cortex/internal/lineedit"
	"github.com/dereksantos/cortex/internal/style"
)

func plainLines(p *serverPicker) []string {
	var out []string
	for _, l := range p.Lines(0) {
		out = append(out, strings.TrimRight(style.Strip(l), " "))
	}
	return out
}

// pickerDetection is three hosts: Ollama here (recommended, tested), a
// router on chatterbox that needs a key, and vLLM on gibson.
func pickerDetection() localDetection {
	ollama := localServer{
		Spec: localServerSpec{Kind: kindOllama, Name: "Ollama", Root: "http://localhost:11434", Origin: "this machine"},
		Models: []localModel{
			{ID: "llama3.2:3b", ParamsB: 3.2},
			{ID: "qwen2.5-coder:14b", ParamsB: 14.8},
			{ID: "nomic-embed-text", Embedding: true},
		},
	}
	keyed := localServer{
		Spec:     localServerSpec{Kind: kindOpenAI, Name: "an OpenAI-compatible server", Root: "http://chatterbox:4000", Host: "chatterbox", Origin: "ssh config", Remote: true},
		NeedsKey: true,
	}
	vllm := localServer{
		Spec:   localServerSpec{Kind: kindVLLM, Name: "vLLM", Root: "http://100.123.88.86:8000", Host: "gibson", Origin: "tailscale", Remote: true},
		Models: []localModel{{ID: "Qwen3-Coder-30B", ParamsB: 30, ServedContext: 65536}},
	}
	offer := localOffer{Spec: ollama.Spec, BaseModel: "qwen2.5-coder:14b", Model: "qwen2.5-coder:14b", Window: 32768}
	return localDetection{
		Offer:   &offer,
		Servers: []localServer{keyed, ollama, vllm},
		Tested:  map[string]smokeResult{smokeKey("http://localhost:11434", "qwen2.5-coder:14b"): {OK: true, Took: 400 * time.Millisecond}},
		Checked: 30,
		Took:    300 * time.Millisecond,
	}
}

// TestServerPickerLayout: the recommended server leads (so Enter alone
// takes it), each host is named once per group, columns align, embeddings
// are hidden, and status says tested / remote / needs a key.
func TestServerPickerLayout(t *testing.T) {
	p := newServerPicker(pickerDetection(), mediumTier(), nil)
	p.SetCursor(0)
	want := []string{
		"> this machine             Ollama :11434  qwen2.5-coder:14b       14.8B  recommended · ok 0.4s",
		"                                          llama3.2:3b              3.2B",
		"  chatterbox (ssh config)  server :4000   —                              needs a key",
		"  gibson (tailscale)       vLLM :8000     Qwen3-Coder-30B    64k    30B  remote",
	}
	got := plainLines(p)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(p.Title(), "30 checked in 0.3s") {
		t.Errorf("title = %q", p.Title())
	}

	p.SetFilter("gibson")
	got = plainLines(p)
	if len(got) != 1 || !strings.Contains(got[0], "gibson (tailscale)") {
		t.Errorf("filtered = %q, want the gibson row with its host shown", got)
	}
	if r, ok := p.SelectedRow(); !ok || r.model.ID != "Qwen3-Coder-30B" {
		t.Errorf("selected = %+v %v", r, ok)
	}
}

// scriptedPicker answers each picker opening with the row whose plain text
// contains the next needle (Enter), or "" for ESC. It records each screen.
type scriptedPicker struct {
	needles []string
	screens [][]string
}

func (s *scriptedPicker) open(v lineedit.View) error {
	p := v.(*serverPicker)
	lines := plainLines(p)
	s.screens = append(s.screens, lines)
	if len(s.needles) == 0 {
		return nil
	}
	needle := s.needles[0]
	s.needles = s.needles[1:]
	if needle == "" {
		return nil // ESC
	}
	for i, l := range lines {
		if strings.Contains(l, needle) {
			p.SetCursor(i)
			p.Accept()
			return nil
		}
	}
	return nil
}

// keyedRouter is an OpenAI server that wants "Bearer good" on every call.
func keyedRouter(t *testing.T, sawKey *string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"missing or wrong Bearer key"}}`))
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "qwen3.8-27b"}, {"id": "north"}}})
		case "/v1/chat/completions":
			*sawKey = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestPickerKeyFlow: Enter on the server that needs a key asks for it; a
// wrong key is refused and the picker returns; the right one lists the
// server's models; picking one tries it with the key, and the key is saved
// to the keychain service the config names.
func TestPickerKeyFlow(t *testing.T) {
	withRealSmoke(t)
	var sawKey string
	root := keyedRouter(t, &sawKey)
	var stored [2]string
	origStore := storeBackendKey
	storeBackendKey = func(service, key string) error { stored = [2]string{service, key}; return nil }
	t.Cleanup(func() { storeBackendKey = origStore })

	det := localDetection{
		Servers: []localServer{{Spec: localServerSpec{Kind: kindOpenAI, Name: "an OpenAI-compatible server", Root: root, Host: "chatterbox", Origin: "ssh config", Remote: true}, NeedsKey: true}},
		Checked: 10,
	}
	keys := []string{"bad", "good"}
	var prompts []string
	sp := &scriptedPicker{needles: []string{"needs a key", "needs a key", "qwen3.8-27b"}}
	var out strings.Builder
	stage := localServerStage{
		Detection: det, Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(),
		Picker: sp.open,
		ReadKey: func(p string) string {
			prompts = append(prompts, p)
			k := keys[0]
			keys = keys[1:]
			return k
		},
	}
	rb, ok := stage.Probe()
	if !ok {
		t.Fatalf("not seated; out %q", out.String())
	}
	if len(prompts) != 2 || !strings.Contains(prompts[0], "API key for an OpenAI-compatible server on chatterbox") {
		t.Errorf("prompts = %q", prompts)
	}
	if !strings.Contains(out.String(), "refused that key") {
		t.Errorf("out = %q, want the refusal", out.String())
	}
	if len(sp.screens) != 3 || !strings.Contains(strings.Join(sp.screens[2], "\n"), "north") {
		t.Errorf("third screen = %q, want the server's models", sp.screens[len(sp.screens)-1])
	}
	if sawKey != "Bearer good" {
		t.Errorf("test request Authorization = %q", sawKey)
	}
	wantService := backendKeyService(root)
	if rb.Model != "qwen3.8-27b" || rb.KeyService != wantService || rb.Endpoint != root+"/v1" || rb.Source != "openai-network" {
		t.Errorf("resolved %+v", rb)
	}
	if stored != [2]string{wantService, "good"} {
		t.Errorf("stored %q", stored)
	}
	if !strings.Contains(out.String(), "your prompts and code will be sent to it") {
		t.Errorf("out = %q, want the remote notice", out.String())
	}
}

// TestPickerFailedTestReopens: a model whose test request fails is marked
// on the next screen and nothing is seated until a working one is picked;
// ESC skips setup's server stage entirely.
func TestPickerFailedTestReopens(t *testing.T) {
	withRealSmoke(t)
	good := chatServer(t, "good-coder", http.StatusOK, nil)
	bad := chatServer(t, "bad-coder", http.StatusInternalServerError, nil)
	det := localDetection{Servers: []localServer{
		{Spec: localServerSpec{Kind: kindOpenAI, Root: bad}, Models: []localModel{{ID: "bad-coder"}}},
		{Spec: localServerSpec{Kind: kindOpenAI, Root: good}, Models: []localModel{{ID: "good-coder"}}},
	}}
	sp := &scriptedPicker{needles: []string{"bad-coder", "good-coder"}}
	var out strings.Builder
	stage := localServerStage{Detection: det, Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(), Picker: sp.open}
	rb, ok := stage.Probe()
	if !ok || rb.Model != "good-coder" {
		t.Fatalf("seated %v %+v; out %q", ok, rb, out.String())
	}
	if !strings.Contains(strings.Join(sp.screens[1], "\n"), "bad-coder") || !strings.Contains(strings.Join(sp.screens[1], "\n"), "failed: POST") {
		t.Errorf("second screen = %q, want bad-coder marked failed", sp.screens[1])
	}

	esc := &scriptedPicker{needles: []string{""}}
	stage = localServerStage{Detection: det, Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(), Picker: esc.open}
	if _, ok := stage.Probe(); ok {
		t.Error("ESC seated a backend")
	}
}

func TestBackendKeyService(t *testing.T) {
	for root, want := range map[string]string{
		"http://chatterbox:4000":    "cortex-backend-chatterbox-4000",
		"http://[fd7a::1]:8000":     "cortex-backend-fd7a-1-8000",
		"http://Gibson.ts.net:8000": "cortex-backend-gibson.ts.net-8000",
	} {
		if got := backendKeyService(root); got != want {
			t.Errorf("%s: got %q, want %q", root, got, want)
		}
	}
}

// TestPickerHostedRow: with an OpenRouter key set up, OpenRouter is the
// first, recommended row (Enter keeps today's default), the best server
// found is labeled as such, picking a server seats it instead, and ESC
// keeps OpenRouter.
func TestPickerHostedRow(t *testing.T) {
	withRealSmoke(t)
	good := chatServer(t, "good-coder", http.StatusOK, nil)
	hosted := &ResolvedBackend{Source: "openrouter-keychain", Backend: "openrouter", Endpoint: openRouterEndpoint, Model: "vendor/free-coder:free", Window: 131072}
	det := localDetection{Servers: []localServer{{Spec: localServerSpec{Kind: kindOpenAI, Root: good}, Models: []localModel{{ID: "good-coder"}}}}}
	offer := localOffer{Spec: det.Servers[0].Spec, BaseModel: "good-coder", Model: "good-coder"}
	det.Offer = &offer

	lines := plainLines(newServerPicker(det, mediumTier(), hosted))
	if !strings.HasPrefix(lines[0], "> openrouter.ai") || !strings.Contains(lines[0], "vendor/free-coder:free") ||
		!strings.Contains(lines[0], "128k") || !strings.Contains(lines[0], "recommended · hosted") {
		t.Errorf("first row = %q", lines[0])
	}
	if !strings.Contains(lines[1], "best found") || strings.Contains(lines[1], "recommended") {
		t.Errorf("second row = %q", lines[1])
	}

	for _, tt := range []struct {
		name, needle, wantModel string
	}{
		{"enter keeps openrouter", "openrouter.ai", "vendor/free-coder:free"},
		{"a server instead", "good-coder", "good-coder"},
		{"esc keeps openrouter", "", "vendor/free-coder:free"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sp := &scriptedPicker{needles: []string{tt.needle}}
			var out strings.Builder
			stage := localServerStage{Detection: det, Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(), Picker: sp.open, Hosted: hosted}
			rb, ok := stage.Probe()
			if !ok || rb.Model != tt.wantModel {
				t.Errorf("seated %v %+v, want %s; out %q", ok, rb, tt.wantModel, out.String())
			}
		})
	}
}

// TestBootstrapRunPickerOffersKeyAsRow drives the whole first run: with a
// key and a server, the key does not win before the picker shows; the pick
// is what gets saved.
func TestBootstrapRunPickerOffersKeyAsRow(t *testing.T) {
	withRealSmoke(t)
	cfgPath := isolateBootstrap(t)
	good := chatServer(t, "good-coder", http.StatusOK, nil)
	sp := &scriptedPicker{needles: []string{"good-coder"}}
	var out, errOut strings.Builder
	rb, outcome := bootstrapRun{
		Interactive: true, In: strings.NewReader(""), Out: &out, Err: &errOut, ConfigPath: cfgPath,
		Specs: []localServerSpec{{Kind: kindAuto, Root: good}}, Tier: mediumTier(),
		Key: fixedKeyProbe{"openrouter-keychain"}, Client: &http.Client{}, Picker: sp.open,
	}.run()
	if outcome != outcomePersisted || rb.Model != "good-coder" {
		t.Fatalf("outcome %v %+v; out %q err %q", outcome, rb, out.String(), errOut.String())
	}
	if len(sp.screens) != 1 || !strings.Contains(sp.screens[0][0], "openrouter.ai") {
		t.Errorf("screens = %q, want OpenRouter as the first row", sp.screens)
	}
	if !strings.Contains(out.String(), "cortex: using good-coder at "+good+"/v1") {
		t.Errorf("out = %q", out.String())
	}
}

type fixedKeyProbe struct{ source string }

func (f fixedKeyProbe) Probe() (string, bool) { return f.source, true }
