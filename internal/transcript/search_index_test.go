package transcript

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// firstHits joins the first hit of each session, for tests of a single match.
func firstHits(groups []SearchGroup) []Match {
	var hits []Match
	for _, group := range groups {
		hits = append(hits, group.Hits...)
	}
	return hits
}

func setIndexLimit(t *testing.T, limit int64) {
	t.Helper()
	previous := searchIndexLimit
	searchIndexLimit = limit
	t.Cleanup(func() { searchIndexLimit = previous })
}

// folderBytes measures a folder without the package's own accounting.
func folderBytes(t testing.TB, dir string) int64 {
	t.Helper()
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += (info.Size() + 4095) / 4096 * 4096
		}
		return nil
	})
	return total
}

// noise is text that does not compress away, so entries have a real size.
func noise(seed, words int) string {
	random := rand.New(rand.NewSource(int64(seed)))
	var b strings.Builder
	for range words {
		fmt.Fprintf(&b, "%x ", random.Uint32())
	}
	return b.String()
}

// writeSessions makes n Codex sessions, the first being the newest. Odd ones
// are compressed. Every one says "common"; each also has a word of its own.
func writeSessions(t testing.TB, root string, n, words int) {
	t.Helper()
	start := time.Date(2026, 7, 24, 7, 0, 0, 0, time.UTC)
	for i := range n {
		text, _ := json.Marshal(fmt.Sprintf("common own%dword %s", i, noise(i, words)))
		data := strings.Replace(compressedFixture, `"Rename the Widget helper"`, string(text), 1)
		path, content := filepath.Join(root, rolloutName(i)), []byte(data)
		if i%2 == 1 {
			path, content = path+".zst", zstdBytes(t, data)
		}
		writeFixture(t, path, content)
		stamp := start.Add(-time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
}

func search(t testing.TB, sessions []Session, opts SearchOptions) (string, SearchStats) {
	t.Helper()
	groups, stats, err := SearchHistory(sessions, opts)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(groups)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), stats
}

func TestSearchIndexStaysUnderItsLimit(t *testing.T) {
	root := isolateDiscovery(t)
	writeSessions(t, root, 60, 1500)
	sessions := mustDiscover(t, root)
	want, _ := search(t, sessions, SearchOptions{Queries: []string{"common"}})
	full := folderBytes(t, searchIndexDir())
	if err := ClearIndex(); err != nil {
		t.Fatal(err)
	}

	limit := full / 4
	setIndexLimit(t, limit)
	got, stats := search(t, sessions, SearchOptions{Queries: []string{"common"}})
	if got != want || stats.MatchedFiles != 60 {
		t.Fatalf("a capped index changed the results: %+v", stats)
	}
	if size := folderBytes(t, searchIndexDir()); size > limit || size < limit/2 {
		t.Fatalf("index holds %d bytes with a limit of %d", size, limit)
	}
	if stats.IndexBytesWritten > limit {
		t.Fatalf("wrote %d bytes to an index of %d", stats.IndexBytesWritten, limit)
	}

	// The most recent sessions stay, and a repeat writes nothing.
	warm, stats := search(t, sessions, SearchOptions{Queries: []string{"common"}})
	if warm != want || stats.CacheHits == 0 || stats.Parsed == 0 || stats.IndexBytesWritten != 0 {
		t.Fatalf("repeated search: %+v", stats)
	}
	for i, session := range sessions[:stats.CacheHits-1] {
		if _, ok := indexedSession(session); !ok {
			t.Fatalf("session %d of %d is not indexed", i, stats.CacheHits)
		}
	}

	// An older session cannot push out newer ones; a new session can.
	_, stats = search(t, sessions, SearchOptions{Queries: []string{"own59word"}})
	if stats.MatchedFiles != 1 || stats.IndexBytesWritten != 0 {
		t.Fatalf("search for an old session: %+v", stats)
	}
	now := time.Now()
	oldest := sessions[len(sessions)-1]
	if err := os.Chtimes(oldest.Path, now, now); err != nil {
		t.Fatal(err)
	}
	sessions = mustDiscover(t, root)
	if _, stats = search(t, sessions, SearchOptions{Queries: []string{"own59word"}}); stats.MatchedFiles != 1 || stats.IndexBytesWritten == 0 {
		t.Fatalf("search for a revived session: %+v", stats)
	}
	if _, ok := indexedSession(sessions[0]); !ok {
		t.Fatal("the newest session was not indexed")
	}
	status, err := RebuildIndex(sessions, nil)
	if err != nil || status.CacheBytes > limit || status.LimitBytes != limit || status.Cached == 0 || status.Cached == 60 {
		t.Fatalf("rebuild: %+v, %v", status, err)
	}
	if size := folderBytes(t, searchIndexDir()); size > limit {
		t.Fatalf("rebuild left %d bytes with a limit of %d", size, limit)
	}
}

func TestSessionLargerThanTheIndexIsSearchable(t *testing.T) {
	root := isolateDiscovery(t)
	writeSessions(t, root, 2, 8000)
	setIndexLimit(t, 20_000)
	sessions := mustDiscover(t, root)
	for range 2 {
		if _, stats := search(t, sessions, SearchOptions{Queries: []string{"own1word"}}); stats.MatchedFiles != 1 {
			t.Fatalf("stats = %+v", stats)
		}
	}
	if size := folderBytes(t, searchIndexDir()); size > 20_000 {
		t.Fatalf("index holds %d bytes", size)
	}
}

func TestOldIndexLayoutsAreRemoved(t *testing.T) {
	base := isolateCache(t)
	root := t.TempDir()
	writeSessions(t, root, 3, 10)
	sessions := mustDiscover(t, root)
	setIndexLimit(t, 100_000)
	outside := filepath.Join(filepath.Dir(base), "outside.txt")
	writeFixture(t, outside, []byte("keep"))

	commands := map[string]func(){
		"search without a match": func() { search(t, sessions, SearchOptions{Queries: []string{"nowhere"}}) },
		"search nothing":         func() { search(t, nil, SearchOptions{Queries: []string{"nowhere"}}) },
		"index status":           func() { GetIndexStatus(sessions) },
		"index rebuild": func() {
			if _, err := RebuildIndex(sessions, nil); err != nil {
				t.Fatal(err)
			}
		},
		"index clear": func() {
			if err := ClearIndex(); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, run := range commands {
		// 0.5.1 and 0.3.0 kept three files per session in search-v2. 0.3.0
		// kept its catalog in catalog-v1, and could remove a search-v1.
		for _, old := range []string{"search-v1", "search-v2", "catalog-v1"} {
			for i := range 40 {
				key := filepath.Join(base, old, cacheKey(fmt.Sprint(i)))
				writeFixture(t, key+".txt", []byte(noise(i, 1000)))
				writeFixture(t, key+".json.gz", []byte(noise(i, 200)))
				writeFixture(t, key+".meta.json", []byte("{}"))
			}
			writeFixture(t, filepath.Join(base, old, ".agentscript-search-1.tmp"), []byte("x"))
		}
		run()
		if size := folderBytes(t, base); size > 100_000 {
			t.Errorf("%s left %d bytes in the cache folder", name, size)
		}
		for _, old := range []string{"search-v1", "search-v2", "catalog-v1"} {
			if _, err := os.Stat(filepath.Join(base, old)); !os.IsNotExist(err) {
				t.Errorf("%s left %s", name, old)
			}
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		if _, err := os.Stat(session.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOversizedIndexIsTrimmedByASearchThatAddsNothing(t *testing.T) {
	root := isolateDiscovery(t)
	writeSessions(t, root, 30, 1500)
	sessions := mustDiscover(t, root)
	search(t, sessions, SearchOptions{Queries: []string{"common"}})
	writeFixture(t, filepath.Join(searchIndexDir(), ".agentscript-index-dead.tmp"), []byte(noise(1, 2000)))
	limit := folderBytes(t, searchIndexDir()) / 3
	setIndexLimit(t, limit)
	_, stats := search(t, sessions, SearchOptions{Queries: []string{"nowhere"}})
	if size := folderBytes(t, searchIndexDir()); size > limit || size == 0 || stats.IndexBytesWritten != 0 {
		t.Fatalf("index holds %d bytes with a limit of %d; stats = %+v", size, limit, stats)
	}
	if _, ok := indexedSession(sessions[0]); !ok {
		t.Fatal("trimming dropped the newest session")
	}
	if _, ok := indexedSession(sessions[29]); ok {
		t.Fatal("trimming kept the oldest session")
	}
}

func TestDeletedSessionsLeaveTheIndexFirst(t *testing.T) {
	root := isolateDiscovery(t)
	writeSessions(t, root, 20, 1500)
	sessions := mustDiscover(t, root)
	search(t, sessions, SearchOptions{Queries: []string{"common"}})
	setIndexLimit(t, folderBytes(t, searchIndexDir())+4096)
	if err := os.Remove(sessions[1].Path); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(root, rolloutName(500))
	text := strings.Replace(compressedFixture, "Rename the Widget helper", "common "+noise(500, 1500), 1)
	writeFixture(t, next, []byte(text))
	search(t, mustDiscover(t, root), SearchOptions{Queries: []string{"common"}})
	if _, err := os.Stat(searchIndexPath(sessions[1].Path)); !os.IsNotExist(err) {
		t.Fatal("the deleted session is still indexed")
	}
	if _, ok := indexedSession(sessions[19]); !ok {
		t.Fatal("a session that still exists was dropped instead")
	}
}

func TestConcurrentSearchesShareTheLimit(t *testing.T) {
	root := isolateDiscovery(t)
	writeSessions(t, root, 60, 1500)
	sessions := mustDiscover(t, root)
	want, _ := search(t, sessions, SearchOptions{Queries: []string{"common"}})
	limit := folderBytes(t, searchIndexDir()) / 3
	if err := ClearIndex(); err != nil {
		t.Fatal(err)
	}
	setIndexLimit(t, limit)
	previous := indexBatchBytes
	indexBatchBytes = 30_000
	t.Cleanup(func() { indexBatchBytes = previous })

	stop, peak := make(chan struct{}), make(chan int64)
	go func() {
		var highest int64
		for {
			select {
			case <-stop:
				peak <- highest
				return
			default:
				highest = max(highest, folderBytes(t, searchIndexDir()))
			}
		}
	}()
	var wg sync.WaitGroup
	for n := range 6 {
		wg.Go(func() {
			if n == 5 {
				if _, err := RebuildIndex(sessions, nil); err != nil {
					t.Error(err)
				}
				return
			}
			for range 3 {
				groups, _, err := SearchHistory(sessions, SearchOptions{Queries: []string{"common"}})
				data, _ := json.Marshal(groups)
				if err != nil || string(data) != want {
					t.Errorf("concurrent search differs: %v", err)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	if highest := <-peak; highest > limit {
		t.Fatalf("the index reached %d bytes with a limit of %d", highest, limit)
	}
	if size := folderBytes(t, searchIndexDir()); size > limit || size == 0 {
		t.Fatalf("index holds %d bytes with a limit of %d", size, limit)
	}
}

// trickyFixture holds text that JSON escapes, and blocks whose names and
// joins do not appear in the source as written.
const trickyFixture = `{"timestamp":"2026-07-24T06:57:29Z","type":"session_meta","payload":{"id":"019f91bc-123f-7692-8a78-21e54d6677e6","cwd":"/work/sample"}}
{"timestamp":"2026-07-24T06:57:29Z","type":"event_msg","payload":{"type":"task_started"}}
{"timestamp":"2026-07-24T06:57:30Z","type":"event_msg","payload":{"type":"user_message","message":"Say \"quoted words\" with C:\\temp\\file and a\ttab\nsecond line, caf\u00e9 na\u00efve & <b>bold</b> https://example.test/a?b=c"}}
{"timestamp":"2026-07-24T06:57:31Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"e1","command":["git","push","--force","origin main"],"cwd":"/work/my repo","aggregated_output":"before\u0000after nul","exit_code":0}}}
{"timestamp":"2026-07-24T06:57:31Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"e2","command":["go","vet","./..."],"cwd":"/work/repo","aggregated_output":"clean","exit_code":0}}}
{"timestamp":"2026-07-24T06:57:32Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"e3","server":"tracker","tool":"find_issue","arguments":{"limit":1.50,"big":12345678901234567890,"tiny":0.00000012,"nested":{"zeta":"last","alpha":["first","second"]}},"result":{"content":[{"type":"image"},{"type":"text","text":"issue body"}]}}}}
{"timestamp":"2026-07-24T06:57:33Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"grep -n \\\"needle in\\\" file.go\\nls\",\"workdir\":\"/srv/app\"}"}}
{"timestamp":"2026-07-24T06:57:34Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Chunk ID: 1\nWall time: 2\nOutput:\n12:needle in haystack"}}
{"timestamp":"2026-07-24T06:57:35Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c2","input":"*** Begin Patch\n*** Add File: docs/new.md\n+first added\n+second added\n*** End Patch"}}
{"timestamp":"2026-07-24T06:57:35Z","type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c3","arguments":"{\"command\":[\"bash\",\"-lc\",\"rg --files | head -3\"]}"}}
{"timestamp":"2026-07-24T06:57:35Z","type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c4","arguments":"{\"command\": [\"git\", \"commit\", \"-m\", \"fix the parser now\"]}"}}
{"timestamp":"2026-07-24T06:57:35Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"e4","changes":{"/work/a.ts":{"type":"update","unified_diff":"const run = () => later.then && <T>x"}},"status":"completed"}}}
{"timestamp":"2026-07-24T06:57:36Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Visible <system-reminder>hidden</system-reminder> tail end"}]}}
`

var insideEscape = regexp.MustCompile("\\\\u[0-9a-f]{0,3}$")

func TestScanNeverRulesOutARealMatch(t *testing.T) {
	root := isolateDiscovery(t)
	path := filepath.Join(root, rolloutName(1))
	writeFixture(t, path, []byte(trickyFixture))
	tr, err := ParseFile(path)
	if err != nil || len(tr.Blocks) < 15 {
		t.Fatalf("parsed %d blocks, %v", len(tr.Blocks), err)
	}
	for _, block := range tr.Blocks {
		text := searchText(block)
		for size := 1; size <= 40; size += 3 {
			for i := 0; i+size <= len(text); i++ {
				query := text[i : i+size]
				// Nobody searches from the middle of an escape sequence.
				if query != strings.ToValidUTF8(query, "") || insideEscape.MatchString(text[:i]) {
					continue
				}
				for _, sensitive := range []bool{false, true} {
					opts := SearchOptions{Queries: []string{query}, Mode: SearchAll, CaseSensitive: sensitive}
					if ok, err := newSourceFilter(opts, nil).matchesFile(path); err != nil || !ok {
						t.Fatalf("the source scan ruled out %q (block %d): %v", query, block.Index, err)
					}
				}
			}
		}
	}
	// It still has to rule out what is not there.
	other := filepath.Join(root, rolloutName(2))
	writeFixture(t, other, []byte(compressedFixture))
	for query, file := range map[string]string{"absent": path, "quoted sentence": path, "git pull": path, "widget the helper": other} {
		if ok, _ := newSourceFilter(SearchOptions{Queries: []string{query}, Mode: SearchAll}, nil).matchesFile(file); ok {
			t.Errorf("the source scan kept a file without %q", query)
		}
	}
}

func TestResultsDoNotDependOnTheIndexOrRipgrep(t *testing.T) {
	root := isolateDiscovery(t)
	writeFixture(t, filepath.Join(root, rolloutName(1)), []byte(trickyFixture))
	writeFixture(t, filepath.Join(root, rolloutName(2))+".zst", zstdBytes(t, trickyFixture))
	writeClaudeSearchFixture(t, filepath.Join(root, "claude.jsonl"), `zero\u0000byte then \"quoted words\"`)
	sessions := mustDiscover(t, root)
	sessions[0].Title = "discovered"
	for name, opts := range map[string]SearchOptions{
		"quotes":          {Queries: []string{`"quoted words"`}},
		"backslash":       {Queries: []string{`C:\temp\file`}},
		"newline":         {Queries: []string{"tab\nsecond line"}},
		"accent":          {Queries: []string{"CAFÉ naïve"}},
		"markup":          {Queries: []string{"& <b>bold"}},
		"after NUL":       {Queries: []string{"after nul"}},
		"NUL":             {Queries: []string{"\x00"}},
		"claude NUL":      {Queries: []string{"byte then"}},
		"tool name":       {Queries: []string{"bash"}},
		"mcp name":        {Queries: []string{"mcp__tracker__find"}},
		"joined command":  {Queries: []string{"cd /srv/app && grep"}},
		"argv":            {Queries: []string{"git push --force 'origin main'"}},
		"tool input":      {Queries: []string{"is_new: true"}},
		"image":           {Queries: []string{"[Image attachment]"}},
		"large number":    {Queries: []string{"12345678901234567"}},
		"hidden":          {Queries: []string{"hidden"}},
		"around hidden":   {Queries: []string{"visible", "tail end"}},
		"any":             {Queries: []string{"nowhere", "haystack"}, Mode: SearchAny},
		"near":            {Queries: []string{"quoted", "haystack"}, Near: 20},
		"case":            {Queries: []string{"Say"}, CaseSensitive: true},
		"case absent":     {Queries: []string{"SAY"}, CaseSensitive: true},
		"regex":           {Queries: []string{`"quoted\s+words"`}, Regex: true},
		"regex lines":     {Queries: []string{`tab\nsecond`}, Regex: true},
		"regex anchor":    {Queries: []string{`^command\nbash`}, Regex: true},
		"regex choice":    {Queries: []string{"git (push|pull)|nowhere"}, Regex: true},
		"regex no text":   {Queries: []string{`[0-9]{2}:[a-z]`}, Regex: true},
		"regex Go syntax": {Queries: []string{`\Qgo vet\E|\x{e9}`}, Regex: true},
		"kind":            {Queries: []string{"needle"}, Kinds: []Kind{KindCommand}},
		"one hit":         {Queries: []string{"e"}, MaxHits: 1},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ClearIndex(); err != nil {
				t.Fatal(err)
			}
			want, stats := search(t, sessions, opts)
			if name != "hidden" && name != "case absent" && stats.MatchedFiles == 0 {
				t.Fatal("no match")
			}
			if name == "one hit" && (stats.MatchedHits <= stats.MatchedFiles || strings.Count(want, `"summary"`) != stats.MatchedFiles) {
				t.Fatalf("hits were not limited: %+v", stats)
			}
			check := func(state string) SearchStats {
				t.Helper()
				got, stats := search(t, sessions, opts)
				if got != want {
					t.Errorf("%s:\n%s\nwant\n%s", state, got, want)
				}
				return stats
			}
			check("partly indexed")
			if _, err := RebuildIndex(sessions, nil); err != nil {
				t.Fatal(err)
			}
			if stats := check("indexed"); stats.IndexedSessions != 3 || stats.Parsed != 0 {
				t.Errorf("indexed search: %+v", stats)
			}
			setIndexLimit(t, 1)
			if stats := check("evicted"); stats.IndexedSessions != 0 {
				t.Errorf("evicted search: %+v", stats)
			}
			setIndexLimit(t, 500_000_000)
			if _, err := RebuildIndex(sessions, nil); err != nil {
				t.Fatal(err)
			}
			for _, session := range sessions {
				data, err := os.ReadFile(searchIndexPath(session.Path))
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, searchIndexPath(session.Path), data[:len(data)-9])
			}
			check("damaged entries")
			t.Setenv("PATH", t.TempDir())
			check("without rg")
		})
	}
}

func TestExpiredCatalogsAreRemoved(t *testing.T) {
	base := isolateCache(t)
	old := filepath.Join(base, "catalog-v2", cacheKey("x")+".json")
	writeFixture(t, old, []byte("{}"))
	stamp := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	mustDiscover(t, t.TempDir())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("an expired catalog was kept")
	}
}

func isolateCache(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "cache")
	t.Setenv("AGENTSCRIPT_CACHE_DIR", base)
	return base
}
