package transcript

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

const searchCacheVersion = 3

type searchCacheEntry struct {
	Version     int     `json:"version"`
	Path        string  `json:"path"`
	Size        int64   `json:"size"`
	ModUnixNano int64   `json:"mod_unix_nano"`
	Session     Session `json:"session"`
	Blocks      []Block `json:"blocks"`
}

type searchCacheMeta struct {
	Version     int     `json:"version"`
	Path        string  `json:"path"`
	Size        int64   `json:"size"`
	ModUnixNano int64   `json:"mod_unix_nano"`
	Session     Session `json:"session"`
}

type SearchStats struct {
	Sessions        int `json:"sessions"`
	IndexedSessions int `json:"indexed_sessions"`
	Candidates      int `json:"candidates"`
	CacheHits       int `json:"cache_hits"`
	CacheMisses     int `json:"cache_misses"`
	Parsed          int `json:"parsed"`
	ParseErrors     int `json:"parse_errors"`
	MatchedHits     int `json:"matched_hits"`
	MatchedFiles    int `json:"matched_files"`
}

type IndexStatus struct {
	Sessions   int    `json:"sessions"`
	Cached     int    `json:"cached"`
	Stale      int    `json:"stale"`
	Missing    int    `json:"missing"`
	CacheBytes int64  `json:"cache_bytes"`
	CacheDir   string `json:"cache_dir"`
}

func SearchHistory(sessions []Session, opts SearchOptions) ([]Match, SearchStats, error) {
	stats := SearchStats{Sessions: len(sessions)}
	if len(opts.Queries) == 0 {
		return nil, stats, fmt.Errorf("query cannot be empty")
	}
	if opts.Mode == "" {
		opts.Mode = SearchAll
	}
	compiled, err := compileQueries(opts)
	if err != nil {
		return nil, stats, err
	}

	var matches []Match
	indexed := make([]Session, 0, len(sessions))
	uncached := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		session = refreshSessionStat(session)
		if _, ok := loadSearchCacheMeta(session); !ok {
			uncached = append(uncached, session)
			continue
		}
		indexed = append(indexed, session)
	}
	stats.IndexedSessions = len(indexed)

	indexedCandidates, err := indexedCandidateSessions(indexed, opts, compiled)
	if err != nil {
		return nil, stats, err
	}
	type outcome struct {
		matches []Match
		failed  bool
	}
	loaded := make([]outcome, len(indexedCandidates))
	forEachSession(indexedCandidates, func(i int, session Session) {
		entry, ok := loadSearchCache(session)
		if !ok {
			loaded[i].failed = true
			return
		}
		session = mergeSession(session, entry.Session)
		if session.FirstPrompt == "" {
			session = HydrateSessionFromTranscript(session, Transcript{Path: session.Path, Provider: session.Provider, Blocks: entry.Blocks})
		}
		loaded[i].matches = summarizeMatches(searchTranscript(session, entry.Blocks, opts, compiled))
	})
	for i, result := range loaded {
		if result.failed {
			// A partial/corrupt cache should heal through the source path below.
			uncached = append(uncached, indexedCandidates[i])
			continue
		}
		stats.CacheHits++
		matches = append(matches, result.matches...)
	}

	// A match can span multiple streamed deltas, or come from normalized
	// attachment markers and tool kinds absent from the source JSON.
	var rawCandidates, normalizedCandidates []Session
	for _, session := range uncached {
		if session.Provider == ProviderAntigravity {
			normalizedCandidates = append(normalizedCandidates, session)
		} else {
			rawCandidates = append(rawCandidates, session)
		}
	}
	candidates := append(candidateSessions(rawCandidates, opts, compiled), normalizedCandidates...)
	stats.Candidates = len(indexedCandidates) + len(candidates)
	parsed := make([]outcome, len(candidates))
	forEachSession(candidates, func(i int, session Session) {
		session = refreshSessionStat(session)
		tr, err := ParseFile(session.Path)
		if err != nil {
			parsed[i].failed = true
			return
		}
		session.Provider = tr.Provider
		session = HydrateSessionFromTranscript(session, tr)
		_ = writeSearchCache(session, tr.Blocks)
		parsed[i].matches = summarizeMatches(searchTranscript(session, tr.Blocks, opts, compiled))
	})
	stats.CacheMisses = len(candidates)
	for _, result := range parsed {
		if result.failed {
			stats.ParseErrors++
			continue
		}
		stats.Parsed++
		matches = append(matches, result.matches...)
	}
	matches = dedupeMatches(matches)
	stats.MatchedHits = len(matches)
	stats.MatchedFiles = len(GroupMatches(matches))
	return matches, stats, nil
}

// summarizeMatches keeps what search prints about each match. A common word can
// match most blocks of thousands of sessions, too much text to hold at once.
func summarizeMatches(matches []Match) []Match {
	for i := range matches {
		match := &matches[i]
		match.Summary = FormatSummaryBlock(match.Block)
		match.Snippet = strings.Clone(match.Snippet)
		match.Block.Text, match.Block.ToolInput, match.Block.Raw = "", nil, nil
	}
	return matches
}

func mergeSession(base, cached Session) Session {
	cached.Path = base.Path
	cached.ModTime = base.ModTime
	cached.Size = base.Size
	if cached.Provider == "" || cached.Provider == ProviderUnknown {
		cached.Provider = base.Provider
	}
	return finalizeSessionMetadata(cached)
}

// refreshSessionStat also follows a session that Codex compressed or restored
// after the catalog was written.
func refreshSessionStat(session Session) Session {
	session.Path = storedTranscript(session.Path)
	if info, err := os.Stat(session.Path); err == nil {
		session.ModTime = info.ModTime()
		session.Size = info.Size()
	}
	return session
}

func candidateSessions(sessions []Session, opts SearchOptions, compiled []*regexp.Regexp) []Session {
	var plain, scan []Session
	for _, session := range sessions {
		if isCompressed(session.Path) {
			scan = append(scan, session)
		} else {
			plain = append(plain, session)
		}
	}
	paths, err := ripgrepCandidates(plain, opts)
	if err != nil {
		paths, scan = map[string]bool{}, sessions
	}
	maps.Copy(paths, goCandidates(scan, opts, compiled))
	out := make([]Session, 0, len(paths))
	for _, session := range sessions {
		if paths[session.Path] {
			out = append(out, session)
		}
	}
	return out
}

func indexedCandidateSessions(sessions []Session, opts SearchOptions, compiled []*regexp.Regexp) ([]Session, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	paths, err := ripgrepIndexedCandidates(sessions, opts)
	if err == nil {
		out := make([]Session, 0, len(paths))
		for _, session := range sessions {
			if paths[searchCacheTextPath(session.Path)] {
				out = append(out, session)
			}
		}
		return out, nil
	}
	return goIndexedCandidates(sessions, opts, compiled), nil
}

func ripgrepIndexedCandidates(sessions []Session, opts SearchOptions) (map[string]bool, error) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		return nil, err
	}
	var targets []string
	if len(sessions) <= 160 {
		for _, session := range sessions {
			targets = append(targets, searchCacheTextPath(session.Path))
		}
	} else {
		targets = []string{searchCacheDir()}
	}
	result := map[string]bool{}
	for qi, query := range opts.Queries {
		args := []string{"-l", "--no-messages", "-g", "*.txt"}
		if !opts.CaseSensitive {
			args = append(args, "-i")
		}
		if !opts.Regex {
			args = append(args, "-F")
		}
		if opts.Regex || strings.Contains(query, "\n") {
			args = append(args, "-U")
		}
		args = append(args, "--", query)
		args = append(args, targets...)
		out, runErr := exec.Command(rg, args...).Output()
		if runErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
				return nil, runErr
			}
		}
		set := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			abs, _ := filepath.Abs(line)
			set[abs] = true
		}
		if qi == 0 || opts.Mode == SearchAny {
			for path := range set {
				result[path] = true
			}
		} else {
			for path := range result {
				if !set[path] {
					delete(result, path)
				}
			}
		}
	}
	return result, nil
}

func goIndexedCandidates(sessions []Session, opts SearchOptions, compiled []*regexp.Regexp) []Session {
	scanner := newSourceScanner(opts, compiled)
	out := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if match, _ := scanner.matches(searchCacheTextPath(session.Path)); match {
			out = append(out, session)
		}
	}
	return out
}

func ripgrepCandidates(sessions []Session, opts SearchOptions) (map[string]bool, error) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		return nil, err
	}
	targets := searchTargets(sessions)
	if len(targets) == 0 {
		return map[string]bool{}, nil
	}
	var result map[string]bool
	for qi, query := range opts.Queries {
		args := []string{"-l", "--no-messages", "-g", "*.jsonl"}
		if !opts.CaseSensitive {
			args = append(args, "-i")
		}
		if !opts.Regex {
			args = append(args, "-F")
		}
		if opts.Regex || strings.Contains(query, "\n") {
			args = append(args, "-U")
		}
		args = append(args, "--", query)
		args = append(args, targets...)
		cmd := exec.Command(rg, args...)
		out, runErr := cmd.Output()
		if runErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
				return nil, runErr
			}
		}
		set := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			abs, _ := filepath.Abs(line)
			set[abs] = true
		}
		if qi == 0 || opts.Mode == SearchAny {
			if result == nil {
				result = map[string]bool{}
			}
			for path := range set {
				result[path] = true
			}
		} else {
			for path := range result {
				if !set[path] {
					delete(result, path)
				}
			}
		}
	}
	if result == nil {
		result = map[string]bool{}
	}
	return result, nil
}

func searchTargets(sessions []Session) []string {
	if len(sessions) <= 160 {
		out := make([]string, 0, len(sessions))
		for _, session := range sessions {
			out = append(out, session.Path)
		}
		return out
	}
	// Passing thousands of filenames can exceed ARG_MAX. Parent directories are
	// much fewer for date-partitioned Codex stores; results are filtered back to
	// the supplied session set by candidateSessions.
	seen := map[string]bool{}
	var dirs []string
	for _, session := range sessions {
		dir := filepath.Dir(session.Path)
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs
}

// goCandidates scans sources without ripgrep, which cannot read zstd itself.
func goCandidates(sessions []Session, opts SearchOptions, compiled []*regexp.Regexp) map[string]bool {
	scanner := newSourceScanner(opts, compiled)
	jobs := make(chan string)
	matches := make([]map[string]bool, min(8, len(sessions)))
	var wg sync.WaitGroup
	for i := range matches {
		matches[i] = map[string]bool{}
		wg.Go(func() {
			for path := range jobs {
				match, err := scanner.matches(path)
				// Keep a damaged file so that parsing reports it.
				if match || err != nil && isCompressed(path) {
					matches[i][path] = true
				}
			}
		})
	}
	for _, session := range sessions {
		jobs <- session.Path
	}
	close(jobs)
	wg.Wait()
	out := map[string]bool{}
	for _, set := range matches {
		maps.Copy(out, set)
	}
	return out
}

func searchCacheDir() string {
	return filepath.Join(cacheBaseDir(), "search-v2")
}

// searchCacheKey keeps one index slot for a session in either storage form.
func searchCacheKey(path string) string { return cacheKey(plainPath(path)) }

func searchCachePath(path string) string {
	return filepath.Join(searchCacheDir(), searchCacheKey(path)+".json.gz")
}

func searchCacheTextPath(path string) string {
	return filepath.Join(searchCacheDir(), searchCacheKey(path)+".txt")
}

func searchCacheMetaPath(path string) string {
	return filepath.Join(searchCacheDir(), searchCacheKey(path)+".meta.json")
}

func loadSearchCacheMeta(session Session) (searchCacheMeta, bool) {
	var meta searchCacheMeta
	session = refreshSessionStat(session)
	data, err := os.ReadFile(searchCacheMetaPath(session.Path))
	if err != nil || json.Unmarshal(data, &meta) != nil {
		return meta, false
	}
	if meta.Version != searchCacheVersion || meta.Path != session.Path || meta.Size != session.Size || meta.ModUnixNano != session.ModTime.UnixNano() {
		return meta, false
	}
	if _, err := os.Stat(searchCachePath(session.Path)); err != nil {
		return meta, false
	}
	if _, err := os.Stat(searchCacheTextPath(session.Path)); err != nil {
		return meta, false
	}
	return meta, true
}

func loadSearchCache(session Session) (searchCacheEntry, bool) {
	var entry searchCacheEntry
	if _, ok := loadSearchCacheMeta(session); !ok {
		return entry, false
	}
	session = refreshSessionStat(session)
	f, err := os.Open(searchCachePath(session.Path))
	if err != nil {
		return entry, false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return entry, false
	}
	defer gz.Close()
	if json.NewDecoder(gz).Decode(&entry) != nil {
		return entry, false
	}
	if entry.Version != searchCacheVersion || entry.Path != session.Path || entry.Size != session.Size || entry.ModUnixNano != session.ModTime.UnixNano() {
		return entry, false
	}
	return entry, true
}

func writeSearchCache(session Session, blocks []Block) error {
	dir := searchCacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := searchCachePath(session.Path)
	f, err := os.CreateTemp(dir, ".agentscript-search-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	// gzip writes in very small pieces.
	buffered := bufio.NewWriterSize(f, 64*1024)
	gz := gzip.NewWriter(buffered)
	entry := searchCacheEntry{
		Version: searchCacheVersion, Path: session.Path, Size: session.Size,
		ModUnixNano: session.ModTime.UnixNano(), Session: session, Blocks: stripRawBlocks(blocks),
	}
	err = json.NewEncoder(gz).Encode(entry)
	if closeErr := gz.Close(); err == nil {
		err = closeErr
	}
	if flushErr := buffered.Flush(); err == nil {
		err = flushErr
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicWriteFile(searchCacheTextPath(session.Path), []byte(normalizedSearchText(blocks))); err != nil {
		return err
	}
	meta := searchCacheMeta{
		Version: searchCacheVersion, Path: session.Path, Size: session.Size,
		ModUnixNano: session.ModTime.UnixNano(), Session: session,
	}
	metaData, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	// Meta is written last and acts as the commit marker for the structured and
	// text sidecars above.
	return atomicWriteFile(searchCacheMetaPath(session.Path), metaData)
}

func normalizedSearchText(blocks []Block) string {
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString(string(block.Kind))
		b.WriteByte('\n')
		b.WriteString(block.ToolName)
		b.WriteByte('\n')
		b.WriteString(block.Text)
		b.WriteByte('\n')
		b.WriteString(toolInputText(block))
		b.WriteString("\n\x1e\n")
	}
	return b.String()
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".agentscript-cache-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func replaceFile(tmp, path string) error {
	if runtime.GOOS == "windows" {
		_ = os.Remove(path)
	}
	return os.Rename(tmp, path)
}

func stripRawBlocks(blocks []Block) []Block {
	out := make([]Block, len(blocks))
	copy(out, blocks)
	for i := range out {
		out[i].Raw = nil
	}
	return out
}

func GetIndexStatus(sessions []Session) IndexStatus {
	status := IndexStatus{Sessions: len(sessions), CacheDir: searchCacheDir()}
	for _, session := range sessions {
		metaPath := searchCacheMetaPath(session.Path)
		if _, err := os.Stat(metaPath); err != nil {
			status.Missing++
			continue
		}
		if _, ok := loadSearchCacheMeta(session); ok {
			status.Cached++
		} else {
			status.Stale++
		}
		for _, path := range []string{metaPath, searchCachePath(session.Path), searchCacheTextPath(session.Path)} {
			if info, err := os.Stat(path); err == nil {
				status.CacheBytes += info.Size()
			}
		}
	}
	return status
}

func RebuildIndex(sessions []Session, progress func(done, total int, session Session)) (IndexStatus, error) {
	var mu sync.Mutex
	done := 0
	errs := make([]error, len(sessions))
	forEachSession(sessions, func(i int, session Session) {
		session = refreshSessionStat(session)
		tr, err := ParseFile(session.Path)
		if err == nil {
			session.Provider = tr.Provider
			session = HydrateSessionFromTranscript(session, tr)
			err = writeSearchCache(session, tr.Blocks)
		}
		errs[i] = err
		mu.Lock()
		defer mu.Unlock()
		done++
		if progress != nil {
			progress(done, len(sessions), session)
		}
	})
	for _, err := range errs {
		if err != nil {
			return GetIndexStatus(sessions), err
		}
	}
	return GetIndexStatus(sessions), nil
}

func ClearIndex() error {
	for _, name := range []string{"search-v1", "search-v2"} {
		if err := os.RemoveAll(filepath.Join(cacheBaseDir(), name)); err != nil {
			return err
		}
	}
	return nil
}

func RenderSearchJSON(w io.Writer, groups []SearchGroup, stats SearchStats) error {
	type jsonHit struct {
		Index     int    `json:"index"`
		EndIndex  int    `json:"end_index,omitempty"`
		Turn      int    `json:"turn,omitempty"`
		Kind      Kind   `json:"kind"`
		ToolName  string `json:"tool_name,omitempty"`
		Timestamp string `json:"timestamp,omitempty"`
		IsError   bool   `json:"is_error,omitempty"`
		Snippet   string `json:"snippet,omitempty"`
	}
	type jsonGroup struct {
		Session Session   `json:"session"`
		Count   int       `json:"count"`
		Hits    []jsonHit `json:"hits"`
	}
	outGroups := make([]jsonGroup, 0, len(groups))
	for _, group := range groups {
		out := jsonGroup{Session: group.Session, Count: group.Count, Hits: make([]jsonHit, 0, len(group.Hits))}
		for _, hit := range group.Hits {
			out.Hits = append(out.Hits, jsonHit{
				Index: hit.Block.Index, EndIndex: hit.EndIndex, Turn: hit.Block.Turn,
				Kind: hit.Block.Kind, ToolName: hit.Block.ToolName, Timestamp: hit.Block.Timestamp,
				IsError: hit.Block.IsError, Snippet: hit.Snippet,
			})
		}
		outGroups = append(outGroups, out)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Stats  SearchStats `json:"stats"`
		Groups []jsonGroup `json:"groups"`
	}{Stats: stats, Groups: outGroups})
}
