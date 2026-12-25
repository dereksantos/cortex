package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dereksantos/cortex/pkg/llm"
)

// TestStreamedErrorsClassifyLikeBlockingOnes sends each failure through the
// real streaming client. A JSON error body and a plain one word the status
// differently ("stream (404)", "stream status 404"); both must reach the same
// class as the blocking path, or the REPL, which streams, never heals.
func TestStreamedErrorsClassifyLikeBlockingOnes(t *testing.T) {
	for _, tc := range []struct {
		status    int
		message   string
		want      modelErrClass
		transient bool
	}{
		{401, "bad key", classAuth, false},
		{404, "No endpoints found for x", classModelMissing, false},
		{400, "x is not a valid model ID", classModelMissing, false},
		{400, "bad request", classUnknown, false},
		{409, "x needs slot cuda but it holds y", classNotLoaded, false},
		{429, "slow down", classRateLimited, true},
		{503, "overloaded", classServer, true},
	} {
		for _, body := range []string{
			fmt.Sprintf(`{"error":{"message":%q}}`, tc.message),
			tc.message,
		} {
			t.Run(fmt.Sprintf("%d/%.8s", tc.status, body), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, body)
				}))
				defer srv.Close()
				_, err := llm.StreamChat(context.Background(), srv.Client(), srv.URL, "", []byte(`{}`), nil, nil)
				if err == nil {
					t.Fatal("want an error")
				}
				if got := classifyModelError(fmt.Errorf("model call failed: %w", err)); got != tc.want {
					t.Errorf("class of %q = %q, want %q", err, got, tc.want)
				}
				if got := classifyStatus(tc.status, body); got != tc.want {
					t.Errorf("blocking class = %q, want %q", got, tc.want)
				}
				if got := retryableStreamErr(err); got != tc.transient {
					t.Errorf("retryable(%q) = %v, want %v", err, got, tc.transient)
				}
			})
		}
	}
}
