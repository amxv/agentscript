package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	threadID  = "01a0ef7d-3c15-77d0-945d-0ffc588a6f74"
	rolloutID = "01a0ef7d-3d68-70a0-9a61-c7be5cacfa72"
	laterID   = "01a0ef7e-0000-70a0-9a61-c7be5cacfa72"
	otherID   = "01a0ef7f-0000-70a0-9a61-c7be5cacfa72"
)

func rollout(ids string) string { return "rollout-2026-09-30T04-55-57-" + ids + ".jsonl" }

func TestSessionsAreFoundByEitherID(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files []string
		id    string
		want  string
		other int
		err   string
	}{
		{"thread, continued", []string{threadID, threadID + "_" + rolloutID}, threadID, threadID + "_" + rolloutID, 1, ""},
		{"rollout", []string{threadID, threadID + "_" + rolloutID}, rolloutID, threadID + "_" + rolloutID, 0, ""},
		{"latest continuation", []string{threadID + "_" + laterID, threadID, threadID + "_" + rolloutID}, threadID, threadID + "_" + laterID, 2, ""},
		{"only a continuation", []string{threadID + "_" + rolloutID}, threadID, threadID + "_" + rolloutID, 0, ""},
		{"own ID first", []string{rolloutID, threadID + "_" + rolloutID}, rolloutID, rolloutID, 1, ""},
		{"two threads share a rollout", []string{threadID + "_" + rolloutID, otherID + "_" + rolloutID}, rolloutID, "", 0, "ambiguous"},
		{"two folders", []string{"a/" + threadID, "b/" + threadID}, threadID, "", 0, "ambiguous"},
		{"absent", []string{threadID + "_" + rolloutID}, laterID, "", 0, "was not found"},
	} {
		for _, compressed := range []bool{false, true} {
			root := isolateDiscovery(t)
			for _, file := range tt.files {
				dir, ids := filepath.Split(file)
				path, data := filepath.Join(root, dir, rollout(ids)), []byte(compressedFixture)
				if compressed {
					path, data = path+".zst", zstdBytes(t, compressedFixture)
				}
				writeFixture(t, path, data)
			}
			for command, resolve := range map[string]func(string, []string) (Resolution, error){"codex": ResolveCodexSessionID, "open": ResolveSessionReference} {
				got, err := resolve(strings.ToUpper(tt.id), []string{root})
				if tt.err != "" {
					if err == nil || !strings.Contains(err.Error(), tt.err) {
						t.Errorf("%s, %s: %+v, %v; want %q", tt.name, command, got, err, tt.err)
					}
					continue
				}
				if err != nil || transcriptName(got.Path)+".jsonl" != rollout(tt.want) || len(got.Others) != tt.other {
					t.Errorf("%s, %s: %+v, %v; want %s", tt.name, command, got, err, tt.want)
				}
			}
		}
	}
}

func TestArchivedSessionsAreDiscovered(t *testing.T) {
	setHome := func(t *testing.T, codexHome string) string {
		isolateDiscovery(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		if codexHome == "" {
			t.Setenv("CODEX_HOME", "")
			return filepath.Join(home, ".codex")
		}
		dir := filepath.Join(home, codexHome)
		t.Setenv("CODEX_HOME", dir)
		// Never mix one Codex folder's sessions with another's archive.
		writeFixture(t, filepath.Join(home, ".codex", "archived_sessions", rollout(otherID)), []byte(compressedFixture))
		return dir
	}
	for _, codexHome := range []string{"", "custom"} {
		t.Run("home="+codexHome, func(t *testing.T) {
			dir := setHome(t, codexHome)
			active := filepath.Join(dir, "sessions", "2026", "09", "30", rollout(threadID))
			archived := filepath.Join(dir, "archived_sessions", rollout(rolloutID)) + ".zst"
			writeFixture(t, active+".zst", zstdBytes(t, compressedFixture))
			writeFixture(t, archived, zstdBytes(t, compressedFixture))
			// A copy of the active session, in the other storage form.
			writeFixture(t, filepath.Join(dir, "archived_sessions", rollout(threadID)), []byte(compressedFixture))

			for _, roots := range [][]string{nil, {dir}} {
				sessions, err := DiscoverCached(0, ProviderCodex, roots, true)
				if err != nil {
					t.Fatal(err)
				}
				found := map[string]bool{}
				for _, session := range sessions {
					found[session.Path] = true
				}
				if len(sessions) != 2 || !found[active+".zst"] || !found[archived] {
					t.Fatalf("roots %q: found %+v", roots, found)
				}
				for id, want := range map[string]string{threadID: active + ".zst", rolloutID: archived} {
					if got, err := ResolveCodexSessionID(id, roots); err != nil || got.Path != want {
						t.Fatalf("roots %q: resolved %+v, %v; want %s", roots, got, err, want)
					}
				}
				if _, stats := search(t, sessions, SearchOptions{Queries: []string{"widget"}}); stats.MatchedFiles != 2 {
					t.Fatalf("search: %+v", stats)
				}
			}
		})
	}
	t.Run("archive only", func(t *testing.T) {
		dir := setHome(t, "custom")
		archived := filepath.Join(dir, "archived_sessions", rollout(threadID))
		writeFixture(t, archived, []byte(compressedFixture))
		if sessions, err := DiscoverCached(0, "", nil, true); err != nil || len(sessions) != 1 || sessions[0].Path != archived {
			t.Fatalf("found %+v, %v", sessions, err)
		}
	})
	t.Run("no archive", func(t *testing.T) {
		dir := setHome(t, "")
		active := filepath.Join(dir, "sessions", rollout(threadID))
		writeFixture(t, active, []byte(compressedFixture))
		if _, err := os.Stat(filepath.Join(dir, "archived_sessions")); err == nil {
			t.Fatal("archive exists")
		}
		if sessions, err := DiscoverCached(0, "", nil, true); err != nil || len(sessions) != 1 {
			t.Fatalf("found %+v, %v", sessions, err)
		}
	})
}
