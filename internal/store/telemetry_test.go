package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
	"github.com/SnapdragonPartners/maestro-llms/llms/testllm"
	"github.com/SnapdragonPartners/maestro-llms/llms/toolloop"

	"github.com/SnapdragonPartners/buggrit/internal/telemetry"
)

// docQueries returns docs/telemetry.md's SQL blocks, with psql's :'run',
// :'session' and :'call' variables replaced by repl.
func docQueries(t *testing.T, repl *strings.Replacer) []string {
	t.Helper()
	data, err := os.ReadFile("../../docs/telemetry.md")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, block := range strings.Split(string(data), "```sql\n")[1:] {
		q, _, _ := strings.Cut(block, "```")
		out = append(out, repl.Replace(q))
	}
	if len(out) < 2 {
		t.Fatalf("found %d SQL blocks in docs/telemetry.md", len(out))
	}
	return out
}

// A run's telemetry round trips through Postgres: the run row, its events
// in order, a retried batch without duplicates, a NUL in a tool result,
// and every request rebuilt by the documented query.
func TestTelemetryRoundTrip(t *testing.T) {
	dsn := newDatabase(t)
	migrateAll(t, dsn)
	ctx := context.Background()
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sink := &retryingSink{Sink: st.Telemetry(), failAfterFirst: true}
	run := &telemetry.Run{
		ID: "6f1c2a4e-8b3d-4c5e-9f60-718293a4b5c6", StartedAt: time.Now(), Repo: "acme/widgets", PR: 7,
		HeadSHA: "abc", Label: "packing-a", Meta: map[string]any{
			"buggrit": "dev",
			"models":  map[string]any{"find": map[string]string{"model": "glm-5.3", "reasoning_effort": "medium"}},
			"mph": map[string]any{
				"commit": "0123456789abcdef0123456789abcdef01234567", "modified": false,
				"stages": map[string]any{"find": map[string]string{"prompt_hash": "sha256:aa", "tools_hash": "sha256:bb"}},
			},
		},
	}
	w := telemetry.NewWriter(sink, run, telemetry.WriterOptions{FlushEvery: time.Millisecond, RetryAfter: time.Millisecond, MaxBatch: 3})
	rec := telemetry.NewRecorder(w.Emit)
	rec.Emit(telemetry.KindPass, map[string]string{"mode": "full"})
	// The first call carries 100 input tokens and the rest 300, so the
	// turn metrics' mean differs from the first, smallest or largest call's.
	var called int
	fake := &testllm.FakeChatClient{Func: func(context.Context, llms.ChatRequest) (llms.ChatResponse, error) {
		called++
		resp := testllm.TextResponse("ok")
		resp.Usage = llms.Usage{InputTokens: 300, OutputTokens: 10}
		if called == 1 {
			resp.Usage.InputTokens = 100
		}
		return resp, nil
	}}
	s := rec.Session("find")
	s.Emit(telemetry.KindOpening, map[string]any{"diff": []map[string]any{{"path": "a.go", "bytes": 10}}, "deferred": []string{"d.go", "g.go"}})
	// Through maestro-llms' middleware, so each call's attempt is recorded.
	client := s.Chat(middleware.RecommendedChat(fake, middleware.RecommendedConfig{Observer: attempts{rec}}))
	var msgs []llms.Message
	for i := range 4 {
		text := "b.go" + strings.Repeat("x", i) + "\x00"
		if i == 0 {
			// The opening names b.go and d.go, and sub/e.go but not e.go;
			// the deferred list it recorded also holds g.go, cut from its
			// text.
			text = "b.go, then sub/e.go and d.go.\n" + text
		}
		msgs = append(msgs, llms.UserText(text))
		if i == 3 {
			msgs = append(msgs[:2], llms.UserText("nudge")) // cut back, then append
		}
		if _, cerr := client.Complete(ctx, llms.ChatRequest{Messages: msgs}); cerr != nil {
			t.Fatal(cerr)
		}
		// The same get_diff after each of the first two calls: shown in the
		// opening, then repeated too.
		if i < 2 {
			s.Tool(toolloop.ToolCallEvent{Call: llms.ToolCall{ID: "t", Name: "get_diff", Parameters: json.RawMessage(`{"path": "a.go"}`)}})
		}
		// Reads for the turn metrics, each result ending with the pass
		// clock's footer as recorded: a truncated read of a.go on turn 1
		// (lines 10-2009, 2,000 lines), a get_diff listing (no path; it
		// isn't a read) and a failed read of b.go, which doesn't count; then
		// b.go, spelled " ./b.go" (50 lines, one of which quotes a
		// truncation note), a.go again (lines 2010-2100, 91 lines), a failed
		// read of c.go, a read of empty.go that returns no lines, and the
		// deferred d.go, read only through get_diff,
		// on turn 2, as are e.go and g.go, which the opening doesn't name.
		switch i {
		case 0:
			s.Tool(readFile("a.go", "a.go (lines 10-2100 of 3000)\n    10| x\n[truncated at line 2009; call read_file with start_line=2010 to continue]\n", false))
			s.Tool(toolloop.ToolCallEvent{
				Call:   llms.ToolCall{ID: "l", Name: "get_diff", Parameters: json.RawMessage(`{"path": ""}`)},
				Result: toolloop.ToolResult{Content: "a.go (modified)" + clockFooter},
			})
			s.Tool(readFile("b.go", "b.go has 50 lines; start_line 60 is past the end", true))
		case 1:
			s.Tool(readFile(" ./b.go", "b.go (lines 1-50 of 50)\n     1| [truncated at line 2009; call read_file with start_line=2010 to continue]\n", false))
			s.Tool(readFile("a.go", "a.go (lines 2010-2100 of 3000)\n  2010| x\n", false))
			s.Tool(readFile("c.go", "read c.go: no such file or directory", true))
			s.Tool(readFile("empty.go", "empty.go is empty", false))
			s.Tool(toolloop.ToolCallEvent{
				Call:   llms.ToolCall{ID: "d", Name: "get_diff", Parameters: json.RawMessage(`{"path": "d.go"}`)},
				Result: toolloop.ToolResult{Content: "=== d.go\n@@ -1 +1 @@" + clockFooter},
			})
			for _, path := range []string{"e.go", "g.go"} {
				s.Tool(toolloop.ToolCallEvent{
					Call:   llms.ToolCall{ID: path, Name: "get_diff", Parameters: json.RawMessage(`{"path": "` + path + `"}`)},
					Result: toolloop.ToolResult{Content: "=== " + path + "\n@@ -1 +1 @@" + clockFooter},
				})
			}
		}
	}
	// A clean pass, and a verifier whose opening showed no diff: the
	// documented queries take empty lists.
	rec.Session("verify").Emit(telemetry.KindOpening, map[string]any{"diff": []any{}})
	rec.Emit(telemetry.KindResult, map[string]any{"elapsed_ms": 1200, "done": true, "kept": []any{}})
	rep := w.Close(ctx, map[string]any{"exit_code": 0, "status": "complete"})
	if rep.Err != nil || rep.Written != rep.Emitted {
		t.Fatalf("report = %+v", rep)
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var (
		emitted, written int
		complete, dryRun bool
		label            string
		events           int
	)
	if err := db.QueryRow(`SELECT events_emitted, events_written, complete, dry_run, label,
	    (SELECT count(*) FROM buggrit.event WHERE run_id = run.id) FROM buggrit.run WHERE id = $1`, run.ID).
		Scan(&emitted, &written, &complete, &dryRun, &label, &events); err != nil {
		t.Fatal(err)
	}
	if !complete || emitted != rep.Emitted || written != emitted || events != emitted || dryRun || label != "packing-a" {
		t.Errorf("run row: emitted %d written %d complete %v dry %v label %q, %d event rows", emitted, written, complete, dryRun, label, events)
	}
	var nulls int
	if err := db.QueryRow(`SELECT count(*) FROM buggrit.event WHERE run_id = $1 AND session IS NULL AND call IS NULL`, run.ID).Scan(&nulls); err != nil || nulls != 2 {
		t.Errorf("events outside a session: %d, %v", nulls, err)
	}

	// The documented rebuild query, the first block, rebuilds every request.
	rebuildSQL := docQueries(t, strings.NewReplacer(":'run'", "$1", ":'session'", "$2", ":'call'", "$3"))[0]
	for n, req := range fake.Calls() {
		rows, err := db.Query(rebuildSQL, run.ID, "find", n+1)
		if err != nil {
			t.Fatal(err)
		}
		var got []any
		for rows.Next() {
			var pos int
			var raw []byte
			if err := rows.Scan(&pos, &raw); err != nil {
				t.Fatal(err)
			}
			if pos != len(got) {
				t.Fatalf("call %d: position %d after %d messages", n+1, pos, len(got))
			}
			var m any
			_ = json.Unmarshal(raw, &m)
			got = append(got, m)
		}
		_ = rows.Close()
		var want []any
		for _, m := range req.Messages {
			data, _ := json.Marshal(m)
			var v any
			_ = json.Unmarshal([]byte(strings.ReplaceAll(string(data), `\u0000`, `�`)), &v)
			want = append(want, v)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("call %d rebuilt as %v, want %v", n+1, got, want)
		}
	}
	checkTurnMetrics(t, db, run.ID)
	checkDocQueries(t, db, run.ID, false)
}

// clockFooter ends every tool result a timed pass records (review's
// passClock.timed).
const clockFooter = "\n\n[time: 3 min of 30 min used; submit by 22 min]"

// copyRun copies a run and its events under a new ID, without the tool
// events that match drop (a SQL condition on the event's payload). The
// copy's event counts are its own rows, so a complete copy still wrote
// everything it emitted.
func copyRun(t *testing.T, db *sql.DB, from, to, drop string) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO buggrit.run (id, started_at, ended_at, repo, pr, head_sha, dry_run, label, meta, outcome, events_emitted, events_written, complete)
		 SELECT $2, started_at, ended_at, repo, pr, head_sha, dry_run, label, meta, outcome, events_emitted, events_written, complete
		 FROM buggrit.run WHERE id = $1`,
		`INSERT INTO buggrit.event (run_id, seq, at, kind, session, call, payload)
		 SELECT $2, seq, at, kind, session, call, payload FROM buggrit.event
		 WHERE run_id = $1 AND NOT (kind = 'tool' AND ` + drop + `)`,
	} {
		if _, err := db.Exec(q, from, to); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE buggrit.run SET events_emitted = n, events_written = n
		FROM (SELECT count(*) AS n FROM buggrit.event WHERE run_id = $1) c WHERE id = $1`, to); err != nil {
		t.Fatal(err)
	}
}

func readFile(path, result string, isErr bool) toolloop.ToolCallEvent {
	return toolloop.ToolCallEvent{
		Call:   llms.ToolCall{ID: "r", Name: "read_file", Parameters: json.RawMessage(`{"path": "` + path + `"}`)},
		Result: toolloop.ToolResult{Content: result + clockFooter, IsError: isErr},
	}
}

// The documented turn metrics compute what they say on the round trip's
// run: a.go is changed, d.go changed and deferred, and b.go named in the
// opening; a.go is read on turn 1, b.go on turn 2 after a failed read on
// turn 1, and d.go on turn 2 through get_diff alone (front load ⅓). e.go
// and g.go, also read on turn 2, aren't named: the opening's text has
// sub/e.go, not e.go, and g.go is in the recorded deferred list but cut
// from the text (counting either would give ⅕ or ¼); three
// reads that returned lines, of two files (1.5 reads per file), 2,000, 50
// and 91 lines long; four calls of 100, 300, 300 and 300 input tokens, so
// ctx_per_turn is 250, not the first, smallest, largest or summed call.
//
// A copy without b.go's successful read makes the group two runs that
// differ: the copy's front load is ½ (b.go's only read failed), so the
// sample sd is 0.12 (a population sd would be 0.08); it reads a.go twice,
// 2.0 reads per file, so reads_per_file is 1.75 (it would be 1.00 counted
// per read rather than per distinct file); and its reads are 2,000 and 91
// lines, so lines_per_read is 880, the mean of each run's mean (713.67 and
// 1045.5), not 846, the mean over the group's five reads.
//
// A third copy, with no read or get_diff at all, has nothing to measure
// for front_load, reads_per_file and lines_per_read: runs counts it, and
// those metrics leave it out rather than count it as 0. A fourth keeps
// only the reads that returned no lines (empty.go, and the failed reads),
// so it has reads but none to measure: reads_per_file divides by no file
// rather than failing, and the run is left out of it the same way.
func checkTurnMetrics(t *testing.T, db *sql.DB, runID string) {
	t.Helper()
	copyRun(t, db, runID, "0d9e8f7a-6b5c-4d3e-8f21-0a1b2c3d4e5f", `payload->'parameters'->>'path' = ' ./b.go'`)
	copyRun(t, db, runID, "1e2f3a4b-5c6d-4e7f-8a9b-0c1d2e3f4a5b", `payload->>'name' IN ('read_file', 'get_diff')`)
	copyRun(t, db, runID, "2f3a4b5c-6d7e-4f8a-9b0c-1d2e3f4a5b6c", `(payload->>'name' = 'get_diff' OR payload->>'result' LIKE '%(lines %')`)
	var query string
	for _, q := range docQueries(t, strings.NewReplacer()) {
		if strings.Contains(q, "front_load") {
			query = q
		}
	}
	if query == "" {
		t.Fatal("no turn-metrics query in docs/telemetry.md")
	}
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, _ := rows.Columns()
	var got []map[string]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := map[string]string{}
		for i, c := range cols {
			row[c] = vals[i].String
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// The labels come from the fixture run's identity, which the copies
	// share, so a dropped or mis-derived label shows here.
	want := map[string]string{
		"repo": "acme/widgets", "find_model": "glm-5.3", "effort": "medium", "prompt": "sha256:aa",
		"tools": "sha256:bb", "commit": "0123456", "label": "packing-a",
		"runs": "4", "front_load": "0.42", "front_load_sd": "0.12", "reads_per_file": "1.75",
		"lines_per_read": "880", "turns": "4.0", "ctx_per_turn": "250",
	}
	if len(got) != 1 {
		t.Fatalf("turn metrics: %d rows, want 1: %v", len(got), got)
	}
	for k, v := range want {
		if got[0][k] != v {
			t.Errorf("turn metrics: %s = %q, want %q", k, got[0][k], v)
		}
	}
	if g := got[0]["group"]; len(g) != 8 {
		t.Errorf("turn metrics: group = %q, want 8 hex digits", g)
	}
}

// Every documented query runs against the schema, and each of its columns
// has a value in some row: a JSON key the payloads don't have would be
// null throughout.
//
// The queries over benchmark scores need scores, so they're checked by the
// benchmark store's test (scores true) instead of the telemetry test's.
func checkDocQueries(t *testing.T, db *sql.DB, runID string, scores bool) {
	t.Helper()
	checked := 0
	defer func() {
		if checked == 0 {
			t.Errorf("no docs/telemetry.md queries checked (scores %v)", scores)
		}
	}()
	for i, q := range docQueries(t, strings.NewReplacer(":'run'", "'"+runID+"'", ":'session'", "'find'", ":'call'", "'2'")) {
		if strings.Contains(q, "buggrit.score") != scores {
			continue
		}
		checked++
		rows, err := db.Query(q)
		if err != nil {
			t.Errorf("docs/telemetry.md query %d: %v\n%s", i+1, err, q)
			continue
		}
		cols, _ := rows.Columns()
		seen := make([]bool, len(cols))
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for j := range vals {
				ptrs[j] = &vals[j]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for j, v := range vals {
				seen[j] = seen[j] || v != nil
			}
		}
		if err := rows.Err(); err != nil {
			t.Errorf("docs/telemetry.md query %d: %v", i+1, err)
		}
		_ = rows.Close()
		for j, ok := range seen {
			if !ok {
				t.Errorf("docs/telemetry.md query %d: column %s is null in every row", i+1, cols[j])
			}
		}
	}
}

type attempts struct{ rec *telemetry.Recorder }

func (a attempts) ObserveContext(ctx context.Context, e middleware.Event) { //nolint:gocritic // fixed by the interface
	a.rec.Attempt(ctx, e)
}
func (attempts) Observe(middleware.Event) {} //nolint:gocritic // fixed by the interface

// retryingSink fails the second batch after writing it, so the Writer's
// retry sends it again.
type retryingSink struct {
	telemetry.Sink
	batches        int
	mu             sync.Mutex
	failAfterFirst bool
}

func (r *retryingSink) WriteEvents(ctx context.Context, runID string, events []*telemetry.Event) error {
	if err := r.Sink.WriteEvents(ctx, runID, events); err != nil {
		return err //nolint:wrapcheck // the test's own sink
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batches++
	if r.failAfterFirst && r.batches == 2 {
		return context.DeadlineExceeded
	}
	return nil
}
