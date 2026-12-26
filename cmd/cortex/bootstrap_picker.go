// bootstrap_picker.go — the first-run model-server picker: every server the
// discovery found (bootstrap_discover.go), on every host, with its models, in
// one inspector screen (internal/lineedit's harness, like /model and
// /sessions). Enter on a model tries it and uses it; Enter on a server that
// needs an API key asks for the key, then lists that server's models; ESC
// skips to the next setup stage.
//
// Each body line is one selectable row — the harness's cursor indexes body
// lines — so grouping is by column, not by header rows: the host is printed on
// the first row of its group and left blank below it. Aligned columns and
// color roles, no box drawing; the cursor row is marked with the prompt's ❯
// (the limited richer rendering allowed since 2026-11-23, docs/tui-polish.md).
//
// The picker is an enhancement of the plain [Y/n] question: no TTY, NO_COLOR
// and CORTEX_LOOP_RENDER=0 keep that question, byte for byte.
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/dereksantos/cortex/internal/lineedit"
	"github.com/dereksantos/cortex/internal/style"
	"github.com/dereksantos/cortex/internal/tools"
	"golang.org/x/term"
)

// smokeResult is one test request's outcome, kept per server and model so
// the picker can show it and never re-sends a request that already passed.
type smokeResult struct {
	OK   bool
	Took time.Duration
	Err  string
	// cause is the whole error behind Err, for the line printed after a pick.
	cause error
}

func smokeKey(root, model string) string { return root + " " + model }

// maxModelColumn caps the model column so a long id (hf.co/org/repo:quant)
// never pushes the status off the screen; the filter still matches the
// full id.
const maxModelColumn = 36

// serverRow is one picker row: a model on a server, or a server that needs
// a key (keyRow), or a server with nothing usable (empty model ID).
type serverRow struct {
	server int // index into the detection's Servers; -1 for the hosted row
	model  localModel
	keyRow bool
	hosted bool // the OpenRouter row (a key is already set up)
	look   bool // the "look on my other hosts" row

	host, where, name, ctx, size string
	// status is the fixed part of the last column; Lines adds the row's test
	// (testKey, "" for none) in front of tail as it stands at that moment.
	status, tail, testKey string
	statusRole            style.Role
	group                 int // rows of one server share it
}

// serverPicker is the inspector view.
type serverPicker struct {
	title    string
	rows     []serverRow
	filter   string
	cursor   int
	accepted bool
	tests    *modelTests
}

// newServerPicker lays out det: the recommended option first (so Enter alone
// takes it) — OpenRouter when hosted is set (a key is already set up, which
// setup has always used first), else the best tested server — then every
// other server in discovery order. canLook adds the last row, which looks on
// the user's other machines.
func newServerPicker(det localDetection, tier ModelSuggestion, hosted *ResolvedBackend, canLook bool) *serverPicker {
	order := make([]int, 0, len(det.Servers))
	rec := -1
	if o := det.Offer; o != nil {
		for i, s := range det.Servers {
			if s.Spec.Root == o.Spec.Root {
				rec = i
				order = append(order, i)
			}
		}
	}
	for i := range det.Servers {
		if i != rec {
			order = append(order, i)
		}
	}

	var rows []serverRow
	if hosted != nil {
		rows = append(rows, serverRow{
			server: -1, hosted: true, group: -1,
			host: "openrouter.ai", where: "OpenRouter", name: style.Clip(hosted.Model, maxModelColumn),
			ctx: windowLabel(hosted.Window), status: "recommended · hosted", statusRole: style.Accent,
		})
	}
	for g, i := range order {
		s := det.Servers[i]
		base := serverRow{server: i, group: g, host: hostColumn(s.Spec), where: serverColumn(s.Spec)}
		if s.NeedsKey {
			r := base
			r.keyRow = true
			r.name = "—"
			r.status, r.statusRole = "needs a key", style.Warn
			rows = append(rows, r)
			continue
		}
		capB := tierParamCap(tier)
		if s.Spec.Remote {
			capB = 0
		}
		ranked := rankLocalModels(s.Models, capB)
		if len(ranked) == 0 {
			r := base
			r.name = "—"
			r.status, r.statusRole = "no chat model that can call tools", style.Dim
			rows = append(rows, r)
			continue
		}
		for j, m := range ranked {
			r := base
			r.model = m
			r.name = style.Clip(m.ID, maxModelColumn)
			if c := m.ServedContext; c > 0 {
				r.ctx = windowLabel(c)
			} else if c := m.ContextLength; c > 0 {
				r.ctx = windowLabel(c)
			}
			if m.ParamsB > 0 {
				r.size = strings.TrimSuffix(fmt.Sprintf("%.1f", m.ParamsB), ".0") + "B"
			}
			var st, tail []string
			r.statusRole = style.Dim
			r.testKey = smokeKey(s.Spec.Root, m.ID)
			if i == rec && j == 0 {
				if hosted == nil {
					st = append(st, "recommended")
				} else {
					st = append(st, "best found")
				}
				r.statusRole = style.Accent
			}
			if m.Loaded {
				tail = append(tail, "loaded")
			}
			if s.Spec.Remote {
				tail = append(tail, "remote")
			}
			r.status, r.tail = strings.Join(st, " · "), strings.Join(tail, " · ")
			rows = append(rows, r)
		}
	}
	if canLook {
		rows = append(rows, serverRow{
			server: -1, look: true, group: -2,
			host: "other machines", where: "—", name: "look on my other hosts",
			status: "contacts hosts file, ssh, Tailscale", statusRole: style.Dim,
		})
	}
	esc := "esc skips"
	if hosted != nil {
		esc = "esc keeps OpenRouter (your key is set up)"
	}
	if det.Note != "" {
		esc += " · " + det.Note
	}
	title := fmt.Sprintf("model servers · %d checked in %.1fs · enter uses a model or adds a key · %s · remote servers get your prompts and code",
		det.Checked, det.Took.Seconds(), esc)
	return &serverPicker{title: title, rows: rows, tests: newModelTests(det.Tested)}
}

// liveStatus is a row's status column right now: its test may still be running.
func (p *serverPicker) liveStatus(r serverRow) (string, style.Role) {
	role, test := r.statusRole, ""
	if r.testKey != "" {
		res, running, known := p.tests.status(r.testKey)
		switch {
		case !known:
		case running > 0:
			test = fmt.Sprintf("testing… %ds", int(running.Seconds()))
		case res.OK:
			test = fmt.Sprintf("ok %.1fs", res.Took.Seconds())
			if role == style.Dim {
				role = style.OK
			}
		default:
			test, role = "failed: "+res.Err, style.Err
		}
	}
	var parts []string
	for _, s := range []string{r.status, test, r.tail} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · "), role
}

// hostColumn is "this machine" or the host's name with where it came from.
func hostColumn(s localServerSpec) string {
	if !s.Remote {
		if s.Origin == "the Docker host" {
			return "docker host"
		}
		return "this machine"
	}
	h := s.Host
	if h == "" {
		h = hostOf(s.Root)
	}
	if s.Origin != "" {
		h += " (" + s.Origin + ")"
	}
	return h
}

// serverColumn is "Ollama :11434"; a generic server shows only its port.
func serverColumn(s localServerSpec) string {
	name := s.Name
	if s.Kind == kindOpenAI || s.Kind == kindAuto {
		name = "server"
	}
	if u, err := url.Parse(s.Root); err == nil && u.Port() != "" {
		return name + " :" + u.Port()
	}
	return name
}

func hostOf(root string) string {
	if u, err := url.Parse(root); err == nil {
		return u.Hostname()
	}
	return root
}

func (p *serverPicker) Title() string {
	if p.filter == "" {
		return p.title
	}
	return p.title + " — filter: " + p.filter
}

func (p *serverPicker) Filter() string { return p.filter }

func (p *serverPicker) SetFilter(s string) {
	p.filter = s
	p.SetCursor(p.cursor)
}

func (p *serverPicker) SetCursor(i int) {
	n := len(p.match())
	switch {
	case n == 0:
		p.cursor = -1
	case i < 0:
		p.cursor = 0
	case i > n-1:
		p.cursor = n - 1
	default:
		p.cursor = i
	}
}

func (p *serverPicker) Selected() int  { return p.cursor }
func (p *serverPicker) Accept()        { p.accepted = true }
func (p *serverPicker) Accepted() bool { return p.accepted }

// SelectedRow is the row under the cursor; ok false when nothing matches.
func (p *serverPicker) SelectedRow() (serverRow, bool) {
	m := p.match()
	if p.cursor < 0 || p.cursor > len(m)-1 {
		return serverRow{}, false
	}
	return m[p.cursor], true
}

func (p *serverPicker) match() []serverRow {
	if p.filter == "" {
		return p.rows
	}
	needle := strings.ToLower(p.filter)
	var out []serverRow
	for _, r := range p.rows {
		hay := strings.ToLower(r.host + " " + r.where + " " + r.model.ID + " " + r.name + " " + r.status + " " + r.tail)
		if strings.Contains(hay, needle) {
			out = append(out, r)
		}
	}
	return out
}

// Lines renders aligned columns: host (first row of each server group
// only), server, model, context, size, status. The cursor row is marked and
// bold, so it reads without color.
func (p *serverPicker) Lines(width int) []string {
	m := p.match()
	var wHost, wWhere, wName, wCtx, wSize int
	for _, r := range m {
		wHost = max(wHost, style.Width(r.host))
		wWhere = max(wWhere, style.Width(r.where))
		wName = max(wName, style.Width(r.name))
		wCtx = max(wCtx, style.Width(r.ctx))
		wSize = max(wSize, style.Width(r.size))
	}
	pad := func(s string, w int) string { return s + strings.Repeat(" ", max(0, w-style.Width(s))) }
	lpad := func(s string, w int) string { return strings.Repeat(" ", max(0, w-style.Width(s))) + s }

	out := make([]string, 0, len(m))
	for i, r := range m {
		host, where := r.host, r.where
		if i > 0 && m[i-1].group == r.group {
			host, where = "", ""
		}
		mark := "  "
		if i == p.cursor {
			mark = tools.PromptGlyph + " "
		}
		plain := mark + pad(host, wHost) + "  " + pad(where, wWhere) + "  " + pad(r.name, wName) + "  " +
			lpad(r.ctx, wCtx) + "  " + lpad(r.size, wSize) + "  "
		status, statusRole := p.liveStatus(r)
		line := plain + status
		if width > 0 && style.Width(line) > width {
			line = style.Clip(line, width)
		}
		if i == p.cursor {
			line = style.Paint(line, style.Strong)
		} else if strings.HasPrefix(line, plain) {
			// Paint the host and the status by role; clip first so the
			// escape codes never get cut.
			line = mark + style.Paint(pad(host, wHost), style.Accent) + strings.TrimPrefix(plain, mark+pad(host, wHost)) +
				style.Paint(strings.TrimPrefix(line, plain), statusRole)
		}
		out = append(out, line)
	}
	return out
}

// keyedClient sends key as a Bearer token on every request.
func keyedClient(base *http.Client, key string) *http.Client {
	if key == "" {
		return base
	}
	c := *base
	rt := base.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	c.Transport = bearerTransport{rt: rt, key: key}
	return &c
}

type bearerTransport struct {
	rt  http.RoundTripper
	key string
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.rt.RoundTrip(r)
}

// pickInteractively runs the picker until the user uses a model (returned),
// picks the hosted row (useHosted), or skips (ok false). A pick is tried
// first (unless it already passed); a failure is printed and the picker
// reopens with the row marked.
func (s localServerStage) pickInteractively() (o localOffer, useHosted, ok bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // a test nobody is waiting for any more stops here
	det := s.Detection
	det.Servers = append([]localServer(nil), det.Servers...)
	tests := newModelTests(det.Tested)
	// Read once here: a cancelled test may still be winding down after this
	// returns, and must not touch the package variable then.
	smoke := smokeOffer
	if o := det.Offer; o != nil {
		offer := *o
		tests.start(smokeKey(offer.Spec.Root, offer.BaseModel), func() error { return smoke(ctx, s.Client, offer) })
	}
	for {
		v := newServerPicker(det, s.Tier, s.Hosted, s.OtherSpecs != nil)
		v.tests = tests
		if err := s.Picker(v); err != nil || !v.Accepted() {
			if s.Hosted == nil && len(det.Servers) > 0 {
				fmt.Fprintln(s.Out, "Skipped the model servers found.")
			}
			return localOffer{}, false, false
		}
		row, picked := v.SelectedRow()
		if !picked {
			continue
		}
		if row.hosted {
			return localOffer{}, true, false
		}
		if row.look {
			// Asked once: the row goes away and what was found joins the list.
			specs := s.OtherSpecs()
			s.OtherSpecs = nil
			fmt.Fprintf(s.Out, "cortex: looking on %s…\n", hostCount(specs))
			start := time.Now()
			found := listLocalServers(ctx, s.Client, specs)
			det.Servers = append(det.Servers, found...)
			det.Checked += len(specs)
			det.Took += time.Since(start)
			if len(found) == 0 {
				det.Note = "nothing found on " + hostCount(specs)
				if len(det.Servers) == 0 {
					fmt.Fprintf(s.Out, "cortex: no model servers found on %s.\n", hostCount(specs))
					return localOffer{}, false, false
				}
			}
			continue
		}
		srv := &det.Servers[row.server]
		client := keyedClient(s.Client, srv.Key)
		if row.keyRow {
			key := strings.TrimSpace(s.ReadKey(fmt.Sprintf("API key for %s at %s (Enter to go back): ", srv.Spec.where(), srv.Spec.Root)))
			if key == "" {
				continue
			}
			keyed, found := fingerprintServer(ctx, keyedClient(s.Client, key), srv.Spec)
			if !found || keyed.NeedsKey {
				fmt.Fprintf(s.Out, "%s refused that key.\n", srv.Spec.where())
				continue
			}
			keyed.Key = key
			keyed.Spec.Host, keyed.Spec.Origin, keyed.Spec.Remote = srv.Spec.Host, srv.Spec.Origin, srv.Spec.Remote
			*srv = keyed
			continue
		}
		if row.model.ID == "" {
			fmt.Fprintln(s.Out, noModelHint(srv.Spec, s.Tier))
			continue
		}
		one := *srv
		one.Models = []localModel{row.model}
		offer, usable := offerFor(ctx, client, one, s.Tier)
		k := smokeKey(srv.Spec.Root, row.model.ID)
		if !usable {
			tests.set(k, smokeResult{Err: "can't call tools"})
			fmt.Fprintf(s.Out, "%s on %s can't be used: Cortex needs a chat model that can call tools.\n", row.model.ID, srv.Spec.where())
			continue
		}
		o = offer
		o.Key = srv.Key
		if res, _, _ := tests.status(k); !res.OK {
			// Not passed yet: wait for the test that is running, or start one.
			fmt.Fprintf(s.Out, "cortex: trying %s on %s…\n", o.BaseModel, o.Spec.where())
			pick := o
			t := tests.start(k, func() error { return smoke(ctx, client, pick) })
			<-t.done
			if !t.res.OK {
				fmt.Fprintf(s.Out, "cortex: %s on %s failed its test request: %v\n", o.BaseModel, o.Spec.where(), t.res.cause)
				continue
			}
		}
		if o.Spec.Remote {
			fmt.Fprintf(s.Out, "cortex: using %s at %s; your prompts and code will be sent to it.\n", o.Spec.where(), o.Spec.Root)
		}
		return o, false, true
	}
}

// shortErr is the first line of err, capped, for a picker status column.
func shortErr(err error) string {
	msg := strings.SplitN(err.Error(), "\n", 2)[0]
	if len(msg) > 60 {
		msg = msg[:57] + "…"
	}
	return msg
}

// pickerUsable is the gate for the picker: an interactive run on a terminal
// that renders (the same renderEnabled /context and /sessions honor).
func pickerUsable() bool {
	return lineedit.IsInteractive(os.Stdin) && renderEnabled()
}

// inspectOnFreshTerminal opens the inspector for one view. First-run setup
// runs before the REPL owns the terminal, so it opens and closes its own.
func inspectOnFreshTerminal(v lineedit.View) error {
	t, err := lineedit.Open(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	defer t.Close()
	return inspectSession(t, v)
}

// readKeyHidden prompts on stdout and reads a line from the terminal
// without echoing it.
func readKeyHidden(prompt string) string {
	fmt.Fprint(os.Stdout, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stdout)
	if err != nil {
		return ""
	}
	return string(b)
}

// backendKeyEnvVar is where a server key lives for this process when the
// keychain can't take it.
const backendKeyEnvVar = "CORTEX_BACKEND_KEY"

var nonServiceChars = regexp.MustCompile(`[^a-z0-9.-]+`)

// backendKeyService names the keychain entry for a server's key:
// "cortex-backend-chatterbox-4000".
func backendKeyService(root string) string {
	u, err := url.Parse(root)
	if err != nil {
		return "cortex-backend"
	}
	name := strings.ToLower(u.Hostname() + "-" + u.Port())
	return "cortex-backend-" + strings.Trim(nonServiceChars.ReplaceAllString(name, "-"), "-")
}

// storeBackendKey is a seam: tests must not write the real keychain.
var storeBackendKey = func(service, key string) error {
	return exec.Command("security", "add-generic-password", "-a", "cortex", "-s", service, "-w", key, "-U").Run()
}

// keyRef saves o's key and says where it lives: a keychain service, or, when
// the keychain can't take it, an env var set for this process with a note
// to export it.
func (s localServerStage) keyRef(o localOffer) (keyEnv, keyService string) {
	if o.Key == "" {
		return "", ""
	}
	service := backendKeyService(o.Spec.Root)
	if err := storeBackendKey(service, o.Key); err == nil {
		return "", service
	} else {
		_ = os.Setenv(backendKeyEnvVar, o.Key)
		fmt.Fprintf(s.Out, "cortex: warning: could not save the key to the keychain (%v). It works for this session; for later ones, export %s with the key.\n", err, backendKeyEnvVar)
	}
	return backendKeyEnvVar, ""
}
