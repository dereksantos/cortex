package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dereksantos/cortex/internal/lineedit"
	"github.com/dereksantos/cortex/internal/style"
	"github.com/dereksantos/cortex/internal/tools"
)

// toolMarker is Qwen's native tool-call opener. When the proxy doesn't
// normalize tool calls they arrive as this markup inside content; it's stripped
// from the stored message, so the live echo must hold back at this point too.
const toolMarker = "<tool_call"

// streamPrinter echoes assistant prose to the terminal as it streams. It prints
// the gutter lazily on the first visible byte (stopping the spinner first), and
// suppresses output once a tool-call marker appears so raw markup never shows.
// All printing happens on the calling goroutine (StreamChat invokes onContent
// synchronously), so it never races the spinner once that's stopped.
type streamPrinter struct {
	spinner    *Spinner          // stopped on first visible byte; nil to skip (tests)
	out        io.Writer         // destination; nil means os.Stdout
	buf        strings.Builder   // all content seen so far
	reason     strings.Builder   // accumulated reasoning, for the live ticker tail
	printed    int               // bytes of buf already written
	suppress   bool              // a tool-call marker appeared; stop echoing
	began      bool              // gutter printed (and spinner stopped)
	md         *markdownRenderer // nil → raw token streaming; set → block-buffered render
	pending    string            // md path: prose not yet flushed as a complete block
	gutterOpen bool              // md path: gutter printed, first block not yet joined to it
	printedAny bool              // md path: at least one block already written this response
	blankAfter bool              // md path: the last line written to the sink was blank
	// noLeadBlank skips the blank line begin() prints before the answer: the
	// turn's first step, where the turn's own opening blank already separates
	// it from the input line.
	noLeadBlank bool
	// onStatus drives a "thinking..." indicator when there's no standalone spinner
	// (the anchored REPL): on=true with the latest reasoning tail, on=false when
	// the answer starts. nil in the normal spinner path.
	onStatus func(on bool, tail string)
	// start is when the model call began — the base for the elapsed-seconds
	// shown in the live "thinking... Ns | tail" label (onReasoning) and the
	// turn-end "thought Ns | tok" stat (thoughtStat). Zero (test-constructed
	// printers that skip it) reads as 0s rather than a nonsensical duration.
	start time.Time
	// crumbed is set once breadcrumb has printed the reasoning trace for this
	// step, so thoughtStat knows not to add a second, redundant gray line for
	// the same event.
	crumbed bool

	// The label ticker refreshes "thinking... Ns" once a second on wall-clock,
	// so the elapsed counter advances even when no reasoning deltas arrive —
	// an effort-off model, or a long queue/prefill wait, would otherwise sit
	// on a bare static "thinking..." forever. tickMu guards tickTail/tickDone
	// AND serializes sink writes against stopTicker, so once stopTicker
	// returns no straggler tick can redraw over a cleared status line.
	tickMu   sync.Mutex
	tickTail string        // latest reasoning tail, shown after the seconds
	tickDone bool          // set by stopTicker; blocks further label writes
	tickStop chan struct{} // closed by stopTicker to end the goroutine
}

// labelTickInterval is the wall-clock refresh period of the "thinking... Ns"
// label. A var so tests can shrink it.
var labelTickInterval = time.Second

// startTicker begins the once-per-second label refresh. No-op without a
// display sink (test-constructed printers).
func (p *streamPrinter) startTicker() {
	if p.spinner == nil && p.onStatus == nil {
		return
	}
	p.tickStop = make(chan struct{})
	go func() {
		t := time.NewTicker(labelTickInterval)
		defer t.Stop()
		for {
			select {
			case <-p.tickStop:
				return
			case <-t.C:
				p.refreshLabel("")
			}
		}
	}()
}

// stopTicker ends the refresh goroutine and blocks any further label writes.
// Idempotent, and safe without a prior startTicker.
func (p *streamPrinter) stopTicker() {
	p.tickMu.Lock()
	defer p.tickMu.Unlock()
	if p.tickDone {
		return
	}
	p.tickDone = true
	if p.tickStop != nil {
		close(p.tickStop)
	}
}

// refreshLabel renders "thinking... Ns | tail" to whichever sink exists. tail
// carries new reasoning text from onReasoning; empty means a pure clock tick
// reusing the last tail. All sink writes go through here, under tickMu, so
// they serialize with stopTicker.
func (p *streamPrinter) refreshLabel(tail string) {
	p.tickMu.Lock()
	defer p.tickMu.Unlock()
	if p.tickDone {
		return
	}
	if tail != "" {
		p.tickTail = tail
	}
	et := elapsedTail(p.start, p.tickTail)
	switch {
	case p.spinner != nil:
		p.spinner.SetLabel(style.Paint("thinking... "+et, style.Dim))
	case p.onStatus != nil:
		p.onStatus(true, et)
	}
}

// reasoningTailWidth caps the live "thinking..." ticker to one line on typical
// terminals — we show the most recent runes, not the whole chain-of-thought.
const reasoningTailWidth = 80

// currentThought returns the model's most recent thought as a readable
// phrase: the last sentence (or step line) of the reasoning trace, truncated
// from the head so its start — the readable part — survives. A raw
// trailing-runes window cuts mid-word and reads like teletype; a model's own
// reasoning sentences are natural one-line summaries of what it is doing, so
// sentence alignment is the cheap real-time "summarization". When the
// in-progress sentence has barely started, the previous complete one is shown
// instead of a two-word stub.
func currentThought(s string, width int) string {
	segs := strings.FieldsFunc(s, func(r rune) bool {
		return r == '.' || r == '!' || r == '?' || r == '\n' || r == ';'
	})
	cur := ""
	for i := len(segs) - 1; i >= 0; i-- {
		seg := strings.Join(strings.Fields(segs[i]), " ")
		if seg == "" {
			continue
		}
		if cur == "" {
			cur = seg
			// A stub of a just-started sentence: prefer the previous
			// complete thought, which still describes what's happening.
			if len([]rune(seg)) >= currentThoughtMinRunes {
				break
			}
			continue
		}
		cur = seg
		break
	}
	r := []rune(cur)
	if len(r) > width {
		return strings.TrimRight(string(r[:width]), " ") + "..."
	}
	return cur
}

// currentThoughtMinRunes is the length below which an in-progress sentence
// reads as a stub and the previous complete sentence is shown instead.
const currentThoughtMinRunes = 12

// elapsedTail prefixes the reasoning tail with the whole seconds elapsed
// since start, e.g. "12s | reasoning excerpt", or just "12s" before any
// reasoning text has arrived. A zero start (a printer built without one, e.g.
// tests) reads as 0s rather than a nonsensical multi-year duration.
func elapsedTail(start time.Time, tail string) string {
	secs := 0
	if !start.IsZero() {
		if d := time.Since(start); d > 0 {
			secs = int(d.Seconds())
		}
	}
	if tail == "" {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%ds | %s", secs, tail)
}

// onReasoning is the StreamChat reasoning callback: it feeds the spinner a dim
// live tail of the chain-of-thought, prefixed with elapsed seconds so a long
// deliberation reads as "thinking... 12s | ..." rather than sitting silent.
// Reasoning is never printed to the transcript — once the answer starts, emit
// stops the spinner and the ticker is erased. No-op after the answer has
// begun (or with no spinner, e.g. tests).
func (p *streamPrinter) onReasoning(s string) {
	if p.began {
		return
	}
	p.reason.WriteString(s)
	p.refreshLabel(currentThought(p.reason.String(), reasoningTailWidth))
}

// writer returns the configured sink, defaulting to stdout.
func (p *streamPrinter) writer() io.Writer {
	if p.out != nil {
		return p.out
	}
	return os.Stdout
}

// onContent is the StreamChat callback: accumulate, then print the portion that
// is safe to show — everything before a tool-call marker, holding back a
// possible partial marker straddling the chunk boundary.
func (p *streamPrinter) onContent(s string) {
	p.buf.WriteString(s)
	if p.suppress {
		return
	}
	full := p.buf.String()
	if i := strings.Index(full, toolMarker); i >= 0 {
		p.emit(full[p.printed:i])
		p.printed = len(full) // skip the markup entirely
		p.suppress = true
		return
	}
	// Hold back len(toolMarker)-1 trailing bytes: they might be the start of a
	// marker that completes in the next chunk.
	safe := len(full) - (len(toolMarker) - 1)
	if safe < p.printed {
		safe = p.printed
	}
	p.emit(full[p.printed:safe])
	p.printed = safe
}

// begin stops the spinner and prints the assistant gutter once, on the first
// visible content. A blank line precedes it — breathing room from whatever
// printed last (a prompt, a tool-action line, a prior step's breadcrumb) —
// then the gutter is left open (no trailing newline) so the first fragment —
// raw bytes, or the first rendered block with its leading margin trimmed —
// sits on the same line as the timestamp.
func (p *streamPrinter) begin() {
	if p.began {
		return
	}
	// Stop the label ticker before clearing either sink: stopTicker holds
	// tickMu, so after it returns no straggler tick can redraw the status.
	p.stopTicker()
	if p.spinner != nil {
		p.spinner.Stop()
	}
	if p.onStatus != nil {
		p.onStatus(false, "") // answer started — clear the thinking status
	}
	tools.FlushFold() // a held read-only run lands above the prose it led to
	if !p.noLeadBlank {
		fmt.Fprintln(p.writer())
	}
	fmt.Fprint(p.writer(), gutterPrefix(tools.Now()))
	p.gutterOpen = p.md != nil // render mode: first block joins this line
	p.began = true
}

// emit writes a fragment. In raw mode (md nil) it streams bytes straight
// through, as before. In render mode it accumulates prose and flushes each
// complete markdown block through glamour as soon as it closes.
func (p *streamPrinter) emit(s string) {
	if s == "" {
		return
	}
	if p.md == nil {
		p.begin()
		fmt.Fprint(p.writer(), s)
		return
	}
	p.pending += s
	blocks, rest := splitBlocks(p.pending)
	p.pending = rest
	for _, b := range blocks {
		p.writeBlock(b)
	}
}

// writeBlock renders one complete markdown block and prints it. Blank blocks
// are skipped so separators don't leave gaps. The first block after the gutter
// has its leading margin trimmed so it joins the timestamp line; later blocks
// flow beneath at glamour's own indent.
//
// A heading block (isHeadingBlock — splitBlocks always isolates headings onto
// their own block) gets a blank line on each side, so it reads as a section
// break rather than sitting flush against the surrounding prose. blankAfter
// tracks whether the sink's last line was already blank, so two adjacent
// headings (or a heading right after the response's own leading blank line)
// share one blank line instead of stacking two.
func (p *streamPrinter) writeBlock(b string) {
	if strings.TrimSpace(b) == "" {
		return
	}
	p.begin()
	heading := isHeadingBlock(b)
	// Markdown separates blocks with a blank line; so does the answer, exactly
	// one, whatever kind the blocks are (blankAfter keeps a heading's trailing
	// blank from doubling up).
	if p.printedAny && !p.blankAfter {
		fmt.Fprintln(p.writer())
		p.blankAfter = true
	}
	out := p.md.render(b)
	joins := p.gutterOpen
	if joins {
		out = trimLeadingIndent(out)
		p.gutterOpen = false
	}
	out = indentUnderGutter(out, joins)
	fmt.Fprintln(p.writer(), out)
	p.printedAny = true
	p.blankAfter = false
	if heading {
		fmt.Fprintln(p.writer())
		p.blankAfter = true
	}
}

// finish flushes any held-back tail (when no marker ever appeared) plus, in
// render mode, the final unterminated block, then closes the line. Returns
// whether the gutter was printed (i.e. anything was shown).
func (p *streamPrinter) finish() bool {
	if !p.suppress {
		if full := p.buf.String(); p.printed < len(full) {
			p.emit(full[p.printed:])
			p.printed = len(full)
		}
	}
	if p.md != nil && strings.TrimSpace(p.pending) != "" {
		p.writeBlock(p.pending)
		p.pending = ""
	}
	// A trailing blank line gives the answer breathing room before the next
	// prompt or status notice, in both modes. Raw mode's last streamed byte
	// left its line un-terminated (fmt.Fprint never appends a newline), so it
	// needs one Fprintln to close that line plus one for the blank line;
	// render mode already newline-terminated its last block in writeBlock, so
	// one is enough — and none at all if the last block was a heading, which
	// already left blankAfter true.
	if p.began {
		if p.md == nil {
			fmt.Fprintln(p.writer())
		}
		if !p.blankAfter {
			fmt.Fprintln(p.writer())
		}
	}
	return p.began
}

// breadcrumbCap bounds the persisted reasoning trace to a short single line.
const breadcrumbCap = 140

// breadcrumb persists a one-line trace of the model's reasoning when a step made
// tool calls but produced no answer prose. Models like north/glm stream their
// "let me do X" narration as reasoning_content, which onReasoning only shows on
// the transient "thinking..." ticker — so without this the narration flashes by
// and vanishes, leaving only the "tool: " action lines. No-op when prose was
// printed (it already persisted), when there were no tool calls (a final answer
// path), or when there was no reasoning. Prints to writer() (the anchor pipe in
// anchored mode, real stdout otherwise — the spinner is already stopped by the
// caller before this runs).
func (p *streamPrinter) breadcrumb(res *AgentResponse) {
	if p.began || res == nil || len(res.Choices) == 0 {
		return
	}
	if len(res.Choices[0].Message.ToolCalls) == 0 {
		return
	}
	line := collapseLine(p.reason.String(), breadcrumbCap)
	if line == "" {
		return
	}
	if w := style.ContentWidth(); w > 0 {
		line = style.Clip(line, w-len(gutterIndent)) // one row: it's a trace, not the answer
	}
	tools.FlushFold()
	fmt.Fprintf(p.writer(), "%s%s\n",
		gutterPrefix(tools.Now()), style.Paint(line, style.Dim))
	p.crumbed = true // thoughtStat: skip, this step's trace already showed
}

// thoughtStatMinSeconds / thoughtStatMinTokens gate the turn-end thought-stat
// line to "meaningful" deliberation — a two-second or 200-token chain of
// thought is worth a line, a token or two of filler narration isn't.
const (
	thoughtStatMinSeconds = 2
	thoughtStatMinTokens  = 200
)

// estimatedReasoningTokens approximates a reasoning-token count from the
// accumulated trace length when the backend didn't report
// completion_tokens_details.reasoning_tokens — the same chars/4 heuristic
// used elsewhere in the session for untokenized text (see
// emitSessionMetrics's InjectedContextTokens: cs.injectedChars / 4).
func estimatedReasoningTokens(trace string) int {
	return len(trace) / 4
}

// thoughtStat is how long a model call spent deliberating — "thought 14s" —
// for the turn footer (footer.go). Uses res.Usage's reported reasoning-token
// count when the backend provides one, otherwise estimates from the
// accumulated trace length, to judge whether the deliberation was substantial.
// "" with no reasoning at all, when neither the elapsed-time nor token
// threshold is met, or when breadcrumb already showed this step's trace.
func (p *streamPrinter) thoughtStat(res *AgentResponse) string {
	if p.crumbed {
		return ""
	}
	trace := p.reason.String()
	if trace == "" {
		return ""
	}
	var elapsed time.Duration
	if !p.start.IsZero() {
		elapsed = time.Since(p.start)
	}
	tok := 0
	if res != nil {
		tok = res.Usage.ReasoningTokens()
	}
	if tok == 0 {
		tok = estimatedReasoningTokens(trace)
	}
	if elapsed < thoughtStatMinSeconds*time.Second && tok <= thoughtStatMinTokens {
		return ""
	}
	return fmt.Sprintf("thought %ds", int(elapsed.Seconds()))
}

// collapseLine flattens s to a single whitespace-collapsed line, capped at cap
// runes with an ellipsis — the short reasoning trace breadcrumb shows.
func collapseLine(s string, cap int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > cap {
		return strings.TrimRight(string(r[:cap]), " ") + "..."
	}
	return s
}

// send runs one model call. In streaming mode (the default) it echoes prose
// live via a streamPrinter and returns streamed=true so Resolve doesn't
// re-print. The blocking fallback keeps the old spinner-around-the-call
// behavior and returns streamed=false (Resolve prints). Either way the spinner
// is fully stopped and the line is clean before this returns.
func (cs *CortexSession) send(ctx context.Context) (res *AgentResponse, streamed bool, err error) {
	// Headless: no spinner, no live token echo — the caller reads the reply
	// from TurnResult and owns all output. Plain blocking Send, UNLESS a
	// served session has wired onThinking (serve_stream.go) to signal the web
	// UI while it deliberates — then stream instead so the reasoning/content
	// transition is observable, still without printing anything to a
	// terminal that doesn't exist.
	if cs.quiet {
		if cs.onThinking == nil {
			res, err = cs.Request.Send(ctx)
			return res, false, err
		}
		res, err = cs.sendQuietObserved(ctx)
		return res, false, err
	}
	// Anchored REPL: no standalone spinner — the "thinking" indicator lives on
	// the pinned status row, and prose streams above it (stdout is redirected to
	// the anchor's pipe). Always streaming here (anchored mode requires it).
	if cs.live != nil {
		cs.live.SetThinking(true, "")
		cs.live.SetStatus(cs.statusStats()) // issue #109: publish the row's figures before the first send
		// Wrap the anchor's own SetThinking so the state light tracks the same
		// on/off transition: on -> thinking (reasoning), off -> streaming (the
		// answer has started). This fires on every tick and reasoning chunk;
		// setPhase only redraws the prompt when the phase actually changes.
		onStatus := func(on bool, tail string) {
			if on {
				cs.setPhase(phaseThinking)
			} else {
				cs.setPhase(phaseStreaming)
			}
			cs.live.SetThinking(on, tail)
		}
		cs.turnStep++
		p := &streamPrinter{md: cs.markdown(), onStatus: onStatus, start: time.Now(), noLeadBlank: cs.turnStep == 1}
		p.startTicker()
		res, err = cs.Request.SendStream(ctx, p.onContent, p.onReasoning)
		p.stopTicker() // before the clear below, so no straggler tick redraws
		p.finish()
		cs.live.SetThinking(false, "")
		p.breadcrumb(res)                  // persist the reasoning trace of a silent tool step
		cs.noteThought(p.thoughtStat(res)) // else: "thought Ns" for the footer, if reasoning was substantial
		return res, true, err
	}
	s := NewSpinner()
	s.Start()
	if !streamingEnabled() {
		res, err = cs.Request.Send(ctx)
		s.Stop()
		return res, false, err
	}
	cs.turnStep++
	p := &streamPrinter{spinner: s, md: cs.markdown(), start: time.Now(), noLeadBlank: cs.turnStep == 1}
	p.startTicker()
	res, err = cs.Request.SendStream(ctx, p.onContent, p.onReasoning)
	p.stopTicker() // before the spinner stops, so no straggler tick relabels
	p.finish()
	if !p.began {
		s.Stop() // stop before the breadcrumb so the line is clean
	}
	p.breadcrumb(res)                  // persist the reasoning trace of a silent tool step
	cs.noteThought(p.thoughtStat(res)) // else: "thought Ns" for the footer, if reasoning was substantial
	return res, true, err
}

// sendQuietObserved runs one model call over SSE with no terminal echo at
// all (quiet mode), but throttles cs.onThinking(true)/(false) around the
// reasoning phase: true on the first reasoning delta, false once answer
// content starts (or once, at the end, if the call produced reasoning but no
// content — e.g. a tool-call-only step). Never forwards the reasoning or
// content text itself, only the on/off transition — see docs on
// CortexSession.onThinking (session_core.go).
func (cs *CortexSession) sendQuietObserved(ctx context.Context) (*AgentResponse, error) {
	thinking := false
	onReasoning := func(string) {
		if !thinking {
			thinking = true
			cs.onThinking(true)
		}
	}
	onContent := func(string) {
		if thinking {
			thinking = false
			cs.onThinking(false)
		}
	}
	res, err := cs.Request.SendStream(ctx, onContent, onReasoning)
	if thinking {
		cs.onThinking(false)
	}
	return res, err
}

// runAnchoredTurn runs one turn with the prompt pinned to the bottom row and
// every byte of turn output funneled above it — the single-turn case of
// runUnderAnchor. The turn's TurnResult is returned (from the pipe-failure
// fallback too, since fn runs on both paths) so the caller can surface the
// turn-boundary receipt (issue #141's "tests changed:" line) — printed AFTER
// the anchor is stopped and stdout restored, so it lands in the terminal's
// scrollback like every other turn-boundary line.
func runAnchoredTurn(session *CortexSession, editor *lineedit.Terminal, input, seed string, images ...TurnImage) (string, TurnResult, error) {
	var res TurnResult
	seedOut, err := runUnderAnchor(session, editor, seed, func(ctx context.Context) error {
		var turnErr error
		// Variadic pass-through: with no images this is exactly session.Turn.
		res, turnErr = session.TurnWithAttachments(ctx, input, images...)
		return turnErr
	})
	return seedOut, res, err
}

// runUnderAnchor runs fn inside a pinned anchor (interactive + render): the
// prompt is pinned to the bottom row and every byte of fn's output
// (fmt.Print, tool-action lines, …) is funneled above it via a stdout pipe;
// keystrokes typed during fn edit the pinned line live. The pinned line is
// erased on return and its (possibly edited) text is returned to seed the
// next prompt. ESC/Ctrl-C cancels ctx.
//
// It is the general form of the anchored turn path: runAnchoredTurn is its
// single-turn specialization (fn = one session.Turn), and the /plan REPL
// command's TurnWithPlan (#150) is a multi-turn one.
func runUnderAnchor(session *CortexSession, editor *lineedit.Terminal, seed string, fn func(ctx context.Context) error) (string, error) {
	anchor, ctx := editor.Anchor(session.Prompt(), seed)
	anchor.SetQueue(session.queued)
	r, w, err := os.Pipe()
	if err != nil {
		// Pipe setup failed (rare): run fn WITHOUT the anchor so it still runs
		// and cancels cleanly, mirroring runAnchoredTurn's fallback.
		draft := anchor.Stop()
		c, stop := editor.Interruptible(context.Background())
		e := fn(c)
		return draft + stop(), e
	}
	realStdout := os.Stdout
	os.Stdout = w
	session.live = anchor
	// stdout is a pipe now, so it reports no width; lay lines out to the
	// anchor's real terminal instead (tool lines right-align and clip to it).
	realWidth := style.TermWidth
	style.TermWidth = anchor.Width
	defer func() { style.TermWidth = realWidth }()
	// Issue #109: push the row's figures at anchor creation so the FIRST turn
	// shows the row immediately — the turn's own startActivity/send pushes
	// refresh it as the turn runs. This is the one cross-goroutine read of
	// session state (the turn's goroutine hasn't started yet, so it's clean).
	anchor.SetStatus(session.statusStats())

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			anchor.EmitLine(sc.Text())
		}
	}()

	turnErr := fn(ctx)

	// Restore stdout, then close the write end so the drain goroutine sees EOF
	// and flushes the last line before we erase the pinned block.
	os.Stdout = realStdout
	session.live = nil
	w.Close()
	<-drained
	r.Close()
	stopped := turnErr != nil || ctx.Err() != nil // before Stop, which cancels ctx
	draft := anchor.Stop()
	var note string
	draft, session.queued, note = settleQueue(draft, anchor.Queued(), stopped)
	if note != "" {
		fmt.Println(style.Paint(note, style.Dim))
	}
	return draft, turnErr
}

// settleQueue decides what happens to the messages queued during a turn. After
// a turn that finished they run next, in order. After one that failed or was
// interrupted nothing runs on its own: they were written expecting that turn's
// result, so they go back into the input, ahead of the draft, for the user to
// send or change.
func settleQueue(draft string, queued []string, stopped bool) (newDraft string, run []string, note string) {
	if !stopped || len(queued) == 0 {
		return draft, queued, ""
	}
	parts := queued
	if draft != "" {
		parts = append(append([]string{}, queued...), draft)
	}
	what := "queued message"
	if len(queued) > 1 {
		what = fmt.Sprintf("%d queued messages", len(queued))
	}
	return strings.Join(parts, "\n"), nil, "stopped early: " + what + " not sent, back in the input"
}

// printTestReceipt prints a turn's (or plan run's) "tests changed" receipt
// (issue #141) to the REPL at the turn boundary — after the anchor is stopped
// and stdout restored — so a removed or shrunk test is reported where the
// person reviewing the turn looks. A no-op for the empty receipt (no test
// file lost anything).
func printTestReceipt(receipt string) {
	if receipt != "" {
		fmt.Println(style.Paint(receipt, style.Warn))
	}
}

// printLintReceipt prints a turn's "lint: …" receipt (issue #129 piece 3,
// the turn-end lint pass) to the REPL at the turn boundary — the turn's
// lint findings, the same fact the model saw in the finalize round and the
// journal carries. A no-op for the empty receipt (a clean turn: no findings
// and no extra round, by the pass's contract).
func printLintReceipt(receipt string) {
	if receipt != "" {
		fmt.Println(style.Paint(receipt, style.Warn))
	}
}

// printTurnReceipt prints a turn's measurement-only receipt (issue #219)
// to the REPL at the turn boundary — after the anchor is stopped and stdout
// restored — so what the turn actually left in the workspace (the git diff
// --stat block, the project's own test/build exit codes, the format hook's
// knowledge) is reported where the person reviewing the turn looks. A no-op
// for the empty receipt (a turn that ran no tools or measured nothing has
// nothing to measure).
func printTurnReceipt(receipt string) {
	if receipt != "" {
		fmt.Println(style.Paint(receipt, style.Dim))
	}
}

// printContradiction prints the label of an answer the receipt contradicts
// (issue #221) under the receipt, as a warning: the answer above it claims
// something the turn's own test or build run does not support.
func printContradiction(label string) {
	if label != "" {
		fmt.Println(style.Paint(label, style.Warn))
	}
}

// printBackendError prints a turn's recovered provider-error notice (issue
// #117) to the REPL at the turn boundary — after the anchor is stopped and
// stdout restored — so a mid-turn 500 the loop recovered from is reported where
// the person reviewing the turn looks, dim (a recovery note, not an error: the
// turn SUCCEEDED). No-op for a nil err (a clean or unrecovered turn — the
// latter already printed by afterTurn).
func printBackendError(err error) {
	if line := backendErrorLine(err); line != "" {
		fmt.Println(style.Paint(line, style.Dim))
	}
}

// printRedactions prints a turn's secret-redaction count (issue #103) to w at
// the turn boundary — the number of secret patterns masked while the turn's
// messages hit the transcript/journal/memory, carried on
// TurnResult.Redactions. It is a dim, non-alarm note (not a warning): the turn
// SUCCEEDED, this is just provenance that a secret the agent read did not reach
// disk. No-op for a zero count (the common case: nothing persisted a secret).
// The caller picks the sink: the REPL passes stdout (a turn-boundary note
// belongs in the scrollback with every other one), the headless `cortex turn`
// driver passes stderr — issue #118's contract that headless stdout is the
// answer only (TestTurnCLIStdoutContractWithRedactions locks the stderr
// routing for the redaction notice specifically).
func printRedactions(w io.Writer, n int) {
	if n > 0 {
		fmt.Fprintln(w, style.Paint(fmt.Sprintf("%d secret pattern(s) redacted from the transcript, journal, and memory this turn", n), style.Dim))
	}
}

// afterTurn is the REPL's post-turn safety net, shared by the normal single
// turn and the /plan (multi-turn) path so the two stay in sync. It reacts to
// the error of a just-completed turn (or plan run):
//
//   - clean: compact at the turn boundary when the context gauge is red —
//     the boundary is the only safe point (mid-turn compaction orphans
//     tool_call sequences);
//   - interrupted (context.Canceled): print "interrupted";
//   - otherwise: print the error, diagnose a model error, and — if the error
//     names a real context-window overflow — learn the window (the gauge and
//     read_file guard self-correct, C2), compact, and ask the user to
//     re-send.
//
// A plan run is up to planStepCap turns in a row — the place context grows
// most — so it must reach this same safety net; without it the /plan path was
// the only multi-turn path that never checked the compaction threshold.
func afterTurn(session *CortexSession, err error) {
	switch {
	case err == nil:
		// Red gauge: compact at the turn boundary, before the window actually
		// overflows. The boundary is the only safe point — mid-turn
		// compaction would orphan tool_call sequences.
		if session.contextRatio() >= compactThreshold {
			compactNow(session, fmt.Sprintf("context at %.0f%%", 100*session.contextRatio()))
		}
	case errors.Is(err, context.Canceled):
		fmt.Println(style.Paint("interrupted", style.Warn))
	default:
		fmt.Printf("turn error: %v\n", err)
		if d := diagnoseModelError(err); d != "" {
			fmt.Println(style.Paint(d, style.Warn))
		}
		// An overflow error names the code model's real window: learn it
		// (the gauge and read_file guard self-correct, C2) and compact so the
		// next request fits. The failed request is in the digest; the user
		// re-asks.
		if real := parseCtxSize(err.Error()); real > 0 {
			session.learnWindow(real)
			compactNow(session, "context overflowed")
			fmt.Println("please re-send your request")
		}
	}
}
