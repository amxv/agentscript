package transcript

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
)

type SearchStats struct {
	Sessions          int   `json:"sessions"`
	IndexedSessions   int   `json:"indexed_sessions"`
	Candidates        int   `json:"candidates"`
	CacheHits         int   `json:"cache_hits"`
	CacheMisses       int   `json:"cache_misses"`
	Parsed            int   `json:"parsed"`
	ParseErrors       int   `json:"parse_errors"`
	MatchedHits       int   `json:"matched_hits"`
	MatchedFiles      int   `json:"matched_files"`
	IndexBytesWritten int64 `json:"-"`
}

// SearchHistory searches every session, from the index where it holds an
// unchanged copy and from the transcript otherwise. The two give the same
// result; the stats say how it was found.
func SearchHistory(sessions []Session, opts SearchOptions) ([]SearchGroup, SearchStats, error) {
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
	index := openSearchIndex()
	sessions = slices.Clone(sessions)
	newestFirst(sessions)

	const (
		absent = iota
		candidate
		indexed
		indexedCandidate
	)
	groups := make([]SearchGroup, len(sessions))
	states := make([]int, len(sessions))
	sourceFilter, indexFilter := newSourceFilter(opts, compiled), newIndexFilter(opts, compiled)
	inParallel(len(sessions), 8, func(i int) {
		session := refreshSessionStat(sessions[i])
		sessions[i] = session
		if entry, ok := openIndexEntry(session); ok {
			session = mergeSession(session, entry.header.Session)
			group, read, err := entry.search(session, opts, indexFilter.clone(), compiled)
			entry.close()
			if err == nil {
				states[i] = indexed
				if read {
					states[i] = indexedCandidate
				}
				groups[i] = group
				return
			}
			// Read a damaged entry's session from its transcript, below.
		}
		// Antigravity splits text over streamed records.
		if session.Provider == ProviderAntigravity {
			states[i] = candidate
			return
		}
		match, err := sourceFilter.matchesFile(session.Path)
		// Keep a damaged file so that parsing reports it.
		if match || err != nil && isCompressed(session.Path) {
			states[i] = candidate
		}
	})

	var candidates []Session
	var slots []int
	for i, state := range states {
		switch state {
		case candidate:
			candidates = append(candidates, sessions[i])
			slots = append(slots, i)
		case indexedCandidate:
			stats.CacheHits++
			stats.IndexedSessions++
		case indexed:
			stats.IndexedSessions++
		}
	}
	failed := make([]bool, len(candidates))
	forEachSession(candidates, func(i int, session Session) {
		tr, err := ParseFile(session.Path)
		if err != nil {
			failed[i] = true
			return
		}
		session.Provider = tr.Provider
		session = HydrateSessionFromTranscript(session, tr)
		index.add(session, tr.Blocks)
		groups[slots[i]].Session = session
		groups[slots[i]].add(searchTranscript(session, tr.Blocks, opts, compiled), opts)
	})
	// Search does not need the index, so failing to write it is not an error.
	_ = index.close()
	stats.IndexBytesWritten = index.written

	stats.Candidates = stats.CacheHits + len(candidates)
	stats.CacheMisses = len(candidates)
	for _, failed := range failed {
		if failed {
			stats.ParseErrors++
		} else {
			stats.Parsed++
		}
	}
	groups = slices.DeleteFunc(groups, func(group SearchGroup) bool { return group.Count == 0 })
	for _, group := range groups {
		stats.MatchedHits += group.Count
	}
	stats.MatchedFiles = len(groups)
	sortGroups(groups)
	return groups, stats, nil
}

// add counts every match but keeps only what search prints: a common word
// matches most blocks of thousands of sessions, too much text to hold.
func (g *SearchGroup) add(matches []Match, opts SearchOptions) {
	g.Count += len(matches)
	for _, match := range matches {
		if opts.MaxHits > 0 && len(g.Hits) == opts.MaxHits {
			return
		}
		match.Summary = FormatSummaryBlock(match.Block)
		if match.Snippet == "" {
			match.Snippet = snippetForQueries(blockBodyText(match.Block), opts.Queries)
		}
		match.Snippet = strings.Clone(match.Snippet)
		match.Block.Text, match.Block.ToolInput, match.Block.Raw = "", nil, nil
		g.Hits = append(g.Hits, match)
	}
}

func sortGroups(groups []SearchGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		if (groups[i].Session.Auxiliary == "") != (groups[j].Session.Auxiliary == "") {
			return groups[i].Session.Auxiliary == ""
		}
		return groups[i].Session.ModTime.After(groups[j].Session.ModTime)
	})
}

// mergeSession fills in what discovery left open, as hydrating from the
// transcript does.
func mergeSession(base, indexed Session) Session {
	if indexed.Provider != "" && indexed.Provider != ProviderUnknown {
		base.Provider = indexed.Provider
	}
	if base.ID == "" {
		base.ID = indexed.ID
	}
	if base.CWD == "" {
		base.CWD = indexed.CWD
	}
	if base.StartedAt.IsZero() {
		base.StartedAt = indexed.StartedAt
	}
	if base.FirstPrompt == "" {
		base.FirstPrompt = indexed.FirstPrompt
	}
	return finalizeSessionMetadata(base)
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
