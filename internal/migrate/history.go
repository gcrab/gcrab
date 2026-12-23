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

	// DryRun reads and counts everything but writes nothing, so the report is
	// a preview of what a real run would do.
	DryRun bool
}

const defaultMaxHistoryFiles = 5000

// maxSessionBytes bounds one session file. A session is refused, and reported,
// when it is larger: a JSONL file cut at an arbitrary byte would import as a
// conversation that simply stops, with nothing to say the rest was lost.
const maxSessionBytes = 64 << 20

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
	// AlreadyPresent counts sessions skipped because a log with that name
	// already exists in the data directory (an earlier import, usually).
	AlreadyPresent int
	Failed         int            // session files that could not be imported
	Symlinks       int            // symlinked entries not followed
	OtherJSONL     int            // .jsonl files outside a sessions/ directory, ignored
	Redactions     map[string]int // credential-shaped strings removed, by kind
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
	rep := HistoryReport{SkippedRecords: map[string]int{}, Redactions: map[string]int{}}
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
		isLive := strings.HasSuffix(base, ".jsonl")
		isReset := !isLive && strings.Contains(base, ".jsonl.reset.")
		if !isLive && !isReset {
			return nil
		}
		// Never follow a symlink: a link named like a session would have its
		// target read into the event log.
		if d.Type()&os.ModeSymlink != 0 {
			rep.Symlinks++
			return nil
		}
		// A session is a .jsonl inside a sessions/ directory. Installs keep
		// other JSON Lines files too (cron runs, usage ledgers, exports), and
		// treating each as a conversation would invent sessions from them.
		if !strings.EqualFold(filepath.Base(filepath.Dir(path)), "sessions") {
			rep.OtherJSONL++
			return nil
		}
		if isLive {
			live = append(live, path)
		} else {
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

	if rep.Symlinks > 0 {
		rep.note(fmt.Sprintf("%d symlinked session file(s) were NOT followed", rep.Symlinks))
	}
	if rep.OtherJSONL > 0 {
		rep.note(fmt.Sprintf("%d .jsonl file(s) outside a sessions/ directory were ignored (not conversations)", rep.OtherJSONL))
	}

	// Two agents can each hold a session file with the same name. They are
	// different conversations, so the second takes its agent's name as a
	// prefix instead of being appended to the first one's log.
	taken := map[string]string{}
	for _, path := range todo {
		session := sessionNameFor(path)
		if first, clash := taken[session]; clash {
			renamed := agentNameFor(path) + "-" + session
			if _, again := taken[renamed]; again || agentNameFor(path) == "" {
				rep.Failed++
				rep.note(fmt.Sprintf("%s — not imported: its session name %q is already used by %s", relTo(srcDir, path), session, first))
				continue
			}
			rep.note(fmt.Sprintf("%s — imported as session %q, because %q is used by %s", relTo(srcDir, path), renamed, session, first))
			session = renamed
		}
		taken[session] = relTo(srcDir, path)

		if err := importOneSession(path, session, dataDir, opts.DryRun, &rep); err != nil {
			rep.Failed++
			rep.note(fmt.Sprintf("%s — not imported: %v", relTo(srcDir, path), err))
		}
	}
	if rep.AlreadyPresent > 0 {
		rep.note(fmt.Sprintf("%d session(s) already exist in the data directory and were left untouched (an import never appends to an existing log)", rep.AlreadyPresent))
	}
	return rep, nil
}

// relTo names a file relative to the directory being imported.
func relTo(root, path string) string {
	if r, err := filepath.Rel(root, path); err == nil && !strings.HasPrefix(r, "..") {
		return filepath.ToSlash(r)
	}
	return filepath.Base(path)
}

// agentNameFor returns the <agent> in .../agents/<agent>/sessions/<file>, or
// "" when the file is not laid out that way.
func agentNameFor(path string) string {
	sessions := filepath.Dir(path)
	agent := filepath.Dir(sessions)
	if agent == sessions || agent == "." || agent == string(filepath.Separator) {
		return ""
	}
	return filepath.Base(agent)
}

// sessionExists reports whether the data directory already holds a log for
// this session name.
func sessionExists(dataDir, session string) bool {
	evs, _, err := eventlog.ReadTolerant(dataDir, session)
	return err == nil && len(evs) > 0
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

func importOneSession(path, session, dataDir string, dryRun bool, rep *HistoryReport) error {
	// Importing is not idempotent by nature: the log is append-only, so a
	// second run would append every record again and the session would read as
	// the same conversation twice. A session whose log already exists is
	// skipped whole. It is checked before the source is read, so a re-run over
	// thousands of imported sessions is cheap.
	if sessionExists(dataDir, session) {
		rep.AlreadyPresent++
		return nil
	}

	b, truncated, err := readCapped(path, maxSessionBytes)
	if err != nil {
		return err
	}
	if truncated {
		return fmt.Errorf("larger than %d MB; refusing to import a cut-off conversation", maxSessionBytes>>20)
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

	// appendEvent writes one event, or only counts it on a dry run.
	appendEvent := func(kind eventlog.Kind, text string, meta map[string]any) error { return nil }
	if !dryRun {
		log, err := eventlog.Open(dataDir, session)
		if err != nil {
			return err
		}
		defer log.Close()
		appendEvent = log.Append
	}

	if err := appendEvent(eventlog.UserMessage, fmt.Sprintf(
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
		// A transcript is where pasted tokens actually live. The log is not
		// sent to the model wholesale, but it is replayed into context and it
		// is a second copy of the credential on disk.
		text, found := redactCredentials(text)
		for k, n := range found {
			rep.Redactions[k] += n
		}
		if err := appendEvent(kind, text, meta); err != nil {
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
