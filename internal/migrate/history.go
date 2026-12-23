package migrate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gcrab/gcrab/internal/eventlog"
)

// OpenClaw stores one conversation per file as JSON Lines under
//
//	<instance>/agents/<agent>/sessions/<uuid>.jsonl
//
// Each line is a record carrying an id and a parentId, so a conversation is a
// TREE, not a list. gcrab's event log is a linear, sequence-numbered,
// hash-chained file per session. Importing therefore means choosing a single
// path through the tree, and saying so out loud when a branch is dropped.
//
// Measured on a real install before this was written: of 1373 live session
// files, 10 contained any branch at all, 11 branch points in total, never more
// than two children on one parent, and no parentId pointed outside its own
// file. So linearisation is faithful for the overwhelming majority and the
// branch rule only has to be defensible, not clever.

// HistoryOptions controls what ImportHistory takes.
type HistoryOptions struct {
	// IncludeResetArchives imports `<uuid>.jsonl.reset.<timestamp>` files,
	// which OpenClaw writes when it truncates a session.
	//
	// Default false, deliberately. These are real conversations, so silently
	// folding them in would inflate history with transcripts the operator did
	// not ask for, and silently dropping them would lose history without
	// saying so. Defaulting to exclude and REPORTING the count makes it a
	// decision rather than an accident.
	IncludeResetArchives bool

	// MaxFiles bounds the walk. Zero means defaultMaxHistoryFiles.
	MaxFiles int
}

const defaultMaxHistoryFiles = 5000

// HistoryReport records what the history import did.
type HistoryReport struct {
	SessionFiles   int // live session files found
	ResetArchives  int // .reset. files found
	ResetImported  int // .reset. files actually imported
	Sessions       int // sessions written
	Records        int // source records read
	Imported       int // events written
	SkippedRecords map[string]int
	Branches       int // parents with more than one child
	BranchDropped  int // records discarded by the branch rule
	Orphans        int // parentId values with no matching id in the file
	Notes          []string
}

func (r *HistoryReport) note(s string) { r.Notes = append(r.Notes, s) }

// ocRecord is one line of an OpenClaw session file. Only the fields the
// importer uses are named; the rest of the line is ignored.
type ocRecord struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	ParentID   string          `json:"parentId"`
	Timestamp  string          `json:"timestamp"`
	CustomType string          `json:"customType"`
	Message    *ocMessage      `json:"message"`
	Raw        json.RawMessage `json:"-"`
}

type ocMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolName   string          `json:"toolName"`
	ToolCallID string          `json:"toolCallId"`
	Model      string          `json:"model"`
	Provider   string          `json:"provider"`
	StopReason string          `json:"stopReason"`
}

// ImportHistory converts OpenClaw session files under srcDir into gcrab event
// logs under dataDir/sessions.
//
// Imported events are marked: every record carries meta.imported=true and
// meta.imported_from, and each session opens with a note event. gcrab's log is
// hash-chained, and a backfilled chain attests only that THE IMPORT was not
// edited afterwards — it cannot attest to anything that happened in OpenClaw.
// Without the marking, the migration would quietly manufacture provenance it
// does not have, and `gcrab verify` on a migrated session would read as
// evidence about a period it knows nothing about.
func ImportHistory(srcDir, dataDir string, opts HistoryOptions) (HistoryReport, error) {
	rep := HistoryReport{SkippedRecords: map[string]int{}}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaxHistoryFiles
	}

	var live, resets []string
	err := filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		base := d.Name()
		switch {
		case strings.HasSuffix(base, ".jsonl"):
			live = append(live, path)
		case strings.Contains(base, ".jsonl.reset."):
			resets = append(resets, path)
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	sort.Strings(live)
	sort.Strings(resets)

	rep.SessionFiles = len(live)
	rep.ResetArchives = len(resets)

	todo := live
	if opts.IncludeResetArchives {
		todo = append(todo, resets...)
		rep.ResetImported = len(resets)
	} else if len(resets) > 0 {
		rep.note(fmt.Sprintf("%d .reset. archive(s) found and NOT imported — these are real truncated conversations; pass IncludeResetArchives to take them", len(resets)))
	}

	if len(todo) > maxFiles {
		rep.note(fmt.Sprintf("%d session files found; importing the first %d (raise MaxFiles to take more)", len(todo), maxFiles))
		todo = todo[:maxFiles]
	}

	for _, path := range todo {
		if err := importOneSession(path, dataDir, &rep); err != nil {
			rep.note(fmt.Sprintf("%s — not imported: %v", filepath.Base(path), err))
		}
	}
	return rep, nil
}

// sessionNameFor derives a gcrab session id from an OpenClaw file name. A
// .reset. archive keeps its timestamp so it cannot collide with the live
// session it was split from — their record ids overlap, so merging them into
// one chain would produce a transcript that never happened.
func sessionNameFor(path string) string {
	base := filepath.Base(path)
	if i := strings.Index(base, ".jsonl.reset."); i >= 0 {
		ts := strings.TrimSuffix(base[i+len(".jsonl.reset."):], ".jsonl")
		return base[:i] + "-reset-" + ts
	}
	return strings.TrimSuffix(base, ".jsonl")
}

func importOneSession(path, dataDir string, rep *HistoryReport) error {
	b, err := readCapped(path)
	if err != nil {
		return err
	}

	var recs []ocRecord
	byID := map[string]*ocRecord{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r ocRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			rep.SkippedRecords["unparsable"]++
			continue
		}
		rep.Records++
		recs = append(recs, r)
	}
	if len(recs) == 0 {
		return nil
	}
	for i := range recs {
		if recs[i].ID != "" {
			byID[recs[i].ID] = &recs[i]
		}
	}

	ordered, branches, dropped, orphans := linearize(recs, byID)
	rep.Branches += branches
	rep.BranchDropped += dropped
	rep.Orphans += orphans

	session := sessionNameFor(path)
	log, err := eventlog.Open(dataDir, session)
	if err != nil {
		return err
	}
	defer log.Close()

	if err := log.Append(eventlog.UserMessage, fmt.Sprintf(
		"[imported from OpenClaw: %s — %d records. This log was backfilled; its hash chain attests only to the import, not to the original conversation.]",
		filepath.Base(path), len(recs)), map[string]any{
		"imported": true, "imported_from": "openclaw", "source_file": filepath.Base(path),
		"source_records": len(recs), "branches": branches, "branch_dropped": dropped,
	}); err != nil {
		return err
	}
	rep.Sessions++

	for _, r := range ordered {
		kind, text, meta, ok := mapRecord(r)
		if !ok {
			key := r.Type
			if r.CustomType != "" {
				key = r.Type + ":" + r.CustomType
			}
			rep.SkippedRecords[key]++
			continue
		}
		meta["imported"] = true
		meta["imported_from"] = "openclaw"
		if r.ID != "" {
			meta["source_id"] = r.ID
		}
		if t, err := time.Parse(time.RFC3339, r.Timestamp); err == nil {
			meta["source_time"] = t.UTC().Format(time.RFC3339)
		}
		if err := log.Append(kind, text, meta); err != nil {
			return err
		}
		rep.Imported++
	}
	return nil
}

// linearize walks the parentId tree and returns a single ordered path.
//
// Where a parent has more than one child, the LONGEST subtree wins: the branch
// rule should keep the most conversation, and length is the only signal in the
// data that corresponds to that. Ties break on timestamp, then id, so the
// result is deterministic rather than map-iteration order. Discarded records
// are counted and reported — never dropped in silence.
func linearize(recs []ocRecord, byID map[string]*ocRecord) (ordered []*ocRecord, branches, dropped, orphans int) {
	children := map[string][]*ocRecord{}
	var roots []*ocRecord
	for i := range recs {
		r := &recs[i]
		if r.ParentID == "" {
			roots = append(roots, r)
			continue
		}
		if _, ok := byID[r.ParentID]; !ok {
			orphans++
			roots = append(roots, r) // a parent outside this file: treat as a root
			continue
		}
		children[r.ParentID] = append(children[r.ParentID], r)
	}
	for _, kids := range children {
		if len(kids) > 1 {
			branches++
		}
		sort.SliceStable(kids, func(i, j int) bool {
			if kids[i].Timestamp != kids[j].Timestamp {
				return kids[i].Timestamp < kids[j].Timestamp
			}
			return kids[i].ID < kids[j].ID
		})
	}
	sort.SliceStable(roots, func(i, j int) bool {
		if roots[i].Timestamp != roots[j].Timestamp {
			return roots[i].Timestamp < roots[j].Timestamp
		}
		return roots[i].ID < roots[j].ID
	})

	// depth memoises the longest path below a node, so the branch choice does
	// not re-walk the subtree for every candidate.
	depth := map[string]int{}
	var measure func(r *ocRecord) int
	measure = func(r *ocRecord) int {
		if d, ok := depth[r.ID]; ok {
			return d
		}
		depth[r.ID] = 1 // guards against a parentId cycle
		best := 0
		for _, c := range children[r.ID] {
			if d := measure(c); d > best {
				best = d
			}
		}
		depth[r.ID] = 1 + best
		return depth[r.ID]
	}

	total := 0
	for _, root := range roots {
		for node := root; node != nil; {
			ordered = append(ordered, node)
			total++
			kids := children[node.ID]
			if len(kids) == 0 {
				break
			}
			best := kids[0]
			bestDepth := measure(best)
			for _, c := range kids[1:] {
				if d := measure(c); d > bestDepth {
					best, bestDepth = c, d
				}
			}
			node = best
		}
	}
	dropped = len(recs) - total
	return ordered, branches, dropped, orphans
}

// mapRecord converts one OpenClaw record to a gcrab event. ok is false for
// record types gcrab has no equivalent for; the caller counts those by type so
// the report says what was left behind.
func mapRecord(r *ocRecord) (eventlog.Kind, string, map[string]any, bool) {
	if r.Type != "message" || r.Message == nil {
		return "", "", nil, false
	}
	meta := map[string]any{}
	if r.Message.Model != "" {
		meta["model"] = r.Message.Model
	}
	if r.Message.Provider != "" {
		meta["provider"] = r.Message.Provider
	}
	if r.Message.StopReason != "" {
		meta["stop_reason"] = r.Message.StopReason
	}
	text := contentText(r.Message.Content)

	switch r.Message.Role {
	case "user":
		return eventlog.UserMessage, text, meta, true
	case "assistant":
		return eventlog.AssistantMessage, text, meta, true
	case "toolResult":
		if r.Message.ToolName != "" {
			meta["tool"] = r.Message.ToolName
		}
		if r.Message.ToolCallID != "" {
			meta["tool_call_id"] = r.Message.ToolCallID
		}
		return eventlog.ToolResult, text, meta, true
	}
	return "", "", nil, false
}

// contentText flattens OpenClaw's content-block list into readable text.
// Non-text blocks are named by type rather than dropped, so a transcript does
// not silently lose the fact that a tool call happened.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return strings.TrimSpace(string(raw))
	}
	var parts []string
	for _, b := range blocks {
		typ, _ := b["type"].(string)
		if t, ok := b["text"].(string); ok && t != "" {
			parts = append(parts, t)
			continue
		}
		if typ == "" {
			typ = "block"
		}
		parts = append(parts, "["+typ+"]")
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
