// Command polyglotbench scores the cortex coding agent on the Go slice of
// the Exercism polyglot benchmark set (the exercise corpus Aider's polyglot
// benchmark uses).
//
// It is a benchmark driver, not part of the cortex binary — nothing here is
// imported by cmd/cortex. Drive it through scripts/bench/polyglot/run.sh,
// which pins the exercise checkout and builds the cortex binary first.
//
// Scoring is deterministic end to end. Each exercise ships unit tests, so the
// verdict is `go test ./...`'s exit code in a fresh copy of the exercise —
// there is no model judging anything, at any point.
//
// Per exercise:
//
//	stage a pristine copy (minus .meta/, which holds the reference solution)
//	give it a fresh .cortex/ — new session, empty memory, pinned model config
//	`cortex turn --json "<instructions + task frame>"`
//	`go test ./...` for the verdict
//	classify, then append the row to results.jsonl and fsync it
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dereksantos/cortex/internal/benchstore"
)

// defaults describe the local fleet this benchmark was built against
// (chatterbox, a LiteLLM proxy in front of local llama.cpp servers). Every
// one is overridable; none is guessed at run time.
const (
	defaultEndpoint    = "http://chatterbox:4000"
	defaultBackendType = "litellm"
	defaultModel       = "qwen3.8-27b"
	defaultStudyModel  = "study"
	defaultWindow      = 131072
	polyglotRepoURL    = "https://github.com/Aider-AI/polyglot-benchmark.git"
)

type options struct {
	srcRoot     string
	outRoot     string
	cortexBin   string
	runID       string
	exercises   string
	lang        string
	nodeModules string
	selfCheck   bool
	backendWait time.Duration
	only        int
	model       string
	studyModel  string
	window      int
	temperature float64
	backendType string
	endpoint    string
	keyEnv      string
	keyService  string
	turnTimeout time.Duration
	testTimeout time.Duration
	list        bool
	ephemeral   bool
	labels      benchstore.LabelFlag
	// The shadow decider (docs/decide.md), off unless decideModel is set:
	// written into the bench-owned CORTEX_HOME's config — the user layer,
	// the only one cortex honors a decide block from.
	decideModel      string
	decideEndpoint   string
	decideKeyService string
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "polyglotbench: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags() *options {
	o := &options{labels: benchstore.LabelFlag{}}
	flag.StringVar(&o.srcRoot, "src", "", "pinned polyglot-benchmark checkout (required)")
	flag.StringVar(&o.outRoot, "out", "", "parent of the run dir (default: the durable store, $CORTEX_BENCH_HOME or ~/.cortex/benchmarks, under runs/polyglot)")
	flag.StringVar(&o.cortexBin, "cortex", "", "path to the cortex binary under test (required)")
	flag.StringVar(&o.runID, "run-id", "", "run directory name (default: UTC timestamp)")
	flag.StringVar(&o.exercises, "exercise", "", "comma-separated exercise names to run (overrides --only)")
	flag.IntVar(&o.only, "only", 0, "run only the first N exercises of each language in name order (0 = all)")
	flag.StringVar(&o.lang, "lang", "go", "languages to run: "+strings.Join(languageKeys(), ", ")+", a comma list, or all")
	flag.StringVar(&o.nodeModules, "node-modules", "", "node_modules directory holding the JavaScript exercises' test packages")
	flag.DurationVar(&o.backendWait, "backend-wait", 20*time.Minute, "how long to wait for the model server to come back before stopping the run")
	flag.BoolVar(&o.selfCheck, "self-check", false, "no model: check that every reference solution passes and every untouched stub fails, then exit")
	flag.StringVar(&o.model, "model", defaultModel, "model id for the `code` role")
	flag.StringVar(&o.studyModel, "study-model", defaultStudyModel, "model id for the `study` role")
	flag.IntVar(&o.window, "window", defaultWindow, "context window, tokens")
	flag.Float64Var(&o.temperature, "temperature", 0, "sampling temperature")
	flag.StringVar(&o.backendType, "backend", defaultBackendType, "cortex backend.type")
	flag.StringVar(&o.endpoint, "endpoint", defaultEndpoint, "backend endpoint")
	flag.StringVar(&o.keyEnv, "key-env", "", "env var holding the backend API key (remote backends)")
	flag.StringVar(&o.keyService, "key-service", "", "keychain service holding the backend API key (remote backends)")
	flag.DurationVar(&o.turnTimeout, "timeout", 10*time.Minute, "per-exercise wall-clock budget for the cortex turn")
	flag.DurationVar(&o.testTimeout, "test-timeout", 2*time.Minute, "per-exercise budget for the test commands")
	flag.BoolVar(&o.list, "list", false, "list the discovered exercises and exit")
	flag.BoolVar(&o.ephemeral, "ephemeral", false, "allow --out inside a git working tree (throwaway runs only; such results are not durable)")
	flag.StringVar(&o.decideModel, "decide-model", "", "run the shadow decider with this model (off when empty; docs/decide.md)")
	flag.StringVar(&o.decideEndpoint, "decide-endpoint", "https://openrouter.ai/api", "the shadow decider's OpenAI-compatible endpoint")
	flag.StringVar(&o.decideKeyService, "decide-key-service", "cortex-openrouter", "keychain service holding the decider endpoint's key")
	flag.Var(o.labels, "label", "tag the run in the benchmark index, key=value (repeatable), e.g. --label arm=decider")
	flag.Parse()
	return o
}

func run() error {
	o := parseFlags()

	langs, err := parseLanguages(o.lang)
	if err != nil {
		return err
	}
	byLang := make([][]Exercise, len(langs))
	for i, l := range langs {
		if byLang[i], err = DiscoverExercises(o.srcRoot, l); err != nil {
			return err
		}
	}
	if o.list {
		for _, exs := range byLang {
			for _, e := range exs {
				fmt.Println(e.ID())
			}
		}
		return nil
	}
	if o.selfCheck {
		o.cortexBin = "unused"
	}
	for _, req := range []struct{ name, val string }{
		{"--src", o.srcRoot}, {"--cortex", o.cortexBin},
	} {
		if req.val == "" {
			return fmt.Errorf("%s is required", req.name)
		}
	}

	var names []string
	if s := strings.TrimSpace(o.exercises); s != "" {
		for _, n := range strings.Split(s, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
	}
	selected, err := SelectExercises(byLang, names, o.only)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return errors.New("no exercises selected")
	}
	if o.nodeModules != "" {
		if o.nodeModules, err = filepath.Abs(o.nodeModules); err != nil {
			return fmt.Errorf("failed to resolve --node-modules: %w", err)
		}
	}
	toolchains := map[string]string{}
	for _, l := range langs {
		if toolchains[l.Key], err = l.preflight(o.nodeModules); err != nil {
			return err
		}
	}
	if o.selfCheck {
		return selfCheck(o, selected)
	}

	runID := o.runID
	if runID == "" {
		runID = time.Now().UTC().Format("20060102-150405")
	}
	// The run directory comes from the durable store: outside any git
	// working tree, created exclusively (an existing run is never
	// overwritten), indexed at start so even a crashed run is on record.
	store, err := benchstore.Begin(benchstore.BeginOptions{
		Bench:      "polyglot",
		RunID:      runID,
		OutRoot:    o.outRoot,
		Ephemeral:  o.ephemeral,
		SourceRepo: ".",
		Model:      o.model,
		Labels:     o.labels,
	})
	if err != nil {
		return err
	}
	runDir := store.Dir
	// Whatever happens from here, the run's partial results are recorded and
	// synced: an early return must not leave them only on this disk.
	finished := false
	defer func() {
		if finished {
			return
		}
		if _, ferr := store.Finish("run ended early"); ferr != nil {
			fmt.Fprintf(os.Stderr, "benchstore: failed to record the partial run: %v\n", ferr)
		}
		benchstore.SyncBestEffort(os.Stderr)
	}()
	transcripts := filepath.Join(runDir, "transcripts")
	if err := os.MkdirAll(transcripts, 0o755); err != nil {
		return fmt.Errorf("failed to create transcripts dir: %w", err)
	}
	// One benchmark-owned CORTEX_HOME for the whole run: the user's real
	// ~/.cortex (registry, loops, memory, scan roots) must not influence the
	// score, and the run must not write into it.
	benchHome := filepath.Join(runDir, "cortex-home")
	if err := os.MkdirAll(benchHome, 0o755); err != nil {
		return fmt.Errorf("failed to create bench home: %w", err)
	}
	if err := writeDecideHomeConfig(filepath.Join(benchHome, "config.json"), o); err != nil {
		return err
	}

	cortexBin, err := filepath.Abs(o.cortexBin)
	if err != nil {
		return fmt.Errorf("failed to resolve cortex binary: %w", err)
	}

	host, _ := os.Hostname()
	commit, dirty := gitHead(".")
	polyCommit, _ := gitHead(o.srcRoot)
	meta := RunMeta{
		RunID:           runID,
		StartedAt:       time.Now().UTC().Format(time.RFC3339),
		Model:           o.model,
		StudyModel:      o.studyModel,
		Window:          o.window,
		Temperature:     o.temperature,
		BackendType:     o.backendType,
		Endpoint:        o.endpoint,
		ToolGates:       []string{"enable_web=false", "enable_scan=false"},
		Auth:            authLabel(o),
		CortexCommit:    commit,
		CortexDirty:     dirty,
		CortexBin:       cortexBin,
		PolyglotRepo:    polyglotRepoURL,
		PolyglotCommit:  polyCommit,
		Language:        languageLabel(langs),
		Toolchains:      toolchains,
		Host:            host,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		GoVersion:       runtime.Version(),
		TurnTimeout:     o.turnTimeout.String(),
		TestTimeout:     o.testTimeout.String(),
		Exercises:       exerciseNames(selected),
		ResultsPath:     filepath.Join(runDir, "results.jsonl"),
		TranscriptsPath: transcripts,
	}
	metaPath := filepath.Join(runDir, "run.json")
	if err := WriteRunMeta(metaPath, meta); err != nil {
		return err
	}

	sink, err := NewSink(meta.ResultsPath)
	if err != nil {
		return err
	}
	defer sink.Close()

	fmt.Printf("run %s | %d exercise(s) | model %s @ %s | polyglot %s\n",
		runID, len(selected), o.model, o.endpoint, shortSHA(polyCommit))

	probe := newBackendProbe(o)
	if err := probe.answer(context.Background()); err != nil {
		fmt.Printf("%s doesn't answer yet, waiting up to %s: %v\n", o.model, o.backendWait, err)
		if err := probe.wait(o.backendWait, probeEvery); err != nil {
			return fmt.Errorf("%s at %s doesn't answer, so nothing was run: %w", o.model, o.endpoint, err)
		}
	}
	var down error
	rows := make([]Row, 0, len(selected))
	for i, ex := range selected {
		fmt.Printf("\n[%d/%d] %s\n", i+1, len(selected), ex.ID())
		var row Row
		row, down = runWithRetries(ex,
			func(n int) Row { return runExercise(o, ex, runDir, benchHome, cortexBin, n) },
			func() error { return probe.wait(o.backendWait, probeEvery) })
		if err := sink.Append(row); err != nil {
			return err
		}
		rows = append(rows, row)
		fmt.Printf("  -> %s%s (%d tools, %d files changed, %.1fs)\n",
			verdictWord(row.Pass), classSuffix(row.FailureClass),
			row.ToolCalls, row.FilesChanged, float64(row.WallMs)/1000)
		if down != nil {
			break
		}
	}

	meta.EndedAt = time.Now().UTC().Format(time.RFC3339)
	if err := WriteRunMeta(metaPath, meta); err != nil {
		return err
	}
	PrintSummary(os.Stdout, meta, rows)
	finished = true
	note := ""
	if down != nil {
		note = fmt.Sprintf("stopped after %d of %d exercises: the model server went away", len(rows), len(selected))
	}
	if _, err := store.Finish(note); err != nil {
		return fmt.Errorf("failed to record the run in the benchmark index: %w", err)
	}
	fmt.Printf("recorded: %s\n", runDir)
	benchstore.SyncBestEffort(os.Stdout)
	return down
}

// runExercise executes one exercise end to end. It never returns an error:
// every failure mode is a classified row, because a benchmark that aborts on
// the first harness hiccup produces no data at all.
func runExercise(o *options, ex Exercise, runDir, benchHome, cortexBin string, attempt int) Row {
	start := time.Now()
	work := filepath.Join(runDir, "work", filepath.FromSlash(ex.ID()))
	transcript := filepath.Join(runDir, "transcripts", filepath.FromSlash(ex.ID()))
	row := Row{
		Exercise:       ex.ID(),
		Lang:           ex.Lang.Key,
		FreePass:       ex.FreePass(),
		WorkDir:        work,
		TranscriptPath: transcript + ".jsonl",
	}

	if attempt > 1 {
		// A clean start: nothing the interrupted attempt wrote may help this one.
		if err := os.RemoveAll(work); err != nil {
			return harnessFailure(row, start, fmt.Errorf("failed to clear the last attempt: %w", err))
		}
	}
	before, err := PrepareWorkdir(ex, work, o.nodeModules)
	if err != nil {
		return harnessFailure(row, start, err)
	}
	// A fresh .cortex/ created BEFORE the turn is what makes the session
	// isolated: cortex resolves its workspace by walking up for the nearest
	// .cortex dir, so without this it would find the cortex repo's own and
	// inherit that project's config, sessions and memory.
	contextDir := filepath.Join(work, ".cortex")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return harnessFailure(row, start, fmt.Errorf("failed to create workspace .cortex: %w", err))
	}
	if err := writeWorkspaceConfig(filepath.Join(contextDir, "config.json"), o); err != nil {
		return harnessFailure(row, start, err)
	}
	prompt, err := BuildPrompt(ex)
	if err != nil {
		return harnessFailure(row, start, err)
	}

	turn := runCortexTurn(o, cortexBin, work, benchHome, prompt)
	row.WallMs = turn.wall.Milliseconds()
	row.SessionID = turn.sessionID
	row.Error = turn.errText
	writeFileBestEffort(transcript+".log", turn.output)

	// Copy the session transcript out of the workdir so the row's reference
	// survives even if the work tree is later cleaned. With no session there
	// is no transcript, and the row must not carry a dangling reference.
	if turn.sessionID == "" {
		row.TranscriptPath = ""
	} else {
		src := filepath.Join(contextDir, "sessions", turn.sessionID+".jsonl")
		if err := copyFile(src, row.TranscriptPath); err != nil {
			row.TranscriptPath = src
		}
	}
	if st, err := ScanTranscript(row.TranscriptPath); err == nil {
		row.ToolCalls = st.ToolCalls
		row.MutatingCalls = st.MutatingCalls
	}
	if m, err := ReadCellMetrics(contextDir, turn.sessionID); err == nil {
		row.TokensIn = m.TokensIn
		row.TokensOut = m.TokensOut
		row.AgentTurns = m.AgentTurns
	}

	if fault := serverFault(contextDir, turn.errText); fault != "" {
		ex.Lang.clean(work)
		row.Error, row.FailureClass = fault, ClassEnv
		return row
	}

	after, err := HashSolutionFiles(ex, work)
	if err == nil {
		row.FilesChanged = CountChanged(before, after)
	}

	if row.TestFilesChanged, err = RestoreFiles(ex, work); err != nil {
		return harnessFailure(row, start, err)
	}
	verifyStart := time.Now()
	pass := ex.Lang.testsPass(work, o.testTimeout)
	row.VerifyMs = time.Since(verifyStart).Milliseconds()
	ex.Lang.clean(work)

	row.Pass = pass && !turn.timedOut && !turn.errored
	row.FailureClass = Classify(Signals{
		Pass:         pass,
		TimedOut:     turn.timedOut,
		Errored:      turn.errored,
		ToolCalls:    row.ToolCalls,
		FilesChanged: row.FilesChanged,
	})
	return row
}

// harnessFailure records a row for an exercise the harness could not even
// attempt (staging or config failure) — always failure_class "error".
func harnessFailure(row Row, start time.Time, err error) Row {
	row.WallMs = time.Since(start).Milliseconds()
	row.Error = err.Error()
	row.FailureClass = ClassError
	return row
}

// turnResult is one `cortex turn --json` invocation.
type turnResult struct {
	sessionID string
	wall      time.Duration
	timedOut  bool
	errored   bool
	errText   string
	output    []byte
}

// turnEnvelope is the shape `cortex turn --json` prints on stdout.
type turnEnvelope struct {
	Session string `json:"session"`
	Reply   string `json:"reply"`
	Error   string `json:"error"`
}

func runCortexTurn(o *options, cortexBin, work, benchHome, prompt string) turnResult {
	ctx, cancel := context.WithTimeout(context.Background(), o.turnTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, cortexBin, "turn", "--json", prompt)
	cmd.Dir = work
	cmd.Env = benchEnv(benchHome, o.temperature)
	// On timeout, interrupt rather than kill. `cortex turn` installs a
	// SIGINT handler, so this lets it unwind — closing the transcript so the
	// final line isn't truncated mid-write, and flushing what accounting it
	// has. The default CommandContext behaviour (SIGKILL) forfeits both, and
	// a timed-out exercise is exactly the one whose evidence matters most.
	// WaitDelay is the hard backstop if it ignores the signal.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 20 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := cmd.Run()
	res := turnResult{wall: time.Since(start)}

	var combined bytes.Buffer
	combined.WriteString("--- stdout ---\n")
	combined.Write(stdout.Bytes())
	combined.WriteString("\n--- stderr ---\n")
	combined.Write(stderr.Bytes())
	res.output = combined.Bytes()

	env, ok := parseTurnEnvelope(stdout.Bytes())
	if ok {
		res.sessionID = env.Session
		if env.Error != "" {
			res.errored = true
			res.errText = env.Error
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.timedOut = true
		res.errText = fmt.Sprintf("turn exceeded %s", o.turnTimeout)
		// The transcript is still on disk under the workspace even though we
		// never saw the JSON envelope; recover the session id from it.
		if res.sessionID == "" {
			res.sessionID = latestSessionID(filepath.Join(work, ".cortex", "sessions"))
		}
		return res
	}
	if runErr != nil {
		res.errored = true
		if res.errText == "" {
			res.errText = runErr.Error()
		}
		if res.sessionID == "" {
			res.sessionID = latestSessionID(filepath.Join(work, ".cortex", "sessions"))
		}
	}
	return res
}

// parseTurnEnvelope finds the JSON envelope on stdout. It scans lines rather
// than decoding the whole buffer: a stray banner line before the envelope
// must not lose the session id.
func parseTurnEnvelope(stdout []byte) (turnEnvelope, bool) {
	var out turnEnvelope
	found := false
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var env turnEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		if env.Session == "" {
			continue
		}
		out, found = env, true
	}
	return out, found
}

// benchEnv is the environment every cortex turn and `go test` runs under.
// It is deliberately narrow and hermetic: a benchmark-owned CORTEX_HOME, a
// pinned temperature, and a Go toolchain that cannot reach the network (the
// exercises are stdlib-only, so any module fetch is a bug, not a dependency).
func benchEnv(benchHome string, temperature float64) []string {
	env := append([]string(nil), os.Environ()...)
	drop := map[string]bool{
		"CORTEX_HOME": true, "CORTEX_BACKEND": true, "CORTEX_TEMPERATURE": true,
		"CORTEX_REPL_MODEL": true, "GOFLAGS": true, "GOWORK": true, "GOPROXY": true,
	}
	kept := env[:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			kept = append(kept, kv)
		}
	}
	return append(kept,
		"CORTEX_HOME="+benchHome,
		fmt.Sprintf("CORTEX_TEMPERATURE=%g", temperature),
		"GOFLAGS=-mod=mod",
		"GOWORK=off",
		"GOPROXY=off",
	)
}

// writeWorkspaceConfig pins the model binding for one exercise workspace.
// This is the project-layer config (docs/configuration.md): it wins over both
// the user config and CORTEX_BACKEND, so the run is reproducible regardless
// of what the host machine has configured.
func writeWorkspaceConfig(path string, o *options) error {
	backend := map[string]any{"type": o.backendType, "endpoint": o.endpoint}
	// Auth is named, never inlined: the config file lands in the run
	// directory alongside the transcripts, so it must never hold a secret.
	if o.keyEnv != "" {
		backend["key_env"] = o.keyEnv
	}
	if o.keyService != "" {
		backend["key_service"] = o.keyService
	}
	cfg := map[string]any{
		"backend": backend,
		"models": map[string]any{
			"code":  map[string]any{"model": o.model, "window": o.window},
			"study": map[string]any{"model": o.studyModel, "window": o.window},
		},
		"temperature": o.temperature,
		// The exercises are self-contained; web access and the home-scoped
		// landscape survey are confounds, not capabilities under test.
		"tools": map[string]any{"enable_web": false, "enable_scan": false},
		// Never measure a different model than the one named: no healing, and
		// no switching to whatever a fleet happens to have loaded.
		"network": map[string]any{"self_heal": false},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode workspace config: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("failed to write workspace config %s: %w", path, err)
	}
	return nil
}

// writeDecideHomeConfig enables the shadow decider for the run by writing a
// decide block into the bench-owned CORTEX_HOME config (the user layer — a
// project config's decide block is never honored). No-op when off. Auth is
// named, never inlined. Each exercise's decisions land in its workspace
// journal (work/<exercise>/.cortex/journal/decide/), inside the run dir.
func writeDecideHomeConfig(path string, o *options) error {
	if o.decideModel == "" {
		return nil
	}
	cfg := map[string]any{"decide": map[string]any{
		"backend":     "chat",
		"endpoint":    o.decideEndpoint,
		"key_service": o.decideKeyService,
		"model":       o.decideModel,
	}}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode decide config: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("failed to write decide config %s: %w", path, err)
	}
	return nil
}

// languageLabel is run.json's language field: "go", or "cpp,python".
func languageLabel(langs []*language) string {
	keys := make([]string, len(langs))
	for i, l := range langs {
		keys[i] = l.Key
	}
	return strings.Join(keys, ",")
}

// latestSessionID returns the newest session transcript's id in dir, or "".
func latestSessionID(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestMod := "", time.Time{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(bestMod) {
			best, bestMod = strings.TrimSuffix(e.Name(), ".jsonl"), info.ModTime()
		}
	}
	return best
}

func writeFileBestEffort(path string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o644)
}

// gitHead reports dir's HEAD sha and whether its work tree is dirty.
func gitHead(dir string) (string, bool) {
	sha, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", false
	}
	status, _ := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	return strings.TrimSpace(string(sha)), len(bytes.TrimSpace(status)) > 0
}

// authLabel records WHERE the backend key came from, never the key.
func authLabel(o *options) string {
	switch {
	case o.keyService != "":
		return "key_service=" + o.keyService
	case o.keyEnv != "":
		return "key_env=" + o.keyEnv
	default:
		return "none"
	}
}

func exerciseNames(exs []Exercise) []string {
	out := make([]string, len(exs))
	for i, e := range exs {
		out[i] = e.ID()
	}
	return out
}

func verdictWord(pass bool) string {
	if pass {
		return "PASS"
	}
	return "FAIL"
}

func classSuffix(class string) string {
	if class == "" {
		return ""
	}
	return " [" + class + "]"
}
