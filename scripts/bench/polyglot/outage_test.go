package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerFault(t *testing.T) {
	const swapped = `agent returned 409: {"error":{"loaded":null,"message":"qwen3.8-27b needs slot cuda but it holds nothing ready","type":"model_not_loaded"}}`
	for _, tc := range []struct {
		name, turnError, journal string
		want                     bool
	}{
		{name: "the 2026-12-26 refusal", turnError: swapped, want: true},
		{name: "streamed refusal", turnError: "stream (409): server error: needs slot", want: true},
		{name: "gateway error", turnError: "model call failed after 3 attempts: agent returned 502: bad gateway", want: true},
		{name: "killed mid-reply", turnError: "error reading agent response: unexpected EOF", want: true},
		{name: "nothing listening", turnError: "dial tcp 1.2.3.4:4000: connect: connection refused", want: true},
		{name: "cortex finished from what it had", journal: `{"type":"model.recovered_error","payload":{"class":"not-loaded","status":409,"detail":"x"}}`, want: true},
		{name: "unreachable, recovered", journal: `{"type":"model.recovered_error","payload":{"class":"unreachable","detail":"x"}}`, want: true},

		{name: "clean turn"},
		{name: "out of time", turnError: "turn exceeded 10m0s"},
		{name: "a bad request is the harness's own", turnError: "agent returned 400: invalid tool schema"},
		{name: "an exercise about exit code 500", turnError: "exit status 1"},
		{name: "a rejected key won't fix itself", turnError: "agent returned 401: missing key"},
		{name: "context overflow, recovered", journal: `{"type":"model.recovered_error","payload":{"class":"","status":400,"detail":"exceeds context"}}`},
		{name: "another journal entry", journal: `{"type":"model.substitution","payload":{"reason":"returned 503"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.journal != "" {
				writeFileBestEffort(filepath.Join(dir, "journal", "model", "0001.jsonl"), []byte(tc.journal+"\n"))
			}
			if got := serverFault(dir, tc.turnError); (got != "") != tc.want {
				t.Errorf("fault = %q, want one: %v", got, tc.want)
			}
		})
	}
}

func TestRunWithRetries(t *testing.T) {
	ex := Exercise{Lang: languages["rust"], Name: "decimal"}
	for _, tc := range []struct {
		name             string
		outages          int // attempts the server fails before a real one
		waitErr          error
		attempts, waited int
		class            string
		stopped          bool
	}{
		{name: "no outage", attempts: 1, class: ClassWrongCode},
		{name: "comes back", outages: 1, attempts: 2, waited: 1, class: ClassWrongCode},
		{name: "keeps failing", outages: 9, attempts: maxAttempts, waited: maxAttempts, class: ClassEnv},
		{name: "never comes back", outages: 9, waitErr: errors.New("refused"), attempts: 1, waited: 1, class: ClassEnv, stopped: true},
	} {
		waited := 0
		row, down := runWithRetries(ex, func(n int) Row {
			if n <= tc.outages {
				return Row{FailureClass: ClassEnv, Error: "409"}
			}
			return Row{FailureClass: ClassWrongCode}
		}, func() error { waited++; return tc.waitErr })
		if row.Attempts != tc.attempts || waited != tc.waited || row.FailureClass != tc.class || (down != nil) != tc.stopped {
			t.Errorf("%s: attempts %d, waited %d, class %q, stopped %v", tc.name, row.Attempts, waited, row.FailureClass, down)
		}
	}
}

func TestBackendWait(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("asked %s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if asked.Add(1) < 3 {
			w.WriteHeader(http.StatusConflict)
		}
	}))
	defer srv.Close()
	t.Setenv("OUTAGE_TEST_KEY", "k")
	p := newBackendProbe(&options{endpoint: srv.URL, model: "m", keyEnv: "OUTAGE_TEST_KEY"})
	if err := p.wait(5*time.Second, time.Millisecond); err != nil || asked.Load() != 3 {
		t.Errorf("err %v after %d asks, want an answer on the third", err, asked.Load())
	}
	srv.Close()
	if err := p.wait(10*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Error("a server that stays down must be reported")
	}
}

func TestSummaryLeavesOutServerFailures(t *testing.T) {
	var b strings.Builder
	PrintSummary(&b, RunMeta{Language: "rust"}, []Row{{Lang: "rust", Pass: true}, {Lang: "rust", FailureClass: ClassWrongCode}, {Lang: "rust", FailureClass: ClassEnv}})
	for _, want := range []string{"1/2 (50.0%)", "1 not scored: the model server failed them"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("summary is missing %q:\n%s", want, b.String())
		}
	}
}
