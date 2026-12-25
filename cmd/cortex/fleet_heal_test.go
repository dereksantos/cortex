package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// swapRouter is a fleet router whose slot changes hands: each GET of "/" moves
// to the next scripted view, and the last one repeats.
type swapRouter struct {
	mu    sync.Mutex
	views []routerView
	at    int
}

type routerView struct {
	slots  string
	states map[string]string
}

func (r *swapRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := strings.CutPrefix(req.URL.Path, "/v1/models/"); ok {
		s := r.views[r.at].states[m]
		if s == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("x-model-state", s)
		return
	}
	if req.URL.Path == "/" {
		if r.at < len(r.views)-1 {
			r.at++
		}
		w.Header().Set("x-fleet", "switchboard/0.4.0")
		w.Header().Set("x-fleet-slots", r.views[r.at].slots)
	}
}

var errSwappedOut = &modelCallError{Status: 409, Class: classNotLoaded, Model: "big", Detail: `{"error":{"type":"model_not_loaded"}}`}

func TestFleetHeal(t *testing.T) {
	oldPoll, oldTimeout := fleetHealPoll, fleetHealTimeout
	fleetHealPoll, fleetHealTimeout = time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { fleetHealPoll, fleetHealTimeout = oldPoll, oldTimeout })
	first := routerView{} // consumed by the "is this a fleet?" check
	up := func(m string) routerView { return routerView{slots: "gpu=" + m, states: map[string]string{m: "ready"}} }
	withBig := func(v routerView, s string) routerView {
		st := map[string]string{"big": s}
		for k, x := range v.states {
			st[k] = x
		}
		return routerView{slots: v.slots, states: st}
	}
	off := false

	for _, tc := range []struct {
		name     string
		views    []routerView
		role     string
		pin      string // subagents.study.model; the request runs on it
		cause    error
		fails    int // how many sends the inner sender refuses
		selfHeal *bool
		wantOK   bool
		sent     []string
		coder    string
		window   int
	}{
		{name: "swapped for another coder", views: []routerView{first, withBig(up("small"), "loadable")}, cause: errSwappedOut, fails: 1,
			wantOK: true, sent: []string{"big", "small"}, coder: "small", window: 32_000},
		{name: "streamed refusal", views: []routerView{first, withBig(up("small"), "loadable")}, cause: errors.New("stream (409): server error: big needs slot"), fails: 1,
			wantOK: true, sent: []string{"big", "small"}, coder: "small", window: 32_000},
		{name: "on its way back: waits, keeps the model", views: []routerView{first, {slots: "gpu=~big", states: map[string]string{"big": "loading"}}, up("big")}, cause: errSwappedOut, fails: 1,
			wantOK: true, sent: []string{"big", "big"}, coder: "big", window: 100_000},
		{name: "slot mid-swap: waits, then takes what comes up", views: []routerView{first, {slots: "gpu=~small", states: map[string]string{"big": "loadable", "small": "loading"}}, withBig(up("small"), "loadable")}, cause: errSwappedOut, fails: 1,
			wantOK: true, sent: []string{"big", "small"}, coder: "small", window: 32_000},
		{name: "only a judge is up: gives up", views: []routerView{first, withBig(up("judge"), "loadable")}, cause: errSwappedOut, fails: 9,
			sent: []string{"big"}, coder: "big", window: 100_000},
		{name: "swap never finishes: gives up", views: []routerView{first, {slots: "gpu=~small", states: map[string]string{"big": "loadable", "small": "loading"}}}, cause: errSwappedOut, fails: 9,
			sent: []string{"big"}, coder: "big", window: 100_000},
		{name: "keeps being refused: bounded", views: []routerView{first, up("big")}, cause: errSwappedOut, fails: 99,
			sent: []string{"big", "big", "big", "big"}, coder: "big", window: 100_000},
		{name: "helper's pinned model gone: uses the code model", views: []routerView{first, up("big")}, role: roleStudy, pin: "tiny", cause: errSwappedOut, fails: 1,
			wantOK: true, sent: []string{"tiny", "big"}, coder: "big", window: 100_000},
		{name: "another error is left alone", views: []routerView{first, up("small")}, cause: &modelCallError{Status: 500, Class: classServer}, fails: 9,
			sent: []string{"big"}, coder: "big", window: 100_000},
		{name: "self_heal off", views: []routerView{first, up("small")}, cause: errSwappedOut, fails: 9, selfHeal: &off,
			sent: []string{"big"}, coder: "big", window: 100_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(&swapRouter{views: tc.views})
			defer srv.Close()
			cs := &CortexSession{quiet: true, Window: 100_000,
				Config: &Config{Backend: Backend{Type: "switchboard", Endpoint: srv.URL}, Network: NetworkConfig{SelfHeal: tc.selfHeal},
					Subagents: SubagentsConfig{Study: SubagentProfileConfig{Model: tc.pin}}},
				Request: &AgentRequest{Model: "big", BaseURL: srv.URL},
				Fleet:   Fleet{"big": {MaxInput: 100_000, Role: "coder"}, "small": {MaxInput: 32_000, Role: "coder"}, "judge": {Role: "reasoner"}, "tiny": {Role: "reasoner"}}}
			role, req := roleCode, cs.Request
			if tc.role != "" {
				role, req = tc.role, &AgentRequest{Model: tc.pin, BaseURL: srv.URL}
			}
			var sent []string
			var err error
			captureStderr(t, func() {
				_, _, err = cs.healingSender(role, failNTimes(tc.fails, tc.cause, &sent)).Send(context.Background(), req)
			})
			if (err == nil) != tc.wantOK {
				t.Errorf("err = %v, want recovered=%v", err, tc.wantOK)
			}
			if err != nil && !errors.Is(err, tc.cause) {
				t.Errorf("the original error must surface, got %v", err)
			}
			if !reflect.DeepEqual(sent, tc.sent) {
				t.Errorf("sent to %v, want %v", sent, tc.sent)
			}
			if cs.Request.Model != tc.coder || cs.Window != tc.window {
				t.Errorf("session is on %s window %d, want %s window %d", cs.Request.Model, cs.Window, tc.coder, tc.window)
			}
			if tc.pin != "" && cs.Config.jobModel(tc.role) != "" {
				t.Error("a pin to a model that is gone should be dropped for the session")
			}
		})
	}
}

// TestFleetHealStopsOnCancel: Ctrl-C during the wait ends it at once.
func TestFleetHealStopsOnCancel(t *testing.T) {
	srv := httptest.NewServer(&swapRouter{views: []routerView{{slots: "gpu=~big", states: map[string]string{"big": "loading"}}}})
	defer srv.Close()
	cs := &CortexSession{quiet: true, Config: &Config{Backend: Backend{Endpoint: srv.URL}},
		Request: &AgentRequest{Model: "big", BaseURL: srv.URL}, Fleet: Fleet{"big": {}}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	var sent []string
	start := time.Now()
	captureStderr(t, func() {
		_, _, _ = cs.healingSender(roleCode, failNTimes(9, errSwappedOut, &sent)).Send(ctx, cs.Request)
	})
	if took := time.Since(start); took > fleetHealPoll {
		t.Errorf("cancel took %v", took)
	}
	if len(sent) != 1 {
		t.Errorf("sent %v after a cancel, want only the first request", sent)
	}
}
