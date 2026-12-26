package transcript

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var codexSessionIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func Discover(limit int, provider Provider, roots []string) ([]Session, error) {
	sources := SourcesFromRoots(roots, provider)
	return DiscoverSources(limit, provider, sources)
}

func DiscoverSources(limit int, provider Provider, sources []SessionSource) ([]Session, error) {
	if len(sources) == 0 {
		sources = DefaultSources()
	}
	var sessions []Session
	seen := map[string]bool{}
	metadata := map[string]map[string]agyMetadata{}
	for _, source := range sources {
		root := expandHome(source.Path)
		if absolute, err := filepath.Abs(root); err == nil {
			root = absolute
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			var skip error
			if d.IsDir() {
				if d.Name() == "chunks" && agySessionDir(filepath.Join(filepath.Dir(path), "transcript.jsonl")) != "" {
					return fs.SkipDir
				}
				if filepath.Base(filepath.Dir(path)) != "brain" || !IsSessionID(d.Name()) {
					return nil
				}
				path = preferredAgyLog(path)
				skip = fs.SkipDir
			}
			if path == "" || seen[path] {
				return skip
			}
			session, ok := discoverTranscript(path, source.Provider, metadata)
			if ok && (provider == "" || provider == ProviderUnknown || session.Provider == provider) {
				seen[path] = true
				sessions = append(sessions, session)
			}
			return skip
		})
	}
	sessions = dropArchivedCopies(sessions)
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].ModTime.After(sessions[j].ModTime) })
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}
	return sessions, nil
}

func discoverTranscript(path string, hint Provider, metadata map[string]map[string]agyMetadata) (Session, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return Session{}, false
	}
	s := Session{Path: path, Provider: hint, Title: titleFromPath(path)}
	ext := transcriptExt(path)
	switch ext {
	case plainExt, compressedExt:
		// Only Codex compresses sessions. When both forms exist it reads and
		// appends to the plain one, so the compressed one is a stale leftover.
		if ext == compressedExt && (hint == ProviderClaude || hint == ProviderAntigravity || isFile(plainPath(path))) {
			return Session{}, false
		}
		if dir := agySessionDir(path); dir != "" {
			if path != preferredAgyLog(dir) {
				return Session{}, false
			}
			s.ID = filepath.Base(dir)
			s.Provider = ProviderAntigravity
			brain := filepath.Dir(dir)
			if _, ok := metadata[brain]; !ok {
				metadata[brain] = agyMetadataForBrain(brain)
			}
			applyAgyMetadata(&s, metadata[brain][s.ID])
		} else if hint == ProviderUnknown || hint == "" || hint == ProviderAntigravity {
			s.Provider = providerFromPath(path)
			if s.Provider == ProviderUnknown {
				s.Provider = detectProviderFile(path)
			}
			if s.Provider == ProviderAntigravity {
				s = HydrateSession(s)
			}
		}
	case ".json":
		if hint == ProviderClaude || hint == ProviderCodex {
			return Session{}, false
		}
		obj := readAgyExport(path)
		if obj == nil {
			return Session{}, false
		}
		s.Provider = ProviderAntigravity
		hydrateAgyLine(&s, obj)
	default:
		return Session{}, false
	}
	s.Size, s.ModTime = info.Size(), info.ModTime()
	return s, true
}

func DefaultSources() []SessionSource {
	return []SessionSource{
		{Path: configSubdir("CLAUDE_CONFIG_DIR", "projects", "~/.claude/projects"), Provider: ProviderClaude},
		{Path: codexSubdir("sessions"), Provider: ProviderCodex},
		{Path: codexSubdir(codexArchive), Provider: ProviderCodex},
		{Path: antigravityRoot(), Provider: ProviderAntigravity},
	}
}

func SourcesFromRoots(roots []string, _ Provider) []SessionSource {
	if len(roots) == 0 {
		return DefaultSources()
	}
	out := make([]SessionSource, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		out = append(out, SessionSource{Path: root, Provider: ProviderUnknown})
	}
	return out
}

func DefaultRoots() []string {
	sources := DefaultSources()
	out := make([]string, 0, len(sources))
	for _, source := range sources {
		out = append(out, source.Path)
	}
	return out
}

func DefaultClaudeRoots() []string {
	return []string{DefaultSources()[0].Path}
}

func DefaultCodexRoots() []string {
	return []string{codexSubdir("sessions"), codexSubdir(codexArchive)}
}

func providerFromPath(path string) Provider {
	normalized := filepath.ToSlash(strings.ToLower(path))
	if strings.Contains(normalized, "/.claude/") || strings.Contains(normalized, "/claude/projects/") {
		return ProviderClaude
	}
	if strings.Contains(normalized, "/.codex/") || strings.Contains(normalized, "/codex/sessions/") || strings.Contains(normalized, "/codex/"+codexArchive+"/") {
		return ProviderCodex
	}
	return ProviderUnknown
}

func detectProviderFile(path string) Provider {
	f, err := openTranscript(path)
	if err != nil {
		return ProviderUnknown
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for lines := 0; scanner.Scan() && lines < 80; lines++ {
		if p := detectProviderLine(scanner.Bytes()); p != ProviderUnknown {
			return p
		}
	}
	return ProviderUnknown
}

func HydrateSession(session Session) Session {
	f, err := openTranscript(session.Path)
	if err != nil {
		return session
	}
	defer f.Close()

	if session.Provider == ProviderAntigravity {
		if dir := agySessionDir(session.Path); dir != "" && session.ID == "" {
			session.ID = filepath.Base(dir)
			applyAgyMetadata(&session, agyMetadataForBrain(filepath.Dir(dir))[session.ID])
		}
		if strings.EqualFold(filepath.Ext(session.Path), ".json") {
			hydrateAgyLine(&session, readAgyExport(session.Path))
			return finalizeSessionMetadata(session)
		}
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for lines := 0; scanner.Scan() && lines < 40; lines++ {
		line := scanner.Bytes()
		if session.Provider == ProviderAntigravity {
			hydrateAgyLine(&session, rawObject(line))
			if session.ID != "" && session.FirstPrompt != "" {
				break
			}
			continue
		}
		var env struct {
			Type      string          `json:"type"`
			Timestamp string          `json:"timestamp"`
			SessionID string          `json:"sessionId"`
			CWD       string          `json:"cwd"`
			Message   *message        `json:"message"`
			Payload   json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if session.ID == "" && env.SessionID != "" {
			session.ID = env.SessionID
		}
		if session.CWD == "" && env.CWD != "" {
			session.CWD = env.CWD
		}
		if session.StartedAt.IsZero() && env.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, env.Timestamp); err == nil {
				session.StartedAt = ts
			}
		}
		if len(env.Payload) > 0 {
			var payload struct {
				ID        string          `json:"id"`
				CWD       string          `json:"cwd"`
				Timestamp string          `json:"timestamp"`
				Type      string          `json:"type"`
				Message   string          `json:"message"`
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
			}
			if json.Unmarshal(env.Payload, &payload) == nil {
				if session.ID == "" {
					session.ID = payload.ID
				}
				if session.CWD == "" {
					session.CWD = payload.CWD
				}
				if session.StartedAt.IsZero() && payload.Timestamp != "" {
					if ts, err := time.Parse(time.RFC3339Nano, payload.Timestamp); err == nil {
						session.StartedAt = ts
					}
				}
				if session.FirstPrompt == "" && payload.Type == "user_message" {
					session.FirstPrompt = cleanPrompt(payload.Message)
				}
				if session.FirstPrompt == "" && payload.Type == "message" && payload.Role == "user" {
					session.FirstPrompt = cleanPrompt(messageText(payload.Content))
				}
			}
		}
		if session.FirstPrompt == "" && env.Type == "user" && env.Message != nil {
			session.FirstPrompt = cleanPrompt(messageText(env.Message.Content))
		}
		if session.ID != "" && session.CWD != "" && session.FirstPrompt != "" {
			break
		}
	}
	return finalizeSessionMetadata(session)
}

func HydrateSessionFromTranscript(session Session, tr Transcript) Session {
	session = HydrateSession(session)
	if session.FirstPrompt == "" {
		for _, block := range tr.Blocks {
			if block.Kind != KindUser {
				continue
			}
			if prompt := cleanPrompt(block.Text); prompt != "" {
				session.FirstPrompt = prompt
				break
			}
		}
	}
	if session.StartedAt.IsZero() {
		for _, block := range tr.Blocks {
			if block.Timestamp == "" {
				continue
			}
			if ts, err := time.Parse(time.RFC3339Nano, block.Timestamp); err == nil {
				session.StartedAt = ts
				break
			}
		}
	}
	return finalizeSessionMetadata(session)
}

func finalizeSessionMetadata(session Session) Session {
	if isInjectedAgentBootstrap(session.FirstPrompt) {
		session.FirstPrompt = ""
	}
	session.Auxiliary = auxiliarySessionKind(session.FirstPrompt)
	if session.CWD != "" {
		session.Project = filepath.Base(filepath.Clean(session.CWD))
	}
	if session.Project != "" && session.Auxiliary != "" {
		session.Title = session.Project + " — " + session.Auxiliary
	} else if session.Project != "" && session.FirstPrompt != "" {
		session.Title = session.Project + " — " + truncateInline(session.FirstPrompt, 72)
	} else if session.Project != "" {
		session.Title = session.Project
	}
	if session.Provider == ProviderAntigravity && session.Project == "" && session.FirstPrompt != "" {
		session.Title = truncateInline(session.FirstPrompt, 72)
	}
	return session
}

func auxiliarySessionKind(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	switch {
	case strings.HasPrefix(trimmed, "You are helping with git commits."):
		return "git commit helper"
	default:
		return ""
	}
}

func messageText(content json.RawMessage) string {
	if isJSONString(content) {
		return readJSONString(content)
	}
	var parts []string
	for _, cb := range decodeContentArray(content) {
		if cb.Type == "text" && strings.TrimSpace(cb.Text) != "" {
			parts = append(parts, cb.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func cleanPrompt(text string) string {
	text = stripInternalContextBlocks(text)
	text = stripInternalGoalBlocks(text)
	if isInjectedAgentsInstructions(text) || isInjectedAgentBootstrap(text) {
		return ""
	}
	return strings.TrimSpace(text)
}

func isInjectedAgentBootstrap(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "You were added to the workspace team ") ||
		(strings.HasPrefix(trimmed, "Your name is ") && strings.Contains(trimmed, "You are now assigned"))
}

func truncateInline(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= max {
		return text
	}
	if max <= 1 {
		return text[:max]
	}
	return text[:max-1] + "…"
}

func cacheBaseDir() string {
	if v := strings.TrimSpace(os.Getenv("AGENTSCRIPT_CACHE_DIR")); v != "" {
		return expandHome(v)
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "agentscript")
	}
	return expandHome("~/.cache/agentscript")
}

func cacheKey(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

func IsCodexSessionID(value string) bool {
	return codexSessionIDPattern.MatchString(value)
}

func ResolveCodexSessionID(sessionID string, roots []string) (Resolution, error) {
	if !IsCodexSessionID(sessionID) {
		return Resolution{}, fmt.Errorf("invalid Codex session ID %q", sessionID)
	}
	return resolveID(sessionID, roots, "Codex session", func(session Session) bool {
		return session.Provider == ProviderCodex || session.Provider == ProviderUnknown
	})
}

// codexArchive is where Codex moves sessions that the user archives. It keeps
// their file names and puts them all in one folder.
const codexArchive = "archived_sessions"

// codexSubdir takes both folders from one Codex home, so that one home's
// sessions never appear next to another's archive.
func codexSubdir(name string) string {
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		home = expandHome(home)
		for _, dir := range []string{"sessions", codexArchive} {
			if info, err := os.Stat(filepath.Join(home, dir)); err == nil && info.IsDir() {
				return filepath.Join(home, name)
			}
		}
	}
	return "~/.codex/" + name
}

// dropArchivedCopies lists a session that is in both Codex folders once, as
// the one in sessions, which is the one Codex resumes.
func dropArchivedCopies(sessions []Session) []Session {
	archived := func(session Session) bool {
		return filepath.Base(filepath.Dir(session.Path)) == codexArchive && len(nameIDs(session.Path)) > 0
	}
	active := map[string]bool{}
	for _, session := range sessions {
		if !archived(session) {
			active[transcriptName(session.Path)] = true
		}
	}
	return slices.DeleteFunc(sessions, func(session Session) bool {
		return archived(session) && active[transcriptName(session.Path)]
	})
}

func configSubdir(envName, subdir, fallback string) string {
	configDir := strings.TrimSpace(os.Getenv(envName))
	if configDir == "" {
		return fallback
	}
	root := filepath.Join(expandHome(configDir), subdir)
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return fallback
	}
	return root
}

func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func titleFromPath(path string) string {
	base := transcriptName(path)
	parent := filepath.Base(filepath.Dir(path))
	if parent != "." && parent != "" {
		return fmt.Sprintf("%s / %s", parent, base)
	}
	return base
}
