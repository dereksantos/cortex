package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// bootstrap_trial.go lets the first-run picker open before its
// recommended model has answered. A model's test request can take many
// seconds, because it may load the model, so it runs beside the list, which
// repaints as the result arrives.

// modelTests holds one test request per server and model. Safe for use from
// the picker's view and the goroutines running the tests.
type modelTests struct {
	mu    sync.Mutex
	tests map[string]*modelTest
}

type modelTest struct {
	started time.Time
	done    chan struct{} // closed once res is set
	res     smokeResult
}

func newModelTests(finished map[string]smokeResult) *modelTests {
	t := &modelTests{tests: map[string]*modelTest{}}
	for k, res := range finished {
		t.set(k, res)
	}
	return t
}

// set records a finished result.
func (t *modelTests) set(key string, res smokeResult) {
	m := &modelTest{done: make(chan struct{}), res: res}
	close(m.done)
	t.mu.Lock()
	t.tests[key] = m
	t.mu.Unlock()
}

// start runs try in the background and returns its test. One that is running
// or has passed is returned as it is; one that failed is tried again.
func (t *modelTests) start(key string, try func() error) *modelTest {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.tests[key]; m != nil {
		select {
		case <-m.done:
			if m.res.OK {
				return m
			}
		default:
			return m
		}
	}
	m := &modelTest{started: time.Now(), done: make(chan struct{})}
	t.tests[key] = m
	go func() {
		res := smokeResult{OK: true}
		if err := try(); err != nil {
			res = smokeResult{Err: shortErr(err), cause: err}
		}
		res.Took = time.Since(m.started)
		m.res = res
		close(m.done)
	}()
	return m
}

// status reports a test: its result once finished, else how long it has been
// running. known is false for a model that hasn't been tried.
func (t *modelTests) status(key string) (res smokeResult, running time.Duration, known bool) {
	t.mu.Lock()
	m := t.tests[key]
	t.mu.Unlock()
	if m == nil {
		return smokeResult{}, 0, false
	}
	select {
	case <-m.done:
		return m.res, 0, true
	default:
		return smokeResult{}, max(time.Since(m.started), 1), true
	}
}

// surveyServers is detectLocal without the test requests: it lists the servers
// and names the first usable model, untried.
func surveyServers(ctx context.Context, client *http.Client, specs []localServerSpec, tier ModelSuggestion) localDetection {
	start := time.Now()
	det := localDetection{Servers: listLocalServers(ctx, client, specs), Tested: map[string]smokeResult{}, Checked: len(specs)}
	det.Took = time.Since(start)
	for _, s := range det.Servers {
		if s.NeedsKey {
			continue
		}
		if o, ok := offerFor(ctx, client, s, tier); ok {
			det.Offer = &o
			break
		}
	}
	return det
}
