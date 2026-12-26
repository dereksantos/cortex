// bootstrap_discover.go — where the first-run local-server stage looks
// (bootstrap_local.go), and how it tells what answered.
//
// First run looks on this machine only: localhost, and host.docker.internal
// inside a container. Other machines are contacted only when the user asks for
// it (the picker's "look on my other hosts" row, or a yes to the plain
// question), because opening connections to every host someone has an ssh entry
// for can look like a port scan on a network they don't own. Until then their
// names aren't read either. When asked, the hosts are names this machine
// already knows, in a fixed order —
//
//  1. non-loopback names in /etc/hosts;
//  2. Host entries in ~/.ssh/config (no wildcards; git hosts skipped);
//  3. online Tailscale peers (`tailscale status --json`), sorted by name.
//
// Every host is crossed with one fixed port list and probed concurrently under
// the stage's one listing deadline. The ports are the defaults common inference servers ship with
// (discoveryPorts). A candidate is identified by what it answers, not by its
// port: Ollama's /api/tags, LM Studio's /api/v0/models, llama.cpp's /props,
// then a plain OpenAI /v1/models (vLLM is told apart by owned_by). A 401/403
// there is a server that needs an API key: it is reported, never seated.
//
// The same machine with the same servers always yields the same ordered
// candidate list, so the pick is deterministic: this machine first, then
// hosts in source order, ports in table order. A remote pick is never used
// without a yes (bootstrap_local.go's localServerStage).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// discoveryPort is one default port and the server usually behind it (for
// the display name only; the kind itself comes from fingerprintServer).
type discoveryPort struct {
	Port  int
	Usual string
}

// discoveryPorts are the ports probed on every host, in precedence order.
var discoveryPorts = []discoveryPort{
	{11434, "Ollama"},
	{1234, "LM Studio"},
	{8080, "llama.cpp / LocalAI / MLX"},
	{4000, "LiteLLM"},
	{8000, "vLLM"},
	{30000, "SGLang"},
	{5000, "TabbyAPI"},
	{5001, "KoboldCpp"},
	{1337, "Jan"},
	{52415, "exo"},
}

// maxDiscoveryHosts caps the remote host list so the probe stays a small,
// bounded set of connections (hosts × ports) on a machine with a long
// ssh_config or a large tailnet.
const maxDiscoveryHosts = 24

// tailscaleTimeout bounds the `tailscale status --json` call.
const tailscaleTimeout = 1500 * time.Millisecond

// gitHostSuffixes are ssh_config hosts that are code hosting, never an
// inference server; probing them only spends the deadline.
var gitHostSuffixes = []string{"github.com", "gitlab.com", "bitbucket.org", "dev.azure.com", "visualstudio.com", "sr.ht", "codeberg.org"}

// discoveryHost is one host to probe.
type discoveryHost struct {
	// Addr is what goes in the URL: a DNS name or an IP literal.
	Addr string
	// Label is the name shown to the user ("gibson"), Addr when unset.
	Label string
	// Origin names where the host came from ("ssh config", "tailscale").
	Origin string
	// Remote is false for this machine (localhost, the Docker host).
	Remote bool
}

func (h discoveryHost) label() string {
	if h.Label != "" {
		return h.Label
	}
	return h.Addr
}

// discoveryEnv is everything discoveryHosts reads, so tests drive it with
// fixtures instead of this machine's files and tailnet.
type discoveryEnv struct {
	EtcHosts  string // path to the hosts file ("" skips)
	SSHConfig string // path to the ssh client config ("" skips)
	DockerEnv string // path whose existence means "inside a container" ("" skips)
	// Tailscale returns `tailscale status --json` output; nil skips.
	Tailscale func(ctx context.Context) ([]byte, error)
	// Resolve looks a host up (net.Resolver.LookupHost). Remote hosts that
	// share an address are one host, and a name that resolves to nothing
	// is dropped (it could not be reached anyway). nil skips both.
	Resolve func(ctx context.Context, host string) ([]string, error)
}

// resolveTimeout bounds resolving the remote host list (all hosts at once).
const resolveTimeout = time.Second

// productionDiscoveryEnv reads this machine.
func productionDiscoveryEnv() discoveryEnv {
	env := discoveryEnv{EtcHosts: "/etc/hosts", DockerEnv: "/.dockerenv", Tailscale: runTailscaleStatus, Resolve: net.DefaultResolver.LookupHost}
	if runtime.GOOS == "windows" {
		env.EtcHosts = filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts")
		env.DockerEnv = ""
	}
	if home, err := os.UserHomeDir(); err == nil {
		env.SSHConfig = filepath.Join(home, ".ssh", "config")
	}
	return env
}

// thisMachineSpecs is the production candidate list for every first run
// (bootstrap_wire.go).
func thisMachineSpecs() []localServerSpec {
	return discoverySpecs(thisMachineHosts(productionDiscoveryEnv()))
}

// otherHostSpecs is the candidate list for the user's other machines. Calling
// it reads their names (and asks Tailscale); it is only called on request.
func otherHostSpecs() []localServerSpec {
	return discoverySpecs(otherHosts(context.Background(), productionDiscoveryEnv()))
}

// thisMachineHosts lists the names this machine answers to.
func thisMachineHosts(env discoveryEnv) []discoveryHost {
	hosts := []discoveryHost{{Addr: "localhost", Origin: "this machine"}}
	if env.DockerEnv != "" && pathExists(env.DockerEnv) {
		hosts = append(hosts, discoveryHost{Addr: "host.docker.internal", Origin: "the Docker host"})
	}
	return hosts
}

// otherHosts lists the user's other machines, deduplicated, in source order.
func otherHosts(ctx context.Context, env discoveryEnv) []discoveryHost {
	var remote []discoveryHost
	remote = append(remote, etcHostsNames(env.EtcHosts)...)
	remote = append(remote, sshConfigHosts(env.SSHConfig)...)
	if env.Tailscale != nil {
		if out, err := env.Tailscale(ctx); err == nil {
			remote = append(remote, tailscalePeers(out)...)
		}
	}
	seen := map[string]bool{}
	for _, h := range thisMachineHosts(env) {
		seen[strings.ToLower(h.Addr)] = true
	}
	var uniq []discoveryHost
	for _, h := range remote {
		key := strings.ToLower(h.Addr)
		if seen[key] || isLoopbackName(key) {
			continue
		}
		seen[key] = true
		h.Remote = true
		uniq = append(uniq, h)
	}
	uniq = dedupeByAddress(ctx, uniq, env.Resolve)
	if len(uniq) > maxDiscoveryHosts {
		uniq = uniq[:maxDiscoveryHosts]
	}
	return uniq
}

// dedupeByAddress resolves every host concurrently (one resolveTimeout for
// all) and keeps, in order, the first host for each address — so
// "chatterbox" from /etc/hosts and its IP from ssh config are probed once.
// The kept host takes a later duplicate's label when it has none. Hosts that
// resolve to nothing, or only to loopback, are dropped. resolve nil keeps
// the list as is.
func dedupeByAddress(ctx context.Context, hosts []discoveryHost, resolve func(context.Context, string) ([]string, error)) []discoveryHost {
	if resolve == nil || len(hosts) == 0 {
		return hosts
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addrs := make([][]string, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		if ip := net.ParseIP(h.Addr); ip != nil {
			addrs[i] = []string{ip.String()}
			continue
		}
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			if a, err := resolve(ctx, name); err == nil {
				addrs[i] = a
			}
		}(i, h.Addr)
	}
	wg.Wait()
	owner := map[string]int{} // address -> index in out
	var out []discoveryHost
	for i, h := range hosts {
		var usable []string
		for _, a := range addrs[i] {
			if ip := net.ParseIP(a); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				usable = append(usable, ip.String())
			}
		}
		if len(usable) == 0 {
			continue
		}
		dup := -1
		for _, a := range usable {
			if j, ok := owner[a]; ok {
				dup = j
				break
			}
		}
		if dup >= 0 {
			if out[dup].Label == "" && h.Label != "" && h.Label != out[dup].Addr {
				out[dup].Label = h.Label
			}
			continue
		}
		for _, a := range usable {
			owner[a] = len(out)
		}
		out = append(out, h)
	}
	return out
}

// discoverySpecs crosses hosts with discoveryPorts, host-major.
func discoverySpecs(hosts []discoveryHost) []localServerSpec {
	specs := make([]localServerSpec, 0, len(hosts)*len(discoveryPorts))
	for _, h := range hosts {
		for _, p := range discoveryPorts {
			specs = append(specs, localServerSpec{
				Kind:   kindAuto,
				Name:   p.Usual,
				Root:   "http://" + net.JoinHostPort(h.Addr, strconv.Itoa(p.Port)),
				Host:   h.label(),
				Origin: h.Origin,
				Remote: h.Remote,
			})
		}
	}
	return specs
}

// isLoopbackName reports whether s names this machine.
func isLoopbackName(s string) bool {
	switch s {
	case "localhost", "localhost.localdomain", "ip6-localhost", "ip6-loopback", "broadcasthost":
		return true
	}
	if ip := net.ParseIP(s); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

// etcHostsNames reads the names of non-loopback entries in a hosts file.
func etcHostsNames(path string) []discoveryHost {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []discoveryHost
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ip := net.ParseIP(fields[0])
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.Equal(net.IPv4bcast) {
			continue
		}
		// The first name is canonical; aliases point at the same address.
		out = append(out, discoveryHost{Addr: fields[1], Origin: "/etc/hosts"})
	}
	return out
}

// sshConfigHosts reads the concrete Host entries of an ssh client config:
// the first alias of each block, addressed by its HostName when set.
// Wildcard/negated patterns, Match blocks, and git hosting are skipped.
// Include is not followed.
func sshConfigHosts(path string) []discoveryHost {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var (
		out             []discoveryHost
		alias, hostname string
	)
	flush := func() {
		if alias == "" {
			return
		}
		addr := alias
		if hostname != "" && !strings.Contains(hostname, "%") {
			addr = hostname
		}
		if !isGitHost(addr) && !isGitHost(alias) {
			h := discoveryHost{Addr: addr, Origin: "ssh config"}
			if addr != alias {
				h.Label = alias
			}
			out = append(out, h)
		}
		alias, hostname = "", ""
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, rest := splitSSHLine(line)
		switch key {
		case "host":
			flush()
			for _, a := range strings.Fields(rest) {
				if !strings.ContainsAny(a, "*?!") {
					alias = a
					break
				}
			}
		case "match":
			flush()
		case "hostname":
			if alias != "" {
				hostname = strings.Trim(rest, `"`)
			}
		}
	}
	flush()
	return out
}

// splitSSHLine splits "Key value" or "Key=value" into a lowercased key and
// the trimmed rest.
func splitSSHLine(line string) (string, string) {
	i := strings.IndexAny(line, " \t=")
	if i < 0 {
		return strings.ToLower(line), ""
	}
	rest := strings.TrimLeft(line[i:], " \t=")
	return strings.ToLower(line[:i]), strings.TrimSpace(rest)
}

func isGitHost(h string) bool {
	h = strings.ToLower(h)
	for _, s := range gitHostSuffixes {
		if h == s || strings.HasSuffix(h, "."+s) {
			return true
		}
	}
	return false
}

// tailscalePeers reads the online peers from `tailscale status --json`,
// addressed by tailnet IPv4 (else MagicDNS name), sorted by address (the
// JSON is a map, so its order is not stable).
func tailscalePeers(raw []byte) []discoveryHost {
	var st struct {
		Peer map[string]struct {
			DNSName      string   `json:"DNSName"`
			HostName     string   `json:"HostName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			Online       bool     `json:"Online"`
		} `json:"Peer"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil
	}
	var out []discoveryHost
	for _, p := range st.Peer {
		if !p.Online {
			continue
		}
		// The tailnet address first: it routes whenever the tailnet is up,
		// while the MagicDNS name resolves only where MagicDNS is on.
		addr := ""
		for _, ip := range p.TailscaleIPs {
			if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
				addr = ip
				break
			}
		}
		if addr == "" {
			addr = strings.TrimSuffix(p.DNSName, ".")
		}
		if addr == "" {
			continue
		}
		label := p.HostName
		if label == "" {
			label = strings.SplitN(addr, ".", 2)[0]
		}
		out = append(out, discoveryHost{Addr: addr, Label: label, Origin: "tailscale"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

// runTailscaleStatus runs `tailscale status --json` when the CLI is
// installed (on PATH, or inside the macOS app bundle).
func runTailscaleStatus(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		app := "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		if runtime.GOOS != "darwin" || !pathExists(app) {
			return nil, err
		}
		bin = app
	}
	ctx, cancel := context.WithTimeout(ctx, tailscaleTimeout)
	defer cancel()
	return exec.CommandContext(ctx, bin, "status", "--json").Output()
}

// probeGet GETs url and decodes a 200 JSON body into v. status is 0 when
// nothing answered (refused, unreachable, timed out).
func probeGet(ctx context.Context, client *http.Client, url string, v any) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return http.StatusOK, json.NewDecoder(resp.Body).Decode(v)
}

// authErrorJSON reports whether url refuses with an OpenAI-style JSON
// error body ({"error": ...}) — what an inference API that wants a key
// sends, as opposed to some other service's bare 401/403.
func authErrorJSON(ctx context.Context, client *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return false
	}
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body); err != nil {
		return false
	}
	return len(body.Error) > 0 && string(body.Error) != "null"
}

// fingerprintServer identifies what answers at spec.Root and lists its
// models. ok is false when nothing answered or it is not an inference
// server. A server that refuses the model listing for want of a key comes
// back ok with NeedsKey set and no models.
func fingerprintServer(ctx context.Context, client *http.Client, spec localServerSpec) (localServer, bool) {
	root := spec.Root
	named := func(k localServerKind) localServerSpec {
		s := spec
		s.Kind = k
		s.Name = kindDisplayName(k)
		return s
	}

	var tags struct {
		Models json.RawMessage `json:"models"`
	}
	st, err := probeGet(ctx, client, root+"/api/tags", &tags)
	if st == 0 {
		return localServer{}, false // nothing listening
	}
	if err == nil && len(tags.Models) > 0 && tags.Models[0] == '[' {
		models, err := listOllamaModels(ctx, client, root)
		if err != nil {
			return localServer{}, false
		}
		return localServer{Spec: named(kindOllama), Models: models}, true
	}

	var lms struct {
		Data json.RawMessage `json:"data"`
	}
	if st, err := probeGet(ctx, client, root+"/api/v0/models", &lms); st == http.StatusOK && err == nil && len(lms.Data) > 0 && lms.Data[0] == '[' {
		models, err := listLMStudioModels(ctx, client, root)
		if err != nil {
			return localServer{}, false
		}
		return localServer{Spec: named(kindLMStudio), Models: models}, true
	}

	var props struct {
		DGS json.RawMessage `json:"default_generation_settings"`
	}
	if st, err := probeGet(ctx, client, root+"/props", &props); st == http.StatusOK && err == nil && len(props.DGS) > 0 && props.DGS[0] == '{' {
		models, err := listLlamaCppModels(ctx, client, root)
		if err != nil {
			return localServer{}, false
		}
		return localServer{Spec: named(kindLlamaCpp), Models: models}, true
	}

	var list struct {
		Data []struct {
			ID          string `json:"id"`
			OwnedBy     string `json:"owned_by"`
			MaxModelLen int    `json:"max_model_len"`
		} `json:"data"`
	}
	st, err = probeGet(ctx, client, root+"/v1/models", &list)
	switch {
	case st == http.StatusUnauthorized || st == http.StatusForbidden:
		// Only an API's own JSON error counts: a bare 403 is some other
		// service on the port (macOS AirPlay Receiver holds :5000).
		if authErrorJSON(ctx, client, root+"/v1/models") {
			return localServer{Spec: named(kindOpenAI), NeedsKey: true}, true
		}
		return localServer{}, false
	case st != http.StatusOK || err != nil || list.Data == nil:
		return localServer{}, false
	}
	kind := kindOpenAI
	out := make([]localModel, 0, len(list.Data))
	for _, d := range list.Data {
		if strings.EqualFold(d.OwnedBy, "vllm") {
			kind = kindVLLM
		}
		out = append(out, localModel{
			ID:            d.ID,
			ParamsB:       parseParamsB(d.ID),
			ServedContext: d.MaxModelLen,
			ContextLength: d.MaxModelLen,
			Embedding:     strings.Contains(strings.ToLower(d.ID), "embed"),
		})
	}
	if kind == kindOpenAI {
		routerContexts(ctx, client, root, out)
	}
	return localServer{Spec: named(kind), Models: out}, true
}

// routerContexts fills each model's ContextLength from a LiteLLM-style
// router's /model/info (max_input_tokens) — switchboard and LiteLLM answer
// it; a plain /v1/models listing carries no context size. Best effort: no
// answer leaves the models as they were.
func routerContexts(ctx context.Context, client *http.Client, root string, models []localModel) {
	var info struct {
		Data []struct {
			ModelName string `json:"model_name"`
			ModelInfo struct {
				MaxInputTokens int `json:"max_input_tokens"`
			} `json:"model_info"`
		} `json:"data"`
	}
	if st, err := probeGet(ctx, client, root+"/model/info", &info); st != http.StatusOK || err != nil {
		return
	}
	byName := map[string]int{}
	for _, d := range info.Data {
		if d.ModelInfo.MaxInputTokens > 0 {
			byName[d.ModelName] = d.ModelInfo.MaxInputTokens
		}
	}
	for i := range models {
		if n, ok := byName[models[i].ID]; ok && models[i].ContextLength == 0 {
			models[i].ContextLength = n
		}
	}
}

// kindDisplayName is the name a fingerprinted server is shown under.
func kindDisplayName(k localServerKind) string {
	switch k {
	case kindOllama:
		return "Ollama"
	case kindLMStudio:
		return "LM Studio"
	case kindLlamaCpp:
		return "llama.cpp"
	case kindVLLM:
		return "vLLM"
	default:
		return "a model server"
	}
}

// smokeTimeout bounds the one-token test request. It is long because the
// request may be what loads the model into memory (Ollama, LM Studio).
const smokeTimeout = 45 * time.Second

// smokeOffer sends one tiny chat request to the offer's server and model.
// A package var so tests swap it (TestMain stubs it to always pass).
var smokeOffer = chatSmoke

// chatSmoke asks for one token and requires a reply with choices.
func chatSmoke(ctx context.Context, client *http.Client, o localOffer) error {
	ctx, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	body := map[string]any{
		"model":      o.BaseModel,
		"messages":   []map[string]string{{"role": "user", "content": "Reply with: ok"}},
		"max_tokens": 1,
		"stream":     false,
	}
	var reply struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if err := postJSON(ctx, client, o.Endpoint()+"/chat/completions", body, &reply); err != nil {
		return err
	}
	if len(reply.Choices) == 0 {
		return fmt.Errorf("the reply had no choices")
	}
	return nil
}
