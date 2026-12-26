package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// outage.go keeps a model server's failure from being scored as the model's. A
// run takes hours, and the server can restart or be swapped out meanwhile; on
// 2026-12-26 it was killed for memory and 25 of 30 exercises then "failed" in
// 0.2 s each. An exercise the server interrupted is thrown away and started
// again once the model answers; if that keeps happening its row is env_error,
// which counts as an error and not as a failed exercise.

const (
	// maxAttempts bounds how often one exercise is started.
	maxAttempts = 3
	probeEvery  = 10 * time.Second
)

// outageText matches a turn error that means the server wasn't there: the
// router's refusals, gateway errors, and broken connections. A 4xx about the
// request itself, or a timeout, is not one.
var outageText = regexp.MustCompile(`(?i)model_not_loaded|returned (?:409|5\d\d)\b|stream (?:\((?:409|5\d\d)\)|status (?:409|5\d\d))|connection (?:refused|reset)|unexpected eof|\beof$|no such host|backend unreachable|error (?:executing|reading) agent re|stream: request failed`)

// serverFault returns the server failure that touched a turn, or "". The turn's
// own error isn't enough: when a server dies partway, cortex finishes from what
// it has and reports success, so the journal's model errors are read too.
func serverFault(contextDir, turnError string) string {
	if outageText.MatchString(strings.TrimSpace(turnError)) {
		return turnError
	}
	segments, _ := filepath.Glob(filepath.Join(contextDir, "journal", "model", "*.jsonl"))
	for _, seg := range segments {
		f, err := os.Open(seg)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			var e struct {
				Type    string `json:"type"`
				Payload struct {
					Class  string `json:"class"`
					Status int    `json:"status"`
					Detail string `json:"detail"`
				} `json:"payload"`
			}
			if json.Unmarshal(sc.Bytes(), &e) != nil || (e.Type != "model.failure" && e.Type != "model.recovered_error") {
				continue
			}
			p := e.Payload
			if p.Class == "unreachable" || p.Status == http.StatusConflict || p.Status >= 500 || outageText.MatchString(p.Detail) {
				f.Close()
				return fmt.Sprintf("%s (%d): %s", p.Class, p.Status, p.Detail)
			}
		}
		f.Close()
	}
	return ""
}

// backendProbe asks the model for one token.
type backendProbe struct {
	endpoint, model, key string
	client               *http.Client
}

func newBackendProbe(o *options) *backendProbe {
	p := &backendProbe{endpoint: strings.TrimRight(o.endpoint, "/"), model: o.model, client: &http.Client{Timeout: 2 * time.Minute}}
	switch {
	case o.keyEnv != "":
		p.key = os.Getenv(o.keyEnv)
	case o.keyService != "":
		if out, err := exec.Command("security", "find-generic-password", "-s", o.keyService, "-w").Output(); err == nil {
			p.key = strings.TrimSpace(string(out))
		}
	}
	return p
}

func (p *backendProbe) answer(ctx context.Context) error {
	url := p.endpoint
	if !strings.HasSuffix(url, "/v1") {
		url += "/v1"
	}
	body, _ := json.Marshal(map[string]any{"model": p.model, "max_tokens": 1, "messages": []map[string]string{{"role": "user", "content": "Reply with: ok"}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	res, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", res.StatusCode, b)
	}
	return nil
}

// wait returns once the model answers, or the last error after limit.
func (p *backendProbe) wait(limit, every time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		err := p.answer(context.Background())
		if err == nil || time.Now().Add(every).After(deadline) {
			return err
		}
		time.Sleep(every)
	}
}

// runWithRetries runs one exercise, starting over when the server failed it.
// down is non-nil when the model never came back, and the run should stop.
func runWithRetries(ex Exercise, attempt func(n int) Row, wait func() error) (row Row, down error) {
	for n := 1; ; n++ {
		row = attempt(n)
		row.Attempts = n
		if row.FailureClass != ClassEnv {
			return row, nil
		}
		fmt.Printf("  the model server failed this one, so it isn't scored: %.160s\n", row.Error)
		if err := wait(); err != nil {
			return row, fmt.Errorf("%s stopped answering and didn't come back: %w", ex.ID(), err)
		}
		if n == maxAttempts {
			return row, nil
		}
		fmt.Printf("  the model answers again; starting %s over\n", ex.ID())
	}
}
