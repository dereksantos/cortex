package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/dereksantos/cortex/internal/journal"
	"github.com/dereksantos/cortex/internal/style"
)

// fleet_heal.go recovers a turn whose model was swapped out from under it
// (issue #323). A fleet router refuses a request for a model it no longer
// holds. Startup already picks a model that is up (resident.go); this is the
// same choice made mid-session, for the request in hand:
//
//   - the model is back, or on its way back: wait for it, then send again;
//   - another coding model is up: switch to it for the rest of the session;
//   - a helper's pinned model is gone: use the code model;
//   - the slot is mid-swap: wait and look again.
//
// It never asks the router to load anything: whoever swapped the model wanted
// the slot, and loading ours would take theirs. /model does that on request.

// fleetHealSends caps re-sends for one failed call, for a slot that keeps
// changing hands.
const fleetHealSends = 3

// Overridden by tests.
var (
	fleetHealPoll    = 2 * time.Second
	fleetHealTimeout = 5 * time.Minute // the same patience /model's swap has
)

// tryFleetHeal is tryHeal for a fleet router; see its return values there.
func (cs *CortexSession) tryFleetHeal(ctx context.Context, role string, req *AgentRequest, inner Sender, cause error) (*AgentResponse, bool, bool, *pendingFailure) {
	refused := func(err error) bool {
		s := errStatus(err)
		return s == http.StatusConflict || s == http.StatusNotFound
	}
	endpoint, key := cs.Config.backendEndpoint(), cs.Config.backendKey()
	if !refused(cause) || len(cs.Fleet) == 0 || req.BaseURL != endpoint {
		return nil, false, false, nil
	}
	if h, _, ok := fleetHead(ctx, endpoint, key, "/"); !ok || h.Get("x-fleet") == "" {
		return nil, false, false, nil
	}
	pf := &pendingFailure{role: role, model: req.Model, class: classNotLoaded}

	waiting := ""
	wait := func(why string) bool {
		if why != waiting {
			waiting = why
			fmt.Fprintln(os.Stderr, style.Paint("cortex: "+why, style.Warn))
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(fleetHealPoll):
			return true
		}
	}
	deadline := time.Now().Add(fleetHealTimeout)
	for sends := 0; sends < fleetHealSends && time.Now().Before(deadline); {
		h, _, ok := fleetHead(ctx, endpoint, key, "/")
		if !ok {
			return nil, false, false, pf
		}
		state := func(m string) string { return modelState(ctx, endpoint, key, m) }
		switch now := state(req.Model); now {
		case "ready":
			// Back already: send the request as it is.
		case "loading":
			if !wait(req.Model + " is loading on the fleet; waiting for it") {
				return nil, false, false, nil
			}
			continue
		case "":
			return nil, false, false, pf // the router stopped answering
		default:
			pick := cs.fleetStandIn(h, role, req, state)
			if pick == "" {
				if !strings.Contains(h.Get("x-fleet-slots"), "~") {
					return nil, false, false, pf
				}
				if !wait("the fleet is swapping models; waiting to see what comes up") {
					return nil, false, false, nil
				}
				continue
			}
			cs.fleetSwitch(role, req, pick, now)
		}
		sends++
		res, streamed, err := inner.Send(ctx, req)
		if err == nil {
			return res, streamed, true, nil
		}
		if ctx.Err() != nil {
			return nil, false, false, nil
		}
		if streamed || !refused(err) {
			return nil, false, false, pf
		}
	}
	return nil, false, false, pf
}

// fleetStandIn picks the model to use instead of req's: the code model for a
// helper that had its own, else a coding model that is up.
func (cs *CortexSession) fleetStandIn(h http.Header, role string, req *AgentRequest, state func(string) string) string {
	if role != roleCode && cs.Request != nil && cs.Request.Model != req.Model && state(cs.Request.Model) == "ready" {
		return cs.Request.Model
	}
	return residentCoder(h, cs.Fleet, state)
}

// fleetSwitch moves req, and every binding that shared its model, to pick, says
// so, and journals it. Config on disk is untouched.
func (cs *CortexSession) fleetSwitch(role string, req *AgentRequest, pick, why string) {
	old, info := req.Model, cs.Fleet[pick]
	reason := "swapped out on the fleet (" + why + ")"
	if role != roleCode && cs.Config.jobModel(role) == old {
		cs.Config.clearJobModel(role)
	}
	effort := degradeForThinkingMode(req.Effort, info.thinkingMode())
	cs.rebindAfterHeal(req, old, pick, info.MaxInput)
	if req != cs.Request {
		applyEffort(req, dialectFor(false), effort)
	}
	fmt.Fprintln(os.Stderr, style.Paint(fmt.Sprintf("cortex: %s was %s; continuing on %s. /model %s loads it again.", old, reason, pick, old), style.Warn))
	if dir := cs.healJournalDir(); dir != "" {
		_ = appendModelSubstitution(dir, journal.ModelSubstitutionPayload{Role: role, Old: old, New: pick, Reason: "mid-session: " + reason})
	}
}
