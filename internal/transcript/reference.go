package transcript

import (
	"cmp"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// NormalizeTranscriptPath makes copied shell paths and file:// URLs usable by
// every command without requiring the caller to pre-normalize them.
func NormalizeTranscriptPath(value string) string {
	windows := runtime.GOOS == "windows"
	value = transcriptPath(strings.TrimSpace(value), windows)
	if windows && strings.HasPrefix(value, "~\\") {
		value = "~/" + value[2:]
	}
	value = expandHome(value)
	if value == "" || windows && strings.HasPrefix(value, `\\?\`) {
		return value
	}
	return filepath.Clean(value)
}

// transcriptPath decodes a file reference before host-specific cleaning.
func transcriptPath(value string, windows bool) string {
	if strings.HasPrefix(strings.ToLower(value), "file://") {
		if parsed, err := url.Parse(value); err == nil {
			path := parsed.Path
			switch {
			case windows && isWindowsDrive(parsed.Host):
				path = parsed.Host + path
			case parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost"):
				path = "//" + parsed.Host + path
			}
			if windows && strings.HasPrefix(path, "/") && isWindowsDrive(path[1:]) {
				path = path[1:]
			}
			value = path
		}
	}
	if windows {
		return strings.ReplaceAll(value, "/", `\`)
	}
	return value
}

func isWindowsDrive(path string) bool {
	return len(path) >= 2 && path[1] == ':' && ('A' <= path[0] && path[0] <= 'Z' || 'a' <= path[0] && path[0] <= 'z')
}

func IsSessionID(value string) bool {
	return codexSessionIDPattern.MatchString(strings.TrimSpace(value))
}

func LooksLikeTranscriptReference(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	return strings.HasSuffix(lower, plainExt) || strings.HasSuffix(lower, compressedExt) || (strings.HasSuffix(lower, ".json") && readAgyExport(NormalizeTranscriptPath(trimmed)) != nil) || strings.HasPrefix(lower, "file://") || IsSessionID(trimmed)
}

// Resolution is the transcript that a reference names. Others lists further
// files that hold the same ID, which the caller should mention.
type Resolution struct {
	Path   string
	Others []string
}

// ResolveSessionReference accepts a transcript path, a file:// URL, or a full
// provider session UUID. A path resolves to the file that exists, plain or
// compressed. Session IDs are resolved from the cached default/custom
// transcript catalog.
func ResolveSessionReference(value string, roots []string) (Resolution, error) {
	path := storedTranscript(NormalizeTranscriptPath(value))
	if isFile(path) {
		return Resolution{Path: path}, nil
	}
	token := transcriptName(path)
	if !IsSessionID(token) {
		return Resolution{}, fmt.Errorf("transcript %q was not found", value)
	}
	return resolveID(token, roots, "session", func(Session) bool { return true })
}

// nameIDs returns the session IDs that end a transcript's file name. Codex
// writes rollout-<time>-<thread>.jsonl, and when it continues the thread in a
// new file, rollout-<time>-<thread>_<rollout>.jsonl.
func nameIDs(path string) []string {
	const length = 36
	name := strings.ToLower(transcriptName(path))
	var ids []string
	for len(name) >= length && IsSessionID(name[len(name)-length:]) {
		ids = append([]string{name[len(name)-length:]}, ids...)
		name = name[:len(name)-length]
		if !strings.HasSuffix(name, "_") {
			break
		}
		name = name[:len(name)-1]
	}
	if name != "" && !strings.HasSuffix(name, "-") {
		return nil
	}
	return ids
}

// resolveID finds the session that id belongs to. A session's own ID comes
// before an ID that only names one of its files. A thread that Codex continued
// in new files resolves to the latest, as in Codex itself: rollout IDs start
// with their creation time. Anything else that matches twice is ambiguous.
func resolveID(id string, roots []string, label string, keep func(Session) bool) (Resolution, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	type match struct{ path, rollout string }
	for _, refresh := range []bool{false, true} {
		// A just-created session may not yet be in the short-lived catalog.
		sessions, err := DiscoverCached(0, ProviderUnknown, roots, refresh)
		if err != nil {
			return Resolution{}, err
		}
		var own, named []match
		for _, session := range sessions {
			if !keep(session) {
				continue
			}
			ids := nameIDs(session.Path)
			switch {
			case len(ids) > 0 && ids[0] == id:
				own = append(own, match{session.Path, strings.Join(ids[1:], "_")})
			case strings.EqualFold(session.ID, id):
				own = append(own, match{path: session.Path})
			case slices.Contains(ids, id):
				named = append(named, match{path: session.Path})
			}
		}
		best := own
		if len(own) == 0 {
			best = named
		}
		if len(best) == 0 {
			continue
		}
		slices.SortFunc(best, func(a, b match) int {
			return cmp.Or(cmp.Compare(b.rollout, a.rollout), cmp.Compare(a.path, b.path))
		})
		if len(best) > 1 && best[0].rollout == best[1].rollout {
			var paths []string
			for _, match := range best {
				if match.rollout == best[0].rollout {
					paths = append(paths, match.path)
				}
			}
			return Resolution{}, fmt.Errorf("%s %s is ambiguous; found %d matching transcripts: %s", label, id, len(paths), strings.Join(paths, ", "))
		}
		found := Resolution{Path: best[0].path}
		others := best[1:]
		if len(own) > 0 {
			others = append(others, named...)
		}
		for _, match := range others {
			found.Others = append(found.Others, match.path)
		}
		return found, nil
	}
	return Resolution{}, fmt.Errorf("%s %s was not found in the configured roots", label, id)
}
