package worker

import "testing"

// #1067: wrap-exec exits 0 after recording the child's failure in its
// envelope; the parser must not synthesize success from the wrapper's code.
func TestReadWorkerResultWrapperEnvelopeExitCode(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		code   int
		wantOK bool
	}{
		{"child failed, wrapper exit 0", `{"ok":false,"exit_code":1}`, 0, false},
		{"child killed, wrapper exit 0", `{"ok":false,"exit_code":-1}`, 0, false},
		{"contradictory ok=false exit 0", `{"ok":false,"exit_code":0}`, 0, false},
		{"child succeeded", `{"ok":true,"exit_code":0}`, 0, true},
		{"no envelope keeps process code", ``, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wr := readWorkerResultWithMarkers([]byte(tc.raw), "", tc.code, nil)
			if wr.OK != tc.wantOK {
				t.Fatalf("OK=%v want %v (status=%q reason=%q)", wr.OK, tc.wantOK, wr.Status, wr.Reason)
			}
			if !tc.wantOK && wr.Status != "failed" {
				t.Fatalf("status=%q want failed", wr.Status)
			}
		})
	}
}

func TestWrapperEnvelopeExitCodeRejectsNonEnvelope(t *testing.T) {
	for _, raw := range []string{`{"ok":false,"exit_code":1,"status":"x"}`, `{"ok":"no","exit_code":1}`, `not json`} {
		if _, ok := wrapperEnvelopeExitCode([]byte(raw)); ok {
			t.Fatalf("treated %q as wrapper envelope", raw)
		}
	}
}
