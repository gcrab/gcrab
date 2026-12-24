package migrate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/eventlog"
)

// Every test here runs on FIXTURES written into t.TempDir(). Nothing reads a
// real OpenClaw install.

type rec struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	ParentID   string `json:"parentId,omitempty"`
	Timestamp  string `json:"timestamp"`
	CustomType string `json:"customType,omitempty"`
	Message    *msg   `json:"message,omitempty"`
}

type msg struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	ToolName   string `json:"toolName,omitempty"`
	ToolCallID string `json:"toolCallId,omitempty"`
	Model      string `json:"model,omitempty"`
}

func block(text string) []map[string]any {
	return []map[string]any{{"type": "text", "text": text}}
}

// writeSession lays out <root>/agents/main/sessions/<name>.jsonl
func writeSession(t *testing.T, root, name string, recs []rec) string {
	t.Helper()
	dir := filepath.Join(root, "agents", "main", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func userRec(id, parent, ts, text string) rec {
	return rec{Type: "message", ID: id, ParentID: parent, Timestamp: ts,
		Message: &msg{Role: "user", Content: block(text)}}
}

func asstRec(id, parent, ts, text string) rec {
	return rec{Type: "message", ID: id, ParentID: parent, Timestamp: ts,
		Message: &msg{Role: "assistant", Content: block(text), Model: "m"}}
}

func replayText(t *testing.T, dataDir, session string) string {
	t.Helper()
	evs, err := eventlog.Read(dataDir, session)
	if err != nil {
		t.Fatalf("read %s: %v", session, err)
	}
	return eventlog.FormatReplay(evs)
}

// A straight chain — the shape 1363 of 1373 real session files have — must
// come across in conversation order, not file order.
func TestLinearChainImportsInOrder(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	// Written deliberately out of order in the file.
	writeSession(t, src, "s1.jsonl", []rec{
		asstRec("b", "a", "2026-01-01T00:00:02Z", "second"),
		userRec("a", "", "2026-01-01T00:00:01Z", "first"),
		userRec("c", "b", "2026-01-01T00:00:03Z", "third"),
	})

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions != 1 || rep.Imported != 3 {
		t.Fatalf("sessions=%d imported=%d, want 1 and 3 (%+v)", rep.Sessions, rep.Imported, rep)
	}
	got := replayText(t, data, "s1")
	fi, se, th := strings.Index(got, "first"), strings.Index(got, "second"), strings.Index(got, "third")
	if fi < 0 || se < 0 || th < 0 {
		t.Fatalf("missing messages in replay:\n%s", got)
	}
	if !(fi < se && se < th) {
		t.Errorf("records not in parentId order (first=%d second=%d third=%d):\n%s", fi, se, th, got)
	}
}

// At a branch the longest subtree wins, and the discarded records are COUNTED.
func TestBranchKeepsTheLongestPathAndReportsTheDrop(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s2.jsonl", []rec{
		userRec("a", "", "2026-01-01T00:00:01Z", "root"),
		// short branch: one record, earliest timestamp (so "first wins" would take it)
		asstRec("short", "a", "2026-01-01T00:00:02Z", "SHORTBRANCH"),
		// long branch: three records
		asstRec("l1", "a", "2026-01-01T00:00:03Z", "LONG1"),
		userRec("l2", "l1", "2026-01-01T00:00:04Z", "LONG2"),
		asstRec("l3", "l2", "2026-01-01T00:00:05Z", "LONG3"),
	})

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Branches != 1 {
		t.Errorf("branches=%d, want 1", rep.Branches)
	}
	if rep.BranchDropped != 1 {
		t.Errorf("branch_dropped=%d, want 1 (the short branch)", rep.BranchDropped)
	}
	got := replayText(t, data, "s2")
	for _, want := range []string{"LONG1", "LONG2", "LONG3"} {
		if !strings.Contains(got, want) {
			t.Errorf("longest branch record %q missing:\n%s", want, got)
		}
	}
	if strings.Contains(got, "SHORTBRANCH") {
		t.Error("the discarded branch was imported as well; the path must be single")
	}
}

// Determinism: equal-length branches must resolve the same way every run, or
// two imports of the same install produce different transcripts.
func TestBranchChoiceIsDeterministic(t *testing.T) {
	var first string
	for i := 0; i < 5; i++ {
		src, data := t.TempDir(), t.TempDir()
		writeSession(t, src, "s3.jsonl", []rec{
			userRec("a", "", "2026-01-01T00:00:01Z", "root"),
			asstRec("x", "a", "2026-01-01T00:00:02Z", "BRANCH-X"),
			asstRec("y", "a", "2026-01-01T00:00:02Z", "BRANCH-Y"),
		})
		if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
			t.Fatal(err)
		}
		got := replayText(t, data, "s3")
		pick := "X"
		if strings.Contains(got, "BRANCH-Y") {
			pick = "Y"
		}
		if i == 0 {
			first = pick
		} else if pick != first {
			t.Fatalf("run %d chose branch %s, run 0 chose %s", i, pick, first)
		}
	}
}

// .reset. archives default to EXCLUDED, are reported, and are importable as
// their own sessions so they never merge into the live chain.
func TestResetArchivesAreExcludedByDefaultAndReported(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s4.jsonl", []rec{userRec("a", "", "2026-01-01T00:00:01Z", "live")})
	writeSession(t, src, "s4.jsonl.reset.2026-03-27T04-45-40.225Z",
		[]rec{userRec("a", "", "2026-01-01T00:00:01Z", "archived")})

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ResetArchives != 1 {
		t.Fatalf("reset archives found = %d, want 1", rep.ResetArchives)
	}
	if rep.ResetImported != 0 {
		t.Errorf("reset archives must not be imported by default, imported %d", rep.ResetImported)
	}
	if len(rep.Notes) == 0 || !strings.Contains(strings.Join(rep.Notes, " "), "NOT imported") {
		t.Errorf("exclusion must be reported, notes = %v", rep.Notes)
	}
	if strings.Contains(replayText(t, data, "s4"), "archived") {
		t.Error("archive content leaked into the live session")
	}
}

func TestResetArchivesImportAsSeparateSessions(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s5.jsonl", []rec{userRec("a", "", "2026-01-01T00:00:01Z", "live")})
	// Same record id as the live file: merging them would fabricate a
	// transcript that never happened.
	writeSession(t, src, "s5.jsonl.reset.2026-03-27T04-45-40.225Z",
		[]rec{userRec("a", "", "2026-01-01T00:00:01Z", "archived")})

	rep, err := ImportHistory(src, data, HistoryOptions{IncludeResetArchives: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ResetImported != 1 || rep.Sessions != 2 {
		t.Fatalf("reset_imported=%d sessions=%d, want 1 and 2", rep.ResetImported, rep.Sessions)
	}
	if live := replayText(t, data, "s5"); strings.Contains(live, "archived") {
		t.Error("archive merged into the live session's chain")
	}
	if arch := replayText(t, data, "s5-reset-2026-03-27T04-45-40.225Z"); !strings.Contains(arch, "archived") {
		t.Errorf("archive session missing its content:\n%s", arch)
	}
}

// Imported history must be MARKED. A backfilled hash chain attests only to the
// import, so presenting it as evidence about the original conversation would
// manufacture provenance gcrab does not have.
func TestImportedHistoryIsMarkedAsImported(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s6.jsonl", []rec{userRec("a", "", "2026-01-01T00:00:01Z", "hello")})
	if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(data, "sessions", "s6.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, `"imported":true`) {
		t.Error("events are not marked imported")
	}
	if !strings.Contains(body, "openclaw") {
		t.Error("events do not record where they were imported from")
	}
	if !strings.Contains(body, "hash chain attests only to the import") {
		t.Error("the session does not open with the provenance note")
	}
}

// The chain the import writes must actually verify, or `gcrab verify` reports
// a break on every migrated session.
func TestImportedLogVerifies(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	var recs []rec
	prev := ""
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("r%02d", i)
		recs = append(recs, userRec(id, prev, fmt.Sprintf("2026-01-01T00:00:%02dZ", i), fmt.Sprintf("m%d", i)))
		prev = id
	}
	writeSession(t, src, "s7.jsonl", recs)
	if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
		t.Fatal(err)
	}
	st, err := eventlog.VerifyChain(data, "s7")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Intact() {
		t.Errorf("imported log does not verify: chain broken at %d", st.BrokenAt)
	}
}

// Record types gcrab has no equivalent for are counted, not dropped silently.
func TestUnmappableRecordsAreCounted(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s8.jsonl", []rec{
		userRec("a", "", "2026-01-01T00:00:01Z", "hi"),
		{Type: "custom", ID: "b", ParentID: "a", Timestamp: "2026-01-01T00:00:02Z", CustomType: "model-snapshot"},
		{Type: "model_change", ID: "c", ParentID: "b", Timestamp: "2026-01-01T00:00:03Z"},
	})
	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.SkippedRecords["custom:model-snapshot"] != 1 {
		t.Errorf("custom record not counted: %v", rep.SkippedRecords)
	}
	if rep.SkippedRecords["model_change"] != 1 {
		t.Errorf("model_change not counted: %v", rep.SkippedRecords)
	}
}

// toolResult records carry their tool name across.
func TestToolResultsMapWithTheirToolName(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s9.jsonl", []rec{
		userRec("a", "", "2026-01-01T00:00:01Z", "run it"),
		{Type: "message", ID: "b", ParentID: "a", Timestamp: "2026-01-01T00:00:02Z",
			Message: &msg{Role: "toolResult", Content: block("output"), ToolName: "exec", ToolCallID: "tc1"}},
	})
	if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(data, "sessions", "s9.jsonl"))
	if !strings.Contains(string(raw), `"tool":"exec"`) {
		t.Errorf("tool name not carried across:\n%s", raw)
	}
}

// A parentId pointing outside the file must not lose the record.

func TestOrphanRecordsAreKeptAndReported(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s10.jsonl", []rec{
		userRec("a", "missing-parent", "2026-01-01T00:00:01Z", "orphan"),
	})
	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Orphans != 1 {
		t.Errorf("orphans=%d, want 1", rep.Orphans)
	}
	if !strings.Contains(replayText(t, data, "s10"), "orphan") {
		t.Error("an orphan record must still be imported, not dropped")
	}
}

// A parentId cycle must not hang the importer.
func TestCycleDoesNotHang(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	writeSession(t, src, "s11.jsonl", []rec{
		userRec("a", "b", "2026-01-01T00:00:01Z", "one"),
		userRec("b", "a", "2026-01-01T00:00:02Z", "two"),
	})
	if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Malformed lines are skipped without failing the whole session.
func TestUnparsableLinesAreSkipped(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	dir := filepath.Join(src, "agents", "main", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(userRec("a", "", "2026-01-01T00:00:01Z", "good"))
	body := "{not json\n" + string(line) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "s12.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.SkippedRecords["unparsable"] != 1 {
		t.Errorf("unparsable line not counted: %v", rep.SkippedRecords)
	}
	if !strings.Contains(replayText(t, data, "s12"), "good") {
		t.Error("the valid record was lost along with the bad line")
	}
}
