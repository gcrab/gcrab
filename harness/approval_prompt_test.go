package harness

import (
	"strings"
	"testing"
)

// The whole point of maxApprovalDetail is that whatever describeCall returns
// fits in what the CLI and Telegram approvers accept. That has to hold for the
// awkward cases too: a prompt that is incomplete carries the "cannot be shown
// in full" notice, and an earlier version measured the prompt before adding it,
// so a call could render at 1,499 bytes and come back at about 1,640.
func TestApprovalPromptNeverExceedsItsLimit(t *testing.T) {
	long := strings.Repeat("x", 500) // over maxApprovalValue, so it is withheld
	filler := strings.Repeat("y", 380)

	cases := []struct {
		name   string
		input  map[string]any
		reason string
	}{
		{"one withheld value", map[string]any{"big": long}, "policy"},
		{"withheld value plus filler", map[string]any{
			"big": long, "a": filler, "b": filler, "c": filler,
		}, "policy"},
		{"everything oversized", map[string]any{
			"a": filler, "b": filler, "c": filler, "d": filler, "e": filler,
		}, "policy"},
		{"long reason alone", map[string]any{"path": "ok.txt"}, strings.Repeat("r", 2000)},
		{"oversized tool name", map[string]any{"a": filler, "b": filler, "c": filler, "d": filler}, "policy"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			name := "custom"
			if c.name == "oversized tool name" {
				name = strings.Repeat("n", 1600)
			}
			got, complete := describeCall(name, c.input, c.reason)
			if len(got) > maxApprovalDetail {
				t.Errorf("prompt is %d bytes, over the %d-byte limit:\n%s",
					len(got), maxApprovalDetail, got)
			}
			if complete {
				t.Errorf("a prompt that had to withhold something reported complete=true")
			}
			if !strings.Contains(got, "cannot be shown in full") {
				t.Errorf("an incomplete prompt did not say so: %s", got)
			}
		})
	}
}

// A prompt the operator can read is the whole product here. Rendering a nested
// value with json's HTML escaping on, and then quoting it with %q, escaped
// every `&`, `<` and `>` twice: a shell command like `a && b > c` reached the
// approver as `a \\u0026\\u0026 b \\u003e c`, which is not something anyone can
// check at a glance. %q alone handles the control and bidi characters that
// matter for the prompt's integrity.
func TestNestedValuesAreNotDoubleEscaped(t *testing.T) {
	got, complete := describeCall("custom",
		map[string]any{"v": []any{map[string]any{"cmd": "a && b > c"}}}, "")
	if !complete {
		t.Fatalf("a small nested value should render in full: %s", got)
	}
	if strings.Contains(got, `u0026`) || strings.Contains(got, `u003e`) {
		t.Errorf("nested value was HTML-escaped as well as quoted: %s", got)
	}
	if !strings.Contains(got, `a && b > c`) {
		t.Errorf("nested value is not readable in the prompt: %s", got)
	}
}

// Control and bidi characters must still be escaped, in nested values as well
// as strings: that is what stops a value from rewriting the prompt around it.
func TestNestedValuesStillEscapeControlCharacters(t *testing.T) {
	got, _ := describeCall("custom",
		map[string]any{"v": []any{"a\nb\u202ec"}}, "")
	if strings.ContainsAny(got, "\n\u202e") {
		t.Errorf("raw control characters reached the prompt: %q", got)
	}
}

// The gap this closes is narrow and easy to miss by eye: it only shows up when
// the rendered call lands between "fits without the notice" and "fits with it".
// So sweep the last argument's size through that window instead of guessing a
// number, and assert the invariant at every step.
func TestApprovalPromptLimitHoldsAcrossTheNoticeBoundary(t *testing.T) {
	long := strings.Repeat("x", 500) // withheld, so the prompt is incomplete
	filler := strings.Repeat("y", 380)

	caught := false
	for n := 0; n <= 400; n += 4 {
		in := map[string]any{
			"big": long, "a": filler, "b": filler, "c": filler,
			"z": strings.Repeat("z", n),
		}
		got, complete := describeCall("custom", in, "policy")
		if complete {
			t.Fatalf("n=%d: a withheld value did not mark the prompt incomplete", n)
		}
		if len(got) > maxApprovalDetail {
			t.Errorf("n=%d: prompt is %d bytes, over the %d-byte limit",
				n, len(got), maxApprovalDetail)
		}
		// Record that the sweep actually crossed the boundary, so this test
		// cannot quietly stop covering the case it was written for.
		if strings.Contains(got, "too large to display; sha256:") &&
			strings.Contains(got, "arguments,") {
			caught = true
		}
	}
	if !caught {
		t.Error("the sweep never reached the whole-prompt summary; it no longer covers the boundary")
	}
}
