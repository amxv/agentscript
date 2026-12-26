package transcript

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const compressedFixture = `{"timestamp":"2026-07-24T06:57:29Z","type":"session_meta","payload":{"id":"019f91bc-123f-7692-8a78-21e54d6677e6","cwd":"/work/sample"}}
{"timestamp":"2026-07-24T06:57:29Z","type":"event_msg","payload":{"type":"task_started"}}
{"timestamp":"2026-07-24T06:57:30Z","type":"event_msg","payload":{"type":"user_message","message":"Rename the Widget helper"}}
{"timestamp":"2026-07-24T06:57:31Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"go test ./...\"}"}}
{"timestamp":"2026-07-24T06:57:32Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok sample"}}
{"timestamp":"2026-07-24T06:57:33Z","type":"compacted","payload":{"message":"","replacement_history":[]}}
{"timestamp":"2026-07-24T06:57:34Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Renamed the widget helper."}]}}
`

func zstdBytes(t testing.TB, data string) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func writeFixture(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func isolateDiscovery(t *testing.T) string {
	t.Helper()
	t.Setenv("AGENTSCRIPT_CACHE_DIR", t.TempDir())
	return t.TempDir()
}

func rolloutName(n int) string {
	return fmt.Sprintf("rollout-2026-07-24T06-57-29-019f91bc-123f-7692-8a78-%012d.jsonl", n)
}

func TestCompressedTranscriptMatchesPlain(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "plain", "session.jsonl")
	compressed := filepath.Join(root, "compressed", "session.jsonl.zst")
	writeFixture(t, plain, []byte(compressedFixture))
	writeFixture(t, compressed, zstdBytes(t, compressedFixture))

	want, err := ParseFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseFile(compressed)
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Blocks) < 4 || !reflect.DeepEqual(got.Blocks, want.Blocks) || got.Provider != want.Provider {
		t.Fatalf("compressed blocks = %+v, want %+v", got.Blocks, want.Blocks)
	}
	if got.Path != compressed {
		t.Fatalf("path = %q, want %q", got.Path, compressed)
	}
	wantReport, err := InspectCompactionsFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	gotReport, err := InspectCompactionsFile(compressed)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotReport.Compactions) != 1 || !reflect.DeepEqual(gotReport.Compactions, wantReport.Compactions) {
		t.Fatalf("compactions = %+v, want %+v", gotReport.Compactions, wantReport.Compactions)
	}
	entries, err := os.ReadDir(filepath.Dir(compressed))
	if err != nil || len(entries) != 1 {
		t.Fatalf("directory holds %d entries after reading, want 1 (%v)", len(entries), err)
	}
}

func TestTranscriptPathFollowsCodexCompression(t *testing.T) {
	root := isolateDiscovery(t)
	plain := filepath.Join(root, "session.jsonl")
	compressed := plain + ".zst"
	other := strings.Replace(compressedFixture, "Widget", "Gadget", 1)

	resolve := func(path, want string) {
		t.Helper()
		got, err := ResolveSessionReference(path, []string{root})
		if err != nil || got != want {
			t.Fatalf("resolve %s = %q, %v; want %q", filepath.Base(path), got, err, want)
		}
		tr, err := ParseFile(path)
		if err != nil || tr.Path != want {
			t.Fatalf("parse %s = %q, %v; want %q", filepath.Base(path), tr.Path, err, want)
		}
		report, err := InspectCompactionsFile(path)
		if err != nil || report.Path != want {
			t.Fatalf("compactions %s = %q, %v; want %q", filepath.Base(path), report.Path, err, want)
		}
	}

	writeFixture(t, compressed, zstdBytes(t, compressedFixture))
	resolve(plain, compressed)
	resolve(compressed, compressed)

	writeFixture(t, plain, []byte(other))
	resolve(plain, plain)
	resolve(compressed, compressed)

	if err := os.Remove(compressed); err != nil {
		t.Fatal(err)
	}
	resolve(compressed, plain)

	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFile(plain); err == nil || !strings.Contains(err.Error(), "session.jsonl:") {
		t.Fatalf("missing transcript error = %v, want it to name the requested path", err)
	}
}

func TestDiscoverCompressedSessions(t *testing.T) {
	root := isolateDiscovery(t)
	both := filepath.Join(root, "2026", "07", "24", rolloutName(1))
	only := filepath.Join(root, "2026", "07", "24", rolloutName(2)) + ".zst"
	writeFixture(t, both, []byte(compressedFixture))
	writeFixture(t, both+".zst", zstdBytes(t, compressedFixture))
	writeFixture(t, only, zstdBytes(t, compressedFixture))
	stamp := time.Date(2026, 7, 24, 7, 0, 0, 0, time.UTC)
	if err := os.Chtimes(only, stamp, stamp); err != nil {
		t.Fatal(err)
	}

	for _, source := range []SessionSource{{Path: root, Provider: ProviderCodex}, {Path: root, Provider: ProviderUnknown}} {
		sessions, err := DiscoverSources(0, ProviderCodex, []SessionSource{source})
		if err != nil {
			t.Fatal(err)
		}
		if len(sessions) != 2 || sessions[0].Path != both || sessions[1].Path != only {
			t.Fatalf("%s source found %+v, want the plain file and the lone compressed file", source.Provider, sessions)
		}
		if !sessions[1].ModTime.Equal(stamp) || sessions[1].Title != "24 / "+strings.TrimSuffix(filepath.Base(only), ".jsonl.zst") {
			t.Fatalf("compressed session = %+v", sessions[1])
		}
		hydrated := HydrateSession(sessions[1])
		if hydrated.ID != testCodexSessionID || hydrated.CWD != "/work/sample" || hydrated.FirstPrompt != "Rename the Widget helper" {
			t.Fatalf("hydrated = %+v", hydrated)
		}
	}

	for _, resolve := range []func(string, []string) (string, error){ResolveCodexSessionID, ResolveSessionReference} {
		for n, want := range map[int]string{1: both, 2: only} {
			id := fmt.Sprintf("019f91bc-123f-7692-8a78-%012d", n)
			if got, err := resolve(id, []string{root}); err != nil || got != want {
				t.Fatalf("resolve %s = %q, %v; want %q", id, got, err, want)
			}
		}
	}

	claude, err := DiscoverSources(0, ProviderUnknown, []SessionSource{{Path: root, Provider: ProviderClaude}})
	if err != nil || len(claude) != 1 || claude[0].Path != both {
		t.Fatalf("Claude source found %+v, %v; want only the plain file", claude, err)
	}
}

func TestStaleCatalogFollowsCodexCompression(t *testing.T) {
	root := isolateDiscovery(t)
	plain := filepath.Join(root, rolloutName(1))
	writeFixture(t, plain, []byte(compressedFixture))
	sessions, err := DiscoverCached(0, ProviderCodex, []string{root}, false)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
	writeFixture(t, plain+".zst", zstdBytes(t, compressedFixture))
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	hydrated := HydrateSessions(sessions, 1)[0]
	if hydrated.Path != plain+".zst" || hydrated.CWD != "/work/sample" {
		t.Fatalf("hydrated = %+v", hydrated)
	}
	matches, _, err := SearchHistory(sessions, SearchOptions{Queries: []string{"widget"}})
	if err != nil || len(matches) == 0 || matches[0].Session.Path != plain+".zst" {
		t.Fatalf("matches = %+v, %v", matches, err)
	}
}

func TestSearchCompressedSessions(t *testing.T) {
	for _, rg := range []bool{true, false} {
		t.Run(fmt.Sprintf("rg=%t", rg), func(t *testing.T) {
			root := isolateDiscovery(t)
			if !rg {
				t.Setenv("PATH", t.TempDir())
			}
			// Enough sessions to take the directory-wide ripgrep path.
			for n := 0; n < 170; n++ {
				path := filepath.Join(root, fmt.Sprint(n%3), rolloutName(n))
				if n%2 == 0 {
					writeFixture(t, path, []byte(compressedFixture))
				} else {
					writeFixture(t, path+".zst", zstdBytes(t, compressedFixture))
				}
			}
			both := filepath.Join(root, "0", rolloutName(0))
			writeFixture(t, both+".zst", zstdBytes(t, compressedFixture))

			for _, opts := range []SearchOptions{
				{Queries: []string{"rename the WIDGET"}},
				{Queries: []string{"Widget", "helper"}, CaseSensitive: true},
				{Queries: []string{"rename.*widget"}, Regex: true},
				{Queries: []string{"nowhere", "go test"}, Mode: SearchAny},
			} {
				sessions, err := DiscoverCached(0, ProviderCodex, []string{root}, false)
				if err != nil {
					t.Fatal(err)
				}
				for _, cache := range []string{"cold", "warm"} {
					matches, stats, err := SearchHistory(sessions, opts)
					if err != nil || stats.MatchedFiles != 170 || stats.ParseErrors != 0 {
						t.Fatalf("%v %s: stats = %+v, %v", opts.Queries, cache, stats, err)
					}
					if cache == "warm" && stats.CacheHits != 170 {
						t.Fatalf("%v warm: stats = %+v", opts.Queries, stats)
					}
					if len(matches) == 0 || matches[0].Session.CWD != "/work/sample" {
						t.Fatalf("%v %s: first match = %+v", opts.Queries, cache, matches[0].Session)
					}
				}
				if err := ClearIndex(); err != nil {
					t.Fatal(err)
				}
			}
			_, stats, err := SearchHistory(mustDiscover(t, root), SearchOptions{Queries: []string{"nowhere"}})
			if err != nil || stats.Candidates != 0 {
				t.Fatalf("absent term: stats = %+v, %v", stats, err)
			}
		})
	}
}

func mustDiscover(t *testing.T, root string) []Session {
	t.Helper()
	sessions, err := DiscoverCached(0, ProviderUnknown, []string{root}, true)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func TestDamagedCompressedTranscript(t *testing.T) {
	root := isolateDiscovery(t)
	var long strings.Builder
	long.WriteString(compressedFixture)
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&long, "{\"type\":\"event_msg\",\"payload\":{\"type\":\"agent_message\",\"message\":\"step %d %x\"}}\n", i, i*i*7919)
	}
	whole := zstdBytes(t, long.String())
	corrupt := bytes.Clone(whole)
	for i := len(corrupt) / 2; i < len(corrupt)/2+64; i++ {
		corrupt[i] ^= 0x5a
	}
	good := filepath.Join(root, rolloutName(9)) + ".zst"
	writeFixture(t, good, zstdBytes(t, compressedFixture))
	damaged := map[string][]byte{
		"truncated":  whole[:len(whole)/2],
		"last byte":  whole[:len(whole)-1],
		"corrupt":    corrupt,
		"not zstd":   []byte(compressedFixture),
		"short head": whole[:3],
		"empty":      nil,
	}
	n := 0
	for name, data := range damaged {
		path := filepath.Join(root, rolloutName(n)) + ".zst"
		n++
		writeFixture(t, path, data)
		_, parseErr := ParseFile(path)
		_, compactErr := InspectCompactionsFile(path)
		for _, err := range []error{parseErr, compactErr} {
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "damaged or incomplete") {
				t.Fatalf("%s: error = %v, want one naming the damaged file", name, err)
			}
		}
	}

	sessions := mustDiscover(t, root)
	if len(sessions) != len(damaged)+1 {
		t.Fatalf("discovered %d sessions, want %d", len(sessions), len(damaged)+1)
	}
	HydrateSessions(sessions, 0)
	matches, stats, err := SearchHistory(sessions, SearchOptions{Queries: []string{"compiled nowhere", "Rename the Widget"}, Mode: SearchAny})
	if err != nil || len(matches) == 0 || matches[0].Session.Path != good || stats.MatchedFiles != 1 || stats.ParseErrors != len(damaged) {
		t.Fatalf("search beside damaged files: %d matches, stats = %+v, %v", len(matches), stats, err)
	}
	if status, err := RebuildIndex(sessions, nil); err == nil || status.Cached != 1 {
		t.Fatalf("rebuild beside damaged files: status = %+v, %v", status, err)
	}
}

func TestTranscriptName(t *testing.T) {
	for path, want := range map[string]string{
		"/x/a.jsonl": "a", "/x/a.JSONL.ZST": "a", "/x/a.b.json": "a.b", "/x/.jsonl": "", "/x/a.zst": "a", "/x/.\u023a": "",
	} {
		if got := transcriptName(path); got != want {
			t.Errorf("transcriptName(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestCompressedSessionKeepsItsSearchIndexSlot(t *testing.T) {
	isolateDiscovery(t)
	if searchCachePath("/x/a.jsonl") != searchCachePath("/x/a.jsonl.zst") || searchCachePath("/x/a.jsonl") == searchCachePath("/x/b.jsonl") {
		t.Fatal("a session must keep one search index slot when Codex compresses or restores it")
	}
}

func TestLowerASCII(t *testing.T) {
	for shift := range 9 {
		data := make([]byte, shift, shift+256)
		for b := range 256 {
			data = append(data, byte(b))
		}
		data = data[shift:]
		lowerASCII(data)
		for b, got := range data {
			want := byte(b)
			if 'A' <= b && b <= 'Z' {
				want += 'a' - 'A'
			}
			if got != want {
				t.Fatalf("shift %d: %#x folded to %#x, want %#x", shift, b, got, want)
			}
		}
	}
}

func TestStreamContainsFindsTermsAcrossChunks(t *testing.T) {
	for pad := searchChunkSize - 12; pad <= searchChunkSize+2; pad++ {
		path := filepath.Join(t.TempDir(), "a.jsonl.zst")
		writeFixture(t, path, zstdBytes(t, strings.Repeat("x", pad)+"NeedleÉ"+strings.Repeat("y", 40)))
		for query, want := range map[string]bool{"needle": true, "needleé": true, "needles": false} {
			for _, sensitive := range []bool{false, true} {
				got, err := newSourceScanner(SearchOptions{Queries: []string{query}, Mode: SearchAll, CaseSensitive: sensitive}, nil).matches(path)
				if err != nil || got != (want && !sensitive) {
					t.Fatalf("pad %d %q sensitive=%t = %t, %v", pad, query, sensitive, got, err)
				}
			}
		}
	}
}

func TestRegexScanAgreesWithPlainMatching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.jsonl.zst")
	text := "alpha BETA gamma\n" + strings.Repeat("filler ", 60000) + "\nerror: code 42 Éclair\n"
	writeFixture(t, path, zstdBytes(t, text))
	for _, pattern := range []string{
		"beta.*gamma", "gamma.*beta", "alpha|missing", "missing|absent", "(foo|al)pha", "(foo|ba)pha",
		`code \d+`, `code \d{3}`, "(error)?: code", "(erroneous)+: code", "x*y*code", "éclair", "[a-c]lpha", "(?-i)Beta", "",
	} {
		for _, sensitive := range []bool{false, true} {
			opts := SearchOptions{Queries: []string{pattern}, Mode: SearchAll, Regex: true, CaseSensitive: sensitive}
			compiled, err := compileQueries(opts)
			if err != nil {
				t.Fatal(err)
			}
			want := false
			for _, line := range strings.Split(text, "\n") {
				want = want || compiled[0].MatchString(line)
			}
			if got, err := newSourceScanner(opts, compiled).matches(path); err != nil || got != want {
				t.Errorf("%q sensitive=%t = %t, %v; want %t", pattern, sensitive, got, err, want)
			}
		}
	}
}
