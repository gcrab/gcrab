//go:build !noexec

package tools

import "testing"

// The converse of exec_off_test.go: the default build keeps exec, so the tag
// is opt-in and nobody loses the tool by accident.
func TestDefaultBuildOffersExec(t *testing.T) {
	if !ExecCompiledIn() {
		t.Fatal("ExecCompiledIn() is false in a default build")
	}
	r := testRegistry(t)
	var found bool
	for _, d := range r.Defs() {
		if d.Name == "exec" {
			found = true
		}
	}
	if !found {
		t.Error("the default build does not advertise exec")
	}
}
