package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestSettleQueue(t *testing.T) {
	tests := []struct {
		name      string
		draft     string
		queued    []string
		stopped   bool
		wantDraft string
		wantRun   []string
		wantNote  string
	}{
		{"a finished turn runs the queue", "dra", []string{"a", "b"}, false, "dra", []string{"a", "b"}, ""},
		{"a stopped turn sends nothing", "dra", []string{"a", "b"}, true, "a\nb\ndra", nil, "2 queued messages not sent"},
		{"one message, no draft", "", []string{"a"}, true, "a", nil, "queued message not sent"},
		{"nothing queued, nothing said", "dra", nil, true, "dra", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			draft, run, note := settleQueue(tt.draft, tt.queued, tt.stopped)
			if draft != tt.wantDraft || !reflect.DeepEqual(run, tt.wantRun) {
				t.Errorf("draft %q run %q, want %q %q", draft, run, tt.wantDraft, tt.wantRun)
			}
			if !strings.Contains(note, tt.wantNote) || (tt.wantNote == "") != (note == "") {
				t.Errorf("note = %q, want it to mention %q", note, tt.wantNote)
			}
		})
	}
}
