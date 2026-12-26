package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const compressedSessionID = "019f91bc-123f-7692-8a78-21e54d6677e6"

const compressedSession = `{"timestamp":"2026-07-24T06:57:29Z","type":"session_meta","payload":{"id":"019f91bc-123f-7692-8a78-21e54d6677e6","cwd":"/work/sample"}}
{"timestamp":"2026-07-24T06:57:29Z","type":"event_msg","payload":{"type":"task_started"}}
{"timestamp":"2026-07-24T06:57:30Z","type":"event_msg","payload":{"type":"user_message","message":"Rename the Widget helper"}}
{"timestamp":"2026-07-24T06:57:31Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"git commit -m rename\"}"}}
{"timestamp":"2026-07-24T06:57:32Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok sample"}}
{"timestamp":"2026-07-24T06:57:32Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c2","input":"*** Begin Patch\n*** Update File: widget.go\n@@\n-old\n+new\n*** End Patch"}}
{"timestamp":"2026-07-24T06:57:33Z","type":"compacted","payload":{"message":"","replacement_history":[]}}
{"timestamp":"2026-07-24T06:57:34Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Renamed the widget helper."}]}}
`

// compressedPair writes one session twice, as Codex stores it before and after
// compression, in sibling roots so each can be discovered alone.
func compressedPair(t *testing.T) (plain, compressed string) {
	t.Helper()
	t.Setenv("AGENTSCRIPT_CACHE_DIR", t.TempDir())
	t.Setenv("AGENTSCRIPT_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	name := "rollout-2026-07-24T06-57-29-" + compressedSessionID + ".jsonl"
	plain = filepath.Join(t.TempDir(), "24", name)
	compressed = filepath.Join(t.TempDir(), "24", name+".zst")
	for path, data := range map[string][]byte{
		plain: []byte(compressedSession), compressed: encoder.EncodeAll([]byte(compressedSession), nil),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(compressed, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	return plain, compressed
}

func runOutput(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := Run(args, nil, &stdout, &stderr); err != nil {
		t.Fatalf("%q: %v\n%s", args, err, stderr.String())
	}
	return stdout.String()
}

var sizeField = regexp.MustCompile(`"size": \d+`)

func TestCommandsReadCompressedSessions(t *testing.T) {
	plain, compressed := compressedPair(t)
	out := filepath.Join(t.TempDir(), "out")
	commands := map[string][]string{
		"bare path":       {"PATH"},
		"file URL":        {"URL"},
		"bare session ID": {compressedSessionID, "--roots", "ROOT"},
		"handoff json":    {"handoff", "PATH", "--format", "json"},
		"continue ID":     {"continue", compressedSessionID, "--roots", "ROOT"},
		"open":            {"open", "PATH", "--turns", "--timestamps"},
		"open --path":     {"open", "--path", "PATH", "--format", "json"},
		"open --latest":   {"open", "--latest", "1", "--roots", "ROOT"},
		"open picker":     {"open", "--no-tui", "--roots", "ROOT"},
		"codex ID":        {"codex", compressedSessionID, "--roots", "ROOT"},
		"slice":           {"slice", "PATH", "0:2"},
		"commands":        {"commands", "PATH", "--with-output"},
		"files":           {"files", "PATH"},
		"changes":         {"changes", "PATH"},
		"activity":        {"activity", "PATH"},
		"compactions":     {"compactions", "PATH", "--format", "json"},
		"export":          {"export", "PATH", "--format", "html", "--out", out},
		"split":           {"split", "PATH", "--every", "2", "--out-dir", out + ".d"},
		"list":            {"list", "--roots", "ROOT"},
		"list --project":  {"list", "--project", "sample", "--roots", "ROOT"},
		"search":          {"search", "widget", "--roots", "ROOT"},
		"search json":     {"search", "widget", "--roots", "ROOT", "--format", "json"},
	}
	for name, template := range commands {
		t.Run(name, func(t *testing.T) {
			run := func(path string) string {
				_ = os.RemoveAll(out)
				_ = os.RemoveAll(out + ".d")
				args := make([]string, len(template))
				for i, arg := range template {
					switch arg {
					case "PATH":
						arg = path
					case "ROOT":
						arg = filepath.Dir(filepath.Dir(path))
					case "URL":
						arg = "file://" + path
						if runtime.GOOS == "windows" {
							arg = "file:///" + filepath.ToSlash(path)
						}
					}
					args[i] = arg
				}
				text := runOutput(t, args...)
				parts, _ := filepath.Glob(filepath.Join(out+".d", "*"))
				for _, file := range append(parts, out) {
					data, _ := os.ReadFile(file)
					text += string(data)
				}
				if !strings.Contains(strings.ToLower(text), "widget") && name != "compactions" && name != "commands" && name != "activity" {
					t.Fatalf("%q did not show the session:\n%s", args, text)
				}
				text = strings.ReplaceAll(text, filepath.ToSlash(path), "PATH")
				return sizeField.ReplaceAllString(strings.ReplaceAll(text, path, "PATH"), "SIZE")
			}
			if want, got := run(plain), run(compressed); got != want {
				t.Fatalf("compressed output differs\n--- plain\n%s\n--- compressed\n%s", want, got)
			}
		})
	}
	// Everything above also works with the path Codex keeps in its databases.
	stored := strings.TrimSuffix(compressed, ".zst")
	for _, args := range [][]string{{stored}, {"open", stored}, {"slice", stored, "0:1"}, {"changes", stored}, {"compactions", stored}, {"file://" + filepath.ToSlash(stored)}} {
		if runtime.GOOS == "windows" && strings.HasPrefix(args[0], "file://") {
			args[0] = "file:///" + filepath.ToSlash(stored)
		}
		if text := runOutput(t, args...); text == "" {
			t.Fatalf("%q printed nothing", args)
		}
	}
}

func TestPrintedCommandsOpenCompressedSessions(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell to split the printed commands")
	}
	_, compressed := compressedPair(t)
	root := filepath.Dir(filepath.Dir(compressed))
	printed := regexp.MustCompile("agentscript (?:open|handoff|slice|commands|changes|activity|compactions|files|search) [^`\n]*")
	seen := 0
	for _, args := range [][]string{
		{"handoff", compressed},
		{"search", "widget", "--roots", root},
		{"open", compressed, "--max-chars", "80"},
	} {
		for _, command := range printed.FindAllString(runOutput(t, args...), -1) {
			if !strings.Contains(command, compressed) || strings.Contains(command, "<") {
				continue
			}
			split, err := exec.Command(sh, "-c", "printf '%s\\n' "+strings.TrimPrefix(command, "agentscript ")).Output()
			if err != nil {
				t.Fatalf("split %q: %v", command, err)
			}
			seen++
			runOutput(t, strings.Split(strings.TrimSpace(string(split)), "\n")...)
		}
	}
	if seen < 4 {
		t.Fatalf("ran %d printed commands, want at least 4", seen)
	}
}
