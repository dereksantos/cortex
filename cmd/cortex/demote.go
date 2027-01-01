package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dereksantos/cortex/internal/cache"
	"github.com/dereksantos/cortex/internal/tools"
)

// replayWorkingSet rebuilds the demotion state from a resumed transcript.
// turns[i] is the 1-based ordinal stamped on msgs[i] when it was written (0 =
// seed/system). A well-formed history is an unstamped prefix followed by
// consecutive ordinals K,K+1,… — replayed into exact spans (K need not be 1:
// a transcript Compact starts continues the session's numbering). Anything
// else (a legacy unstamped file, a gap) falls back to keeping the whole
// history hydrated — base = len(msgs), so wireMessages sends it all as
// pre-turn prefix and only new turns demote.
// Returns the working set and the highest ordinal seen, so the session can
// continue numbering (cs.turns) without colliding with existing stamps.
func (cs *CortexSession) replayWorkingSet(msgs []Message, turns []int) (*cache.WorkingSet, int) {
	if len(msgs) == 0 {
		return cs.newWorkingSet(0), 0
	}

	// Find base = index of the first non-zero stamp
	base := 0
	for base = range turns {
		if turns[base] != 0 {
			break
		}
	}
	if turns[base] == 0 {
		// All zeros (no stamps at all)
		return cs.newWorkingSet(len(msgs)), 0
	}

	// Validate in ONE pass before building anything: from base on, stamps must
	// be non-decreasing, increase only by exactly 1, and never return to zero.
	valid := true
	for i := base + 1; i < len(turns); i++ {
		if turns[i] == 0 {
			// Zero stamp after base is invalid
			valid = false
			break
		}
		if turns[i] < turns[i-1] {
			// Decreasing stamp is invalid
			valid = false
			break
		}
		if turns[i] > turns[i-1]+1 {
			// Gap (increase by more than 1) is invalid
			valid = false
			break
		}
	}

	if !valid {
		// Invalid sequence, fallback to keeping everything hydrated
		maxStamp := 0
		for _, t := range turns {
			if t > maxStamp {
				maxStamp = t
			}
		}
		return cs.newWorkingSet(len(msgs)), maxStamp
	}

	// Valid sequence: build the working set by grouping consecutive equal ordinals
	ws := cs.newWorkingSet(base)
	var lastOrdinal int

	// Walk the stamped region grouping consecutive equal ordinals
	start := base
	for i := base; i < len(turns); i++ {
		lastOrdinal = turns[i]
		// Check if next element is different or we're at the end
		if i+1 < len(turns) && turns[i+1] != turns[i] {
			// End of current group
			ws.AddTurn(cache.TurnSpan{
				Start:  start,
				End:    i + 1,
				Tokens: estTurnTokens(msgs[start : i+1]),
			})
			start = i + 1
		}
	}

	// Add the last group if we haven't added it yet
	if start < len(turns) {
		ws.AddTurn(cache.TurnSpan{
			Start:  start,
			End:    len(turns),
			Tokens: estTurnTokens(msgs[start:]),
		})
	}

	return ws, lastOrdinal
}

// outlineHeader labels zone A for the model: demoted turns it can no longer
// see verbatim, with citations into the session transcript.
const outlineHeader = "Session so far — older turns, demoted to this outline. Their raw messages are retrievable: call recall with a turn's @session/… citation. If something you need is not in the outline text, recall the likeliest turn before concluding it is unavailable."

// outlineFoldGoal directs the summarizer when the outline zone outgrows its
// budget. Citations MUST survive the fold — they are what keeps demotion
// lossless (recall resolves them).
const outlineFoldGoal = "Fold these demoted-turn outline entries into one compact digest. For every turn keep a short clause saying what it was about (its topic and any fact it recorded — enough that a reader knows which turn to recall), followed by its [@session/…#m…-…] citation verbatim — never drop, merge, or rewrite the coordinates. Compress by shortening clauses, not by omitting turns."

// foldSummarize is the seam tests stub (mirrors compactSummarize in session.go).
var foldSummarize = func(ctx context.Context, cs *CortexSession, content string, window int) (string, bool, error) {
	return cs.SummarizeText(ctx, content, outlineFoldGoal, window)
}

// renderOutlineBlock assembles zone A: header, any folded digest, then the
// live entries.
func (cs *CortexSession) renderOutlineBlock() string {
	parts := []string{outlineHeader}
	if cs.outlineFolded != "" {
		parts = append(parts, cs.outlineFolded)
	}
	if len(cs.outline) > 0 {
		parts = append(parts, cache.RenderOutline(cs.outline))
	}
	return strings.Join(parts, "\n\n")
}

// foldOutlineIfNeeded folds the oldest half of the outline entries into the
// digest when the zone exceeds its budget (window/8 by default, configurable
// via context.outline_fraction — docs/configuration.md,
// cs.Config.outlineBudget). Rare by construction; a summarizer failure just
// skips the fold — the outline stays big but correct.
func (cs *CortexSession) foldOutlineIfNeeded(ctx context.Context) {
	if len(cs.outline) < 2 {
		return
	}
	budget := cs.Config.outlineBudget(cs.windowSize())
	if cache.TokensOf(len(cs.renderOutlineBlock())) <= budget {
		return
	}
	n := len(cs.outline) / 2
	content := cs.outlineFolded
	if content != "" {
		content += "\n\n"
	}
	content += cache.RenderOutline(cs.outline[:n])
	digest, _, err := foldSummarize(ctx, cs, content, budget)
	if err != nil || strings.TrimSpace(digest) == "" {
		return
	}
	cs.outlineFolded = restoreCitations(content, strings.TrimSpace(digest))
	cs.outline = append([]cache.OutlineEntry(nil), cs.outline[n:]...)
}

// foldCitationRe matches the transcript coordinates outline entries carry.
var foldCitationRe = regexp.MustCompile(`@session/[A-Za-z0-9-]+#m\d+-\d+`)

// restoreCitations enforces the fold's losslessness invariant mechanically:
// any citation present in the folded material but missing from the digest is
// appended, so demoted turns stay reachable via recall no matter what the
// summarizer did (the fold goal asks it to keep them; this guarantees it).
func restoreCitations(content, digest string) string {
	var missing []string
	seen := map[string]bool{}
	for _, c := range foldCitationRe.FindAllString(content, -1) {
		if !seen[c] && !strings.Contains(digest, c) {
			missing = append(missing, "["+c+"]")
		}
		seen[c] = true
	}
	if len(missing) == 0 {
		return digest
	}
	return digest + "\nOther folded turns (recall for detail): " + strings.Join(missing, " ")
}

// turnOutlineEntry converts a completed turn (slice of messages) into a
// deterministic outline entry for demotion.
func turnOutlineEntry(turn int, span cache.TurnSpan, msgs []Message, sessionID string) cache.OutlineEntry {
	// User: msgs[0] is the real user input; later RoleUser messages are harness injections
	userContent := ""
	if len(msgs) > 0 && msgs[0].Role == "user" {
		userContent = msgs[0].Content
	}
	// An image the user attached to the turn would otherwise demote as its
	// base64 payload (or as nothing at all): name it instead — the citation
	// below is what brings the bytes back via recall (#217).
	if len(msgs) > 0 && msgs[0].Role == "user" && hasImageContent(msgs[0]) {
		userContent = "[attached image — recall the citation below for the raw parts] " + userContent
	}
	if r := []rune(userContent); len(r) > outlineUserCap {
		userContent = string(r[:outlineUserCap]) + "… (truncated; recall the citation below for the rest)"
	}

	// Build map from ToolCallID to its outcome label by scanning RoleTool messages
	resultMap := make(map[string]string)
	for _, msg := range msgs {
		if msg.Role == "tool" {
			switch {
			case strings.HasPrefix(msg.Content, "Error:"):
				resultMap[msg.ToolCallID] = "[err]"
			case tools.OutcomeUnknown(msg.Content):
				// The turn was stopped, or Cortex exited, before this call
				// finished: neither label above is known to be true.
				resultMap[msg.ToolCallID] = "[outcome unknown]"
			default:
				resultMap[msg.ToolCallID] = "[ok]"
			}
		}
	}

	// Actions: walk assistant messages in order, collect tool call labels
	var actions []string
	for _, msg := range msgs {
		if msg.Role != "assistant" {
			continue
		}
		for _, call := range msg.ToolCalls {
			label := call.ActivityLabel()
			outcome, exists := resultMap[call.ID]
			if !exists {
				outcome = "[ok]" // default to ok when no result message found
			}
			label += " " + outcome
			actions = append(actions, label)
			// An image the harness spliced onto the corresponding tool result
			// (read_file on an image, #217) is named in the same action list —
			// the demoted entry says an image was in play, and the citation
			// brings it back; the bytes themselves never enter the outline.
			for _, im := range msgs {
				if im.Role == "tool" && im.ToolCallID != "" && im.ToolCallID == call.ID && hasImageContent(im) {
					actions = append(actions, "image attached")
				}
			}
		}
	}

	// ReplyHead: first line of the LAST assistant message with no tool calls and non-empty content
	var replyHead string
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if msg.Role == "assistant" && len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) != "" {
			replyHead = strings.TrimSpace(msg.Content)
			if nl := strings.IndexByte(replyHead, '\n'); nl >= 0 {
				replyHead = replyHead[:nl]
			}
			break
		}
	}

	// Citation: deterministic transcript coordinate
	citation := ""
	if sessionID != "" {
		citation = fmt.Sprintf("@session/%s#m%d-%d", sessionID, span.Start, span.End)
	}

	return cache.OutlineEntry{
		Turn:      turn,
		User:      userContent,
		Actions:   actions,
		ReplyHead: replyHead,
		Citation:  citation,
	}
}

// estTurnTokens estimates the token size of a turn's messages.
// It sums len(Content) for each message plus len(Function.Name)+len(Function.Arguments)
// for each ToolCall, then converts to tokens using cache.TokensOf. Image
// parts are NOT text in Content (they ride the wire-only Parts field, and
// the transcript keeps only the short marker string), so each one is
// booked separately at the documented per-image estimate
// (tools.ImageTokensOf over its decoded bytes) — an image must count
// toward the window it occupies or demotion steers by a size the prompt
// doesn't have (#217). Text-only turns are byte-for-byte unchanged.
func estTurnTokens(msgs []Message) int {
	sum := 0
	for _, msg := range msgs {
		sum += len(msg.Content)
		for _, call := range msg.ToolCalls {
			sum += len(call.Function.Name) + len(call.Function.Arguments)
		}
	}
	return cache.TokensOf(sum) + imageTokensOf(msgs)
}

// imageTokensOf sums the documented per-image estimate over every image
// part across msgs: tools.ImageTokensOf (decoded bytes ÷ 3 — the
// base64-on-the-wire billing rule) per part. Zero for text-only
// messages, so every existing estimate stays byte-for-byte.
//
// Two part shapes, booked differently and ONCE each (#218):
//
//   - a data: URI carries its own bytes, so the part is priced from them
//     (imageDataURIRawBytes, without decoding);
//   - an http(s) URL names remote bytes whose size is not knowable here, so
//     it is booked at the documented upper bound — the shipped image cap.
//     The bound is a property of the PART, not of its text: a 4000-character
//     URL is still one image of unknown size, so the URL string's length must
//     never enter the arithmetic (pricing it as text would under-estimate one
//     image and, worse, make the booking depend on how the reference was
//     spelled).
//
// A resumed image result — the `[image:` marker text with NO Parts —
// books nothing extra: after resume no image goes on the wire, only the
// ~30-token marker, whose bytes are already counted by estTurnTokens'
// len(Content) term (#217). Booking it at the cap inflated a resumed
// turn by 500k tokens of fiction — more than a whole 131k window — and
// steered demotion by a size the prompt doesn't have.
//
// No double-booking term is needed, and none is added: each image reaches
// the window as exactly one part on one message (read_file's result splices
// its one attachment; a turn splices its attachment list, whose marker text
// is not present in the transcript at all — the human's input is kept as
// typed), so "one part = one image = one booking" already holds. The
// per-message loop is what makes that true for a turn carrying several
// images: N parts bill N times, and the same reference appearing twice would
// be a duplicated attachment rather than two images.
func imageTokensOf(msgs []Message) int {
	tokens := 0
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			if !p.HasImage() {
				continue
			}
			tokens += tools.ImageTokensOf(imagePartBytes(p.ImageURL))
		}
	}
	return tokens
}

// imagePartBytes is the byte size an image part stands for, branching
// explicitly on the two shapes so a caller can see which is which:
// a data: URI's own decoded size, or the unknown-size upper bound for a
// remote URL. Delegates to imageDataURIRawBytes, which implements exactly
// that split; named separately so the token math reads as the policy it is.
func imagePartBytes(imageURL string) int {
	if strings.HasPrefix(imageURL, "data:") {
		return imageDataURIRawBytes(imageURL)
	}
	return defaultImageTokenBookingBytes
}

// defaultImageTokenBookingBytes is the size an http(s) image URL (whose
// bytes are not local, so its size is unknown) is booked at: the shipped
// image cap, as an upper-bound estimate. (A resumed marker-only result
// books NOTHING — see imageTokensOf; it was this constant misapplied
// there that inflated resumed turns by a phantom 500k tokens.)
//
// Where a URL image part comes from today: nowhere in Cortex's own paths.
// An @mentioned image URL is DOWNLOADED and sent as a data URI (step 2's
// mention loader hands the bytes to the #217/#218 leaf), and read_file
// attaches bytes it read — so the parts Cortex builds always carry a data:
// URI and are priced from their real bytes. The URL branch is the backstop
// for a part that arrives some other way: a resumed transcript replaying a
// part a provider once accepted, or a future adapter that forwards a URL
// rather than fetching it. That is why it stays an upper bound — an
// unknown-size image must be assumed to fill the cap, or a session carrying
// one would never demote.
const defaultImageTokenBookingBytes = 1_500_000

// imageDataURIRawBytes reports how many raw bytes a data-URI image part
// carries without running the decode (base64: ⌈n/4⌉·3 minus padding). An
// http(s) image URL (size unknown locally) is booked at the cap.
func imageDataURIRawBytes(url string) int {
	i := strings.Index(url, ";base64,")
	if !strings.HasPrefix(url, "data:") || i < 0 {
		return defaultImageTokenBookingBytes
	}
	b64 := url[i+len(";base64,"):]
	if b64 == "" {
		return 0
	}
	pad := 0
	if strings.HasSuffix(b64, "==") {
		pad = 2
	} else if strings.HasSuffix(b64, "=") {
		pad = 1
	}
	return (len(b64)+3)/4*3 - pad
}

// hasImageContent reports whether a message carries image parts on the
// wire (#217). A resumed transcript's marker-only result does NOT count:
// no image is in its prompt, so neither the outline's "image attached"
// action nor the /context legend's image count should claim one.
func hasImageContent(msg Message) bool {
	for _, p := range msg.Parts {
		if p.HasImage() {
			return true
		}
	}
	return false
}

// outlineUserCap is the maximum runes for a demoted user message to stay verbatim.
// Beyond this, the outline keeps the head and the citation covers the rest.
const outlineUserCap = 500
