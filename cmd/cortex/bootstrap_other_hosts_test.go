package main

import (
	"net/http"
	"strings"
	"testing"
)

// otherMachine is the opt-in host list for a test: one remote server, and a
// count of how often the list was read.
func otherMachine(root string, reads *int) func() []localServerSpec {
	return func() []localServerSpec {
		*reads++
		return []localServerSpec{{Kind: kindAuto, Root: root, Host: "gibson", Origin: "tailscale", Remote: true}}
	}
}

// TestOtherHostsOnlyWhenAsked runs first-run setup every way it can go and
// checks when the user's other machines are read or contacted: only after the
// picker's row or a yes, never otherwise.
func TestOtherHostsOnlyWhenAsked(t *testing.T) {
	withRealSmoke(t)
	for _, tc := range []struct {
		name        string
		interactive bool
		local       bool // a server runs on this machine
		key         bool // an OpenRouter key is set up
		picks       []string
		in          string // answers to the plain question
		wantReads   int
		wantModel   string
		wantOut     string
	}{
		{name: "picker, local pick", interactive: true, local: true, picks: []string{"here-coder"}, wantModel: "here-coder"},
		{name: "picker, esc", interactive: true, local: true, picks: []string{}},
		{name: "picker, asked: finds it", interactive: true, local: true, picks: []string{"look on my other hosts", "there-coder"},
			wantReads: 1, wantModel: "there-coder", wantOut: "looking on 1 other host"},
		{name: "picker, nothing here, asked", interactive: true, picks: []string{"look on my other hosts", "there-coder"},
			wantReads: 1, wantModel: "there-coder", wantOut: "your prompts and code will be sent to it"},
		{name: "picker, nothing here, a key settles it", interactive: true, key: true, picks: []string{}, wantModel: curatedTopPick().ID},
		{name: "plain, local server", interactive: true, local: true, in: "y\n", wantModel: "here-coder"},
		{name: "plain, nothing here, enter means no", interactive: true, in: "\n", wantOut: "Look for model servers on your other hosts?"},
		{name: "plain, nothing here, yes twice", interactive: true, in: "y\ny\n", wantReads: 1, wantModel: "there-coder"},
		{name: "plain, yes to looking, no to using", interactive: true, in: "y\n\n", wantReads: 1},
		{name: "headless", in: "y\ny\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := isolateBootstrap(t)
			contacted := false
			there := chatServer(t, "there-coder", http.StatusOK, nil)
			var reads int
			run := bootstrapRun{
				Interactive: tc.interactive, In: strings.NewReader(tc.in), ConfigPath: cfgPath, DefaultRoot: closedURL(t),
				Tier: mediumTier(), Client: &http.Client{Transport: watchHost{root: there, hit: &contacted}},
			}
			if tc.local {
				run.Specs = []localServerSpec{{Kind: kindAuto, Name: "Ollama", Root: chatServer(t, "here-coder", http.StatusOK, nil)}}
			}
			if tc.key {
				run.Key = fixedKeyProbe{"openrouter-env"}
			}
			if tc.interactive {
				run.OtherSpecs = otherMachine(there, &reads)
			}
			sp := &scriptedPicker{needles: tc.picks}
			if tc.picks != nil {
				run.Picker = sp.open
			}
			var out strings.Builder
			run.Out, run.Err = &out, &out
			rb, _ := run.run()
			if reads != tc.wantReads || contacted != (tc.wantReads > 0) {
				t.Errorf("other machines read %d times, contacted %v; want %d reads", reads, contacted, tc.wantReads)
			}
			if rb.Model != tc.wantModel {
				t.Errorf("model = %q, want %q\n%s", rb.Model, tc.wantModel, out.String())
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output = %q, want %q", out.String(), tc.wantOut)
			}
			for i, screen := range sp.screens {
				if offered := strings.Contains(strings.Join(screen, "\n"), "look on my other hosts"); offered != (i == 0) {
					t.Errorf("screen %d offers the look row = %v, want it only before looking", i, offered)
				}
			}
		})
	}
}

// TestLookFindsNothing: the picker comes back saying so when there is
// something else to choose, and setup moves on when there isn't.
func TestLookFindsNothing(t *testing.T) {
	for _, local := range []bool{true, false} {
		det := localDetection{}
		if local {
			det = pickerDetection()
		}
		sp := &scriptedPicker{needles: []string{"look on my other hosts"}}
		var out strings.Builder
		var reads int
		stage := localServerStage{Detection: det, Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(),
			Picker: sp.open, OtherSpecs: otherMachine(closedURL(t), &reads)}
		if _, ok := stage.Probe(); ok {
			t.Errorf("local=%v: nothing was picked, but a backend was seated", local)
		}
		if want := map[bool]int{true: 2, false: 1}[local]; len(sp.screens) != want {
			t.Errorf("local=%v: %d screens, want %d", local, len(sp.screens), want)
		}
		if !local && !strings.Contains(out.String(), "no model servers found on 1 other host") {
			t.Errorf("out = %q", out.String())
		}
	}
	det := pickerDetection()
	det.Note = "nothing found on 1 other host"
	if title := newServerPicker(det, mediumTier(), nil, false).Title(); !strings.Contains(title, det.Note) {
		t.Errorf("title = %q, want the note", title)
	}
}

// watchHost records whether a request went to root.
type watchHost struct {
	root string
	hit  *bool
}

func (w watchHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.String(), w.root) {
		*w.hit = true
	}
	return http.DefaultTransport.RoundTrip(r)
}
