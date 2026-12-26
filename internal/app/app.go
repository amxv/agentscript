package app

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/amxv/agentscript/internal/buildinfo"
	"github.com/amxv/agentscript/internal/transcript"
)

const commandName = "agentscript"

var version = buildinfo.CurrentVersion()

func Run(args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printRootHelp(stdout)
		return nil
	}
	if len(args) == 1 && isVersionArg(args[0]) {
		_, _ = fmt.Fprintf(stdout, "%s %s\n", commandName, version)
		return nil
	}

	// A copied transcript path is the most common agent-to-agent transfer input.
	// Make it useful without requiring the receiving agent to learn subcommands.
	if transcript.LooksLikeTranscriptReference(args[0]) {
		return runHandoff(args, stdout, stderr)
	}

	switch args[0] {
	case "handoff", "continue":
		return runHandoff(args[1:], stdout, stderr)
	case "open":
		return runOpen(args[1:], stdin, stdout, stderr, printOpenHelp, nil)
	case "codex":
		return runOpen(args[1:], stdin, stdout, stderr, printCodexHelp, transcript.ResolveCodexSessionID)
	case "antigravity", "agy":
		return runOpen(args[1:], stdin, stdout, stderr, printAntigravityHelp, transcript.ResolveAntigravitySessionID)
	case "slice":
		return runSlice(args[1:], stdout)
	case "list", "ls":
		return runList(args[1:], stdout)
	case "search":
		return runSearch(args[1:], stdout)
	case "index":
		return runIndex(args[1:], stdout)
	case "commands", "cmds":
		return runCommands(args[1:], stdout)
	case "files":
		return runFiles(args[1:], stdout, false)
	case "changes":
		return runFiles(args[1:], stdout, true)
	case "activity", "git", "pr":
		return runActivity(args[1:], stdout)
	case "compactions", "compact":
		return runCompactions(args[1:], stdout)
	case "export":
		return runExport(args[1:], stdout)
	case "split":
		return runSplit(args[1:], stdout)
	case "config":
		return runConfig(args[1:], stdout)
	default:
		return fmt.Errorf("unknown command %q (run `%s --help`)", args[0], commandName)
	}
}

type commonFlags struct {
	format           string
	out              string
	profile          string
	kinds            string
	hideKinds        string
	maxLines         int
	expand           string
	markdownStyle    string
	hideThinking     bool
	hideTools        bool
	hideToolResults  bool
	hideCommands     bool
	messagesOnly     bool
	showTimestamps   bool
	showTurns        bool
	showInternalGoal bool
	showInternal     bool
	showThinking     bool
	showTools        bool
	showToolResults  bool
	showCommands     bool
	tools            string
	hideToolNames    string
}

func (c commonFlags) renderOptions() (transcript.RenderOptions, error) {
	opts := transcript.RenderOptions{}
	cfg, err := transcript.LoadConfig()
	if err != nil {
		return opts, err
	}
	opts, err = transcript.ApplyProfile(opts, cfg, c.profile)
	if err != nil {
		return opts, err
	}
	if c.format != "" {
		opts.Format = c.format
	}
	if c.hideThinking {
		opts.HideThinking = true
	}
	if c.showThinking {
		opts.HideThinking = false
	}
	if c.hideTools {
		opts.HideTools = true
	}
	if c.showTools {
		opts.HideTools = false
	}
	if c.hideToolResults {
		opts.HideToolResults = true
	}
	if c.showToolResults {
		opts.HideToolResults = false
	}
	if c.hideCommands {
		opts.HideCommands = true
	}
	if c.showCommands {
		opts.HideCommands = false
	}
	if c.messagesOnly {
		opts.MessagesOnly = true
	}
	if c.showTimestamps {
		opts.ShowTimestamps = true
	}
	if c.showTurns {
		opts.ShowTurns = true
	}
	if c.showInternalGoal {
		opts.ShowInternalGoal = true
	}
	if c.showInternal {
		opts.ShowInternal = true
		opts.ShowInternalGoal = true
	}
	if c.tools != "" {
		opts.OnlyTools = splitCSV(c.tools)
	}
	if c.hideToolNames != "" {
		opts.HideToolNames = splitCSV(c.hideToolNames)
	}
	if c.kinds != "" {
		opts.OnlyKinds = transcript.ParseKinds(splitCSV(c.kinds))
	}
	if c.hideKinds != "" {
		opts.HideKinds = transcript.ParseKinds(splitCSV(c.hideKinds))
	}
	if c.maxLines >= 0 {
		opts.MaxLines = c.maxLines
	}
	if c.expand != "" {
		if strings.EqualFold(c.expand, "all") {
			opts.ExpandAll = true
		} else {
			idxs, err := parseIndexList(c.expand)
			if err != nil {
				return opts, err
			}
			opts.ExpandIndexes = idxs
		}
	}
	if c.markdownStyle != "" {
		opts.MarkdownStyle = c.markdownStyle
	}
	return opts, nil
}

func addCommonFlags(fs *flag.FlagSet, c *commonFlags) {
	fs.StringVar(&c.format, "format", "", "output format: text, md, html, json")
	fs.StringVar(&c.out, "out", "", "write output to file instead of stdout")
	fs.StringVar(&c.profile, "profile", "", "render profile: full, compact, messages, handoff, debug, commands, tools, or config-defined")
	fs.StringVar(&c.kinds, "kind", "", "only show comma-separated block kinds: user,assistant,thinking,tool_call,tool_result,command,command_result")
	fs.StringVar(&c.hideKinds, "hide-kind", "", "hide comma-separated block kinds")
	fs.BoolVar(&c.hideThinking, "hide-thinking", false, "hide thinking blocks")
	fs.BoolVar(&c.showThinking, "show-thinking", false, "show thinking blocks, overriding profile/config")
	fs.BoolVar(&c.hideThinking, "no-thinking", false, "alias for --hide-thinking")
	fs.BoolVar(&c.hideTools, "hide-tools", false, "hide non-command tool calls and results")
	fs.BoolVar(&c.showTools, "show-tools", false, "show non-command tool calls/results, overriding profile/config")
	fs.BoolVar(&c.hideTools, "no-tools", false, "alias for --hide-tools")
	fs.BoolVar(&c.hideToolResults, "hide-tool-results", false, "hide tool and command result blocks")
	fs.BoolVar(&c.showToolResults, "show-tool-results", false, "show tool and command result blocks, overriding profile/config")
	fs.BoolVar(&c.hideToolResults, "no-results", false, "alias for --hide-tool-results")
	fs.BoolVar(&c.hideCommands, "hide-commands", false, "hide shell command blocks and their results")
	fs.BoolVar(&c.showCommands, "show-commands", false, "show command blocks/results, overriding profile/config")
	fs.BoolVar(&c.messagesOnly, "messages-only", false, "show only user and assistant messages")
	fs.BoolVar(&c.showTimestamps, "timestamps", false, "show timestamps in block headers")
	fs.BoolVar(&c.showTurns, "turns", false, "show user-turn numbers in block headers")
	fs.BoolVar(&c.showInternalGoal, "show-internal-goal", false, "show Codex internal goal/context blocks")
	fs.BoolVar(&c.showInternal, "show-internal", false, "show injected runtime instructions and context")
	fs.StringVar(&c.tools, "tools", "", "only show tool/command blocks with these comma-separated names")
	fs.StringVar(&c.hideToolNames, "hide-tool", "", "hide tool/command blocks with these comma-separated names")
	fs.IntVar(&c.maxLines, "max-lines", -1, "collapse block bodies longer than N lines; use 0 to disable")
	fs.StringVar(&c.expand, "expand", "", "expand collapsed block index list like 12,18 or all")
	fs.StringVar(&c.markdownStyle, "md-style", "", "markdown style: compact, llm-context, audit")
}

func runOpen(args []string, stdin *os.File, stdout, stderr io.Writer, help func(io.Writer), resolveID func(string, []string) (transcript.Resolution, error)) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		help(stdout)
		return nil
	}

	var c commonFlags
	var pathFlag string
	var latest int
	var provider string
	var roots string
	var project string
	var since string
	var noTUI bool
	var refresh bool
	var selection blockSelection
	var page pageFlags

	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addCommonFlags(fs, &c)
	addPageFlags(fs, &page, &selection)
	fs.StringVar(&pathFlag, "path", "", "path to a Claude Code, Codex, or Antigravity transcript")
	fs.StringVar(&pathFlag, "p", "", "alias for --path")
	fs.StringVar(&selection.slice, "slice", "", "slice by stable block index, e.g. 0:100, 100:, :50")
	fs.StringVar(&selection.turnSlice, "turn-slice", "", "slice by user-turn number, e.g. 1:5")
	fs.IntVar(&selection.from, "from", -1, "slice start block index")
	fs.IntVar(&selection.to, "to", -1, "slice end block index, inclusive")
	fs.IntVar(&selection.around, "around", -1, "show blocks around this index")
	fs.IntVar(&selection.before, "before", 25, "number of blocks before --around")
	fs.IntVar(&selection.after, "after", 50, "number of blocks after --around")
	fs.IntVar(&latest, "latest", 0, "open the Nth latest transcript; 1 is most recent")
	fs.StringVar(&provider, "provider", "", "provider filter for latest/picker: claude, codex, or antigravity")
	fs.StringVar(&roots, "roots", "", "comma-separated roots for discovery and session ID lookup")
	fs.StringVar(&project, "project", "", "only consider sessions whose project/cwd matches this value")
	fs.StringVar(&since, "since", "", "only consider sessions since a date or duration such as 2026-09-01 or 30d")
	fs.BoolVar(&noTUI, "no-tui", false, "do not launch the picker when no path is provided")
	fs.BoolVar(&refresh, "refresh", false, "refresh the cached session catalog before discovery")
	if err := fs.Parse(interspersed(args, openValueFlags())); err != nil {
		return err
	}
	if fs.NArg() > 0 && isHelpArg(fs.Arg(0)) {
		help(stdout)
		return nil
	}
	if err := page.validate(selection); err != nil {
		return err
	}
	path := pathFlag
	if fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	if resolveID != nil && path == "" {
		help(stdout)
		return nil
	}
	if path != "" {
		if resolveID == nil {
			resolveID = transcript.ResolveSessionReference
		}
		resolved, err := resolveID(path, splitCSV(roots))
		if err != nil {
			return err
		}
		noteOtherFiles(stderr, path, resolved)
		path = resolved.Path
	}
	if path == "" {
		sessions, err := transcript.DiscoverCached(0, parseProvider(provider), splitCSV(roots), refresh)
		if err != nil {
			return err
		}
		sessions, err = filterSessions(sessions, project, since)
		if err != nil {
			return err
		}
		if len(sessions) > 80 {
			sessions = sessions[:80]
		}
		if len(sessions) == 0 {
			return errors.New("no transcripts found in default roots; pass --path or add --roots")
		}
		if latest > 0 {
			if latest > len(sessions) {
				return fmt.Errorf("--latest %d requested, but only %d transcripts were found", latest, len(sessions))
			}
			path = sessions[latest-1].Path
		} else if noTUI {
			sessions = transcript.HydrateSessions(sessions, 20)
			printSessions(stdout, sessions, 20)
			return nil
		} else {
			sessions = transcript.HydrateSessions(sessions, 30)
			picked, err := pickSession(stdin, stdout, sessions)
			if err != nil {
				printSessions(stdout, sessions, 20)
				_, _ = fmt.Fprintln(stderr, "Picker unavailable; pass one of the paths above with `agentscript open <path>`.")
				return nil
			}
			path = picked.Path
		}
	}
	return renderPath(path, stdout, c, selection, page, fs)
}

func runSlice(args []string, stdout io.Writer) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		printSliceHelp(stdout)
		return nil
	}
	var c commonFlags
	selection := newBlockSelection()
	var page pageFlags
	fs := flag.NewFlagSet("slice", flag.ContinueOnError)
	addCommonFlags(fs, &c)
	addPageFlags(fs, &page, &selection)
	fs.StringVar(&selection.turnSlice, "turn-slice", "", "select an inclusive user-turn range")
	valueFlags := pageValueFlags()
	valueFlags["turn-slice"] = true
	if err := fs.Parse(interspersed(args, valueFlags)); err != nil {
		return err
	}
	if fs.NArg() == 0 || isHelpArg(fs.Arg(0)) {
		printSliceHelp(stdout)
		return nil
	}
	selection.slice = fs.Arg(1)
	if err := page.validate(selection); err != nil {
		return err
	}
	if selection.slice == "" && selection.turnSlice == "" && selection.last == 0 && selection.lastTurns == 0 {
		printSliceHelp(stdout)
		return nil
	}
	if selection.slice != "" && selection.last > 0 {
		return errors.New("use a block range or --last")
	}
	return renderPath(fs.Arg(0), stdout, c, selection, page, fs)
}

func runList(args []string, stdout io.Writer) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		printListHelp(stdout)
		return nil
	}
	var latest int
	var provider, roots, project, since string
	var refresh bool
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.IntVar(&latest, "latest", 50, "number of latest transcripts to show")
	fs.StringVar(&provider, "provider", "", "provider filter: claude, codex, or antigravity")
	fs.StringVar(&roots, "roots", "", "comma-separated roots for discovery")
	fs.StringVar(&project, "project", "", "only show sessions whose project/cwd matches this value")
	fs.StringVar(&since, "since", "", "only show sessions since a date or duration such as 30d")
	fs.BoolVar(&refresh, "refresh", false, "refresh the cached session catalog")
	if err := fs.Parse(interspersed(args, listValueFlags())); err != nil {
		return err
	}
	if fs.NArg() > 0 && isHelpArg(fs.Arg(0)) {
		printListHelp(stdout)
		return nil
	}
	sessions, err := transcript.DiscoverCached(0, parseProvider(provider), splitCSV(roots), refresh)
	if err != nil {
		return err
	}
	sessions, err = filterSessions(sessions, project, since)
	if err != nil {
		return err
	}
	if latest > 0 && len(sessions) > latest {
		sessions = sessions[:latest]
	}
	sessions = transcript.HydrateSessions(sessions, len(sessions))
	printSessions(stdout, sessions, latest)
	return nil
}

func runSearch(args []string, stdout io.Writer) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		printSearchHelp(stdout)
		return nil
	}
	var c commonFlags
	var latest, near, limit, hits int
	var provider, roots, kind, tool, project, since string
	var regex, caseSensitive, all, any, refresh bool
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	addCommonFlags(fs, &c)
	fs.IntVar(&latest, "latest", 0, "search only the N latest transcripts (default: all)")
	fs.IntVar(&limit, "limit", 20, "maximum matching sessions to print; 0 means all")
	fs.IntVar(&hits, "hits", 3, "maximum matching blocks to print per session; 0 means all")
	fs.StringVar(&provider, "provider", "", "provider filter: claude, codex, or antigravity")
	fs.StringVar(&roots, "roots", "", "comma-separated roots for discovery")
	fs.StringVar(&project, "project", "", "only search sessions whose project/cwd matches this value")
	fs.StringVar(&since, "since", "", "only search sessions since a date or duration such as 30d")
	fs.StringVar(&kind, "search-kind", "", "only search comma-separated block kinds")
	fs.StringVar(&tool, "tool", "", "only search comma-separated tool/command names")
	fs.BoolVar(&regex, "regex", false, "treat queries as regular expressions")
	fs.BoolVar(&caseSensitive, "case-sensitive", false, "case-sensitive search")
	fs.BoolVar(&any, "any", false, "match any query argument instead of requiring all")
	fs.BoolVar(&all, "all", false, "deprecated compatibility alias; all query args are required by default")
	fs.IntVar(&near, "near", 0, "require all query args to appear within N blocks")
	fs.BoolVar(&refresh, "refresh", false, "refresh the cached session catalog before searching")
	if err := fs.Parse(interspersed(args, searchValueFlags())); err != nil {
		return err
	}
	if fs.NArg() == 0 || isHelpArg(fs.Arg(0)) {
		printSearchHelp(stdout)
		return nil
	}
	queries := fs.Args()
	sessions, err := transcript.DiscoverCached(0, parseProvider(provider), splitCSV(roots), refresh)
	if err != nil {
		return err
	}
	sessions, err = filterSessions(sessions, project, since)
	if err != nil {
		return err
	}
	if latest > 0 && len(sessions) > latest {
		sessions = sessions[:latest]
	}
	searchCommon := c
	if searchCommon.profile == "" {
		// Search should cover all normalized block kinds by default, regardless of
		// a user's default rendering profile (for example "compact"). Explicit
		// search/render flags still apply below.
		searchCommon.profile = "full"
	}
	renderOpts, err := searchCommon.renderOptions()
	if err != nil {
		return err
	}
	mode := transcript.SearchAll
	if any && !all && near == 0 {
		mode = transcript.SearchAny
	}
	searchKinds := transcript.ParseKinds(splitCSV(kind))
	if kind == "" && len(renderOpts.OnlyKinds) > 0 {
		searchKinds = renderOpts.OnlyKinds
	}
	searchTools := splitCSV(tool)
	if tool == "" && len(renderOpts.OnlyTools) > 0 {
		searchTools = renderOpts.OnlyTools
	}
	groups, stats, err := transcript.SearchHistory(sessions, transcript.SearchOptions{
		Queries: queries, Mode: mode, Near: near, Regex: regex, CaseSensitive: caseSensitive,
		Kinds: searchKinds, Tools: searchTools, RenderOptions: renderOpts, MaxHits: hits,
	})
	if err != nil {
		return err
	}
	if limit > 0 && len(groups) > limit {
		groups = groups[:limit]
	}
	searchFormat := strings.ToLower(strings.TrimSpace(c.format))
	if searchFormat != "" && searchFormat != "text" && searchFormat != "plain" && searchFormat != "json" {
		return fmt.Errorf("search supports --format text or json, got %q", c.format)
	}
	writer := stdout
	var outFile *os.File
	if c.out != "" {
		if dir := filepath.Dir(c.out); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		f, err := os.Create(c.out)
		if err != nil {
			return err
		}
		defer f.Close()
		outFile = f
		writer = outFile
	}
	if searchFormat == "json" {
		return transcript.RenderSearchJSON(writer, groups, stats)
	}
	_, _ = fmt.Fprintf(writer, "%d matching sessions, %d hits; searched %d transcripts (%d candidates)\n\n", stats.MatchedFiles, stats.MatchedHits, stats.Sessions, stats.Candidates)
	for i, group := range groups {
		s := group.Session
		_, _ = fmt.Fprintf(writer, "[%d] %-6s %-16s %s\n", i+1, s.Provider, formatTime(s.ModTime), s.Title)
		if s.Project != "" || s.ID != "" {
			_, _ = fmt.Fprintf(writer, "    project: %s  session: %s\n", fallbackDash(s.Project), fallbackDash(s.ID))
		}
		if s.Auxiliary != "" {
			_, _ = fmt.Fprintf(writer, "    auxiliary: %s\n", s.Auxiliary)
		}
		for _, m := range group.Hits {
			if m.EndIndex > m.Block.Index {
				summary := strings.TrimPrefix(m.Summary, fmt.Sprintf("#%03d ", m.Block.Index))
				_, _ = fmt.Fprintf(writer, "    #%03d–#%03d %s\n", m.Block.Index, m.EndIndex, summary)
			} else {
				_, _ = fmt.Fprintf(writer, "    %s\n", m.Summary)
			}
			if m.Snippet != "" {
				_, _ = fmt.Fprintf(writer, "      %s\n", m.Snippet)
			}
		}
		_, _ = fmt.Fprintf(writer, "    continue: %s\n", handoffCommand(s.Path))
		_, _ = fmt.Fprintf(writer, "    inspect: %s open %q --around %d\n", commandName, s.Path, group.Hits[0].Block.Index)
		if group.Count > len(group.Hits) {
			_, _ = fmt.Fprintf(writer, "    (%d more hits; use --hits 0 to show all)\n", group.Count-len(group.Hits))
		}
		_, _ = fmt.Fprintln(writer)
	}
	return nil
}

// noteOtherFiles says which file an ID opened when several hold that ID.
func noteOtherFiles(stderr io.Writer, id string, resolved transcript.Resolution) {
	if len(resolved.Others) == 0 {
		return
	}
	_, _ = fmt.Fprintf(stderr, "note: %d files match %s; opening %s\n", len(resolved.Others)+1, id, resolved.Path)
	for _, other := range resolved.Others {
		_, _ = fmt.Fprintf(stderr, "  also: %s\n", other)
	}
}

func renderPath(path string, stdout io.Writer, c commonFlags, selection blockSelection, page pageFlags, fs *flag.FlagSet) error {
	tr, err := transcript.ParseFile(path)
	if err != nil {
		return err
	}
	tr.Blocks, err = selection.selectBlocks(tr.Blocks)
	if err != nil {
		return err
	}
	opts, err := c.renderOptions()
	if err != nil {
		return err
	}
	if page.maxChars > 0 && !filepath.IsAbs(tr.Path) {
		tr.Path, err = filepath.Abs(tr.Path)
		if err != nil {
			return err
		}
	}
	writer := stdout
	if c.out != "" {
		if err := os.MkdirAll(filepath.Dir(c.out), 0o755); err != nil && filepath.Dir(c.out) != "." {
			return err
		}
		f, err := os.Create(c.out)
		if err != nil {
			return err
		}
		defer f.Close()
		writer = f
	}
	if page.maxChars > 0 {
		return transcript.RenderPage(writer, tr, opts, page.maxChars, page.nextCommand(tr, fs))
	}
	return transcript.Render(writer, tr, opts)
}

func pickSession(stdin *os.File, stdout io.Writer, sessions []transcript.Session) (transcript.Session, error) {
	if stdin == nil {
		return transcript.Session{}, errors.New("stdin unavailable")
	}
	if len(sessions) == 0 {
		return transcript.Session{}, errors.New("no sessions")
	}
	if !isTerminal(stdin) {
		return transcript.Session{}, errors.New("stdin is not a terminal")
	}
	restore, _ := enableRawMode(stdin)
	if restore != nil {
		defer restore()
	}
	reader := bufio.NewReader(stdin)
	limit := len(sessions)
	if limit > 30 {
		limit = 30
	}
	selected := 0
	for {
		_, _ = fmt.Fprint(stdout, "\033[H\033[2J")
		_, _ = fmt.Fprintln(stdout, "agentscript open — latest transcripts")
		_, _ = fmt.Fprintln(stdout, "↑/↓ or j/k to move, enter to open, q to quit")
		_, _ = fmt.Fprintln(stdout)
		for i := 0; i < limit; i++ {
			prefix := "  "
			if i == selected {
				prefix = "> "
			}
			s := sessions[i]
			_, _ = fmt.Fprintf(stdout, "%s%2d. %-6s %-16s %s\n", prefix, i+1, s.Provider, formatTime(s.ModTime), s.Title)
		}
		b, err := reader.ReadByte()
		if err != nil {
			return transcript.Session{}, err
		}
		switch b {
		case 'q', 3, 27:
			// Escape may be an arrow prefix; try to read the rest without blocking too badly.
			if b == 27 {
				b2, _ := reader.ReadByte()
				b3, _ := reader.ReadByte()
				if b2 == '[' {
					switch b3 {
					case 'A':
						if selected > 0 {
							selected--
						}
					case 'B':
						if selected < limit-1 {
							selected++
						}
					}
					continue
				}
			}
			return transcript.Session{}, errors.New("cancelled")
		case 'k':
			if selected > 0 {
				selected--
			}
		case 'j':
			if selected < limit-1 {
				selected++
			}
		case '\r', '\n':
			return sessions[selected], nil
		}
	}
}

func enableRawMode(stdin *os.File) (func(), error) {
	get := exec.Command("stty", "-g")
	get.Stdin = stdin
	state, err := get.Output()
	if err != nil {
		return nil, err
	}
	raw := exec.Command("stty", "raw", "-echo")
	raw.Stdin = stdin
	if err := raw.Run(); err != nil {
		return nil, err
	}
	return func() {
		restore := exec.Command("stty", strings.TrimSpace(string(state)))
		restore.Stdin = stdin
		_ = restore.Run()
	}, nil
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func printSessions(w io.Writer, sessions []transcript.Session, limit int) {
	if limit <= 0 || limit > len(sessions) {
		limit = len(sessions)
	}
	_, _ = fmt.Fprintln(w, "Provider  Time              Title / Path")
	for i := 0; i < limit; i++ {
		s := sessions[i]
		_, _ = fmt.Fprintf(w, "%2d. %-7s %-16s %s\n", i+1, s.Provider, formatTime(s.ModTime), s.Title)
		_, _ = fmt.Fprintf(w, "    %s\n", s.Path)
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("2006-01-02 15:04")
}

func commonValueFlags() map[string]bool {
	return map[string]bool{
		"format": true, "out": true, "tools": true, "hide-tool": true, "profile": true, "kind": true, "hide-kind": true, "max-lines": true, "expand": true, "md-style": true,
	}
}

func openValueFlags() map[string]bool {
	m := pageValueFlags()
	for _, k := range []string{"path", "p", "slice", "turn-slice", "from", "to", "around", "before", "after", "latest", "provider", "roots", "project", "since"} {
		m[k] = true
	}
	return m
}

func listValueFlags() map[string]bool {
	return map[string]bool{"latest": true, "provider": true, "roots": true, "project": true, "since": true}
}

func searchValueFlags() map[string]bool {
	m := commonValueFlags()
	for _, k := range []string{"latest", "limit", "hits", "provider", "roots", "project", "since", "search-kind", "tool", "near"} {
		m[k] = true
	}
	return m
}

func interspersed(args []string, valueFlags map[string]bool) []string {
	flags := []string{}
	positional := []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		name := strings.TrimLeft(arg, "-")
		if eq := strings.Index(name, "="); eq >= 0 {
			name = name[:eq]
		}
		if valueFlags[name] && !strings.Contains(arg, "=") && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(flags, positional...)
}

func parseProvider(v string) transcript.Provider {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "claude", "claude-code":
		return transcript.ProviderClaude
	case "codex":
		return transcript.ProviderCodex
	case "antigravity", "agy":
		return transcript.ProviderAntigravity
	default:
		return ""
	}
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func isVersionArg(v string) bool { return v == "--version" }

func isHelpArg(v string) bool {
	switch v {
	case "-h", "--help", "help":
		return true
	default:
		return false
	}
}

func printRootHelp(w io.Writer) {
	writeLines(w,
		"agentscript - read Claude Code, Codex, and Antigravity transcripts",
		"",
		"Usage:",
		"  agentscript [--version]",
		"  agentscript <command> [arguments]",
		"",
		"Commands:",
		"  handoff <path>    continuation-ready context for another agent (alias: continue)",
		"  open [path]       open/render a transcript, or pick from latest sessions",
		"  codex <session-id>  open/render a Codex transcript by session ID",
		"  antigravity <session-id>  open an Antigravity conversation by UUID (alias: agy)",
		"  slice <path> <range>  render a stable block-index range or select a tail",
		"  search <query>    search transcript history across providers",
		"  index             inspect/rebuild the search index (at most 500 MB)",
		"  list              list latest discovered transcripts",
		"  commands          show shell commands and optional outputs",
		"  files             show files referenced in a transcript",
		"  changes           show files changed in a transcript",
		"  activity          summarize Git/PR/push/test activity",
		"  compactions       inspect compaction boundaries and token usage",
		"  export            export a transcript to text, Markdown, JSON, or HTML",
		"  split             split a transcript into multiple rendered files",
		"  config            show or initialize agentscript config",
		"",
		"Agent handoff:",
		"  If a user gives you a transcript path and asks you to continue, run `agentscript handoff <path>` first.",
		"  A bare transcript path also works: `agentscript /path/to/session.jsonl`.",
		"  Compressed Codex sessions (.jsonl.zst) work everywhere a transcript does.",
		"",
		"Examples:",
		"  agentscript handoff ~/.codex/sessions/.../rollout.jsonl",
		"  agentscript /path/to/session.jsonl",
		"  agentscript open ~/.claude/projects/.../session.jsonl",
		"  agentscript open --path ~/.codex/sessions/.../rollout.jsonl.zst --hide-thinking",
		"  agentscript codex 019f91bc-123f-7692-8a78-21e54d6677e6",
		"  agentscript open transcript.jsonl --slice 0:100 --out context.md --format md",
		"  agentscript slice transcript.jsonl 100: --messages-only",
		"  agentscript search \"publish-pr\" --provider codex",
		"  agentscript search \"old migration\" --project agentscript --since 90d",
		"  agentscript list --latest 20",
		"  agentscript open --provider antigravity --latest 1",
	)
}

func printOpenHelp(w io.Writer) {
	writeLines(w,
		"agentscript open - open or render a transcript",
		"",
		"Usage:",
		"  agentscript open [path] [flags]",
		"  agentscript open --path <path> [flags]",
		"  agentscript open --latest 1 [flags]",
		"",
		"Important flags:",
		"  --slice 0:100          render block indexes 0 through 100",
		"  --from 0 --to 100      same as --slice 0:100",
		"  --last 80              select the last 80 blocks before filters",
		"  --last-turns 3         select the last 3 user turns before filters",
		"  --max-chars 20000      cap rendered characters and include a continuation if needed",
		"  --around 100           render around block #100",
		"  --hide-thinking        hide thinking blocks",
		"  --show-internal-goal   show Codex internal goal/context blocks",
		"  --show-internal        show all injected runtime instructions/context",
		"  --hide-tools           hide non-command tool calls/results",
		"  --hide-commands        hide shell commands/results",
		"  --hide-tool Bash       hide a named tool/command",
		"  --messages-only        show only user/assistant messages",
		"  --format text|md|html|json  output format",
		"  --out file             write output to file",
		"  --project name         restrict latest/picker discovery to a project/cwd",
		"  --provider name        restrict latest/picker to claude, codex, or antigravity",
		"  --since 30d            restrict latest/picker discovery by recency",
		"",
		"Compressed Codex sessions (.jsonl.zst) open directly or by their original .jsonl path.",
		"Use --last-turns as the selection on its own. JSON pages include next.index and next.command when truncated.",
		"",
		"Examples:",
		"  agentscript open transcript.jsonl --last-turns 3 --hide-tool-results",
		"  agentscript open --max-chars 20000 transcript.jsonl --last 80 --format json",
		"  agentscript open 'C:\\Users\\me\\session.jsonl' --last 80",
		"  agentscript open 'file:///C:/Users/me/session.jsonl'",
	)
}

func printCodexHelp(w io.Writer) {
	writeLines(w,
		"agentscript codex - open or render a Codex transcript by session ID",
		"",
		"Usage:",
		"  agentscript codex <session-id> [flags]",
		"",
		"Session lookup:",
		"  Uses $CODEX_HOME/sessions and $CODEX_HOME/archived_sessions when either exists.",
		"  Falls back to the same folders in ~/.codex.",
		"  Override lookup with --roots <path>.",
		"  Finds sessions that Codex has compressed (.jsonl.zst) too.",
		"  For a file named <thread-id>_<rollout-id>, either ID works. A thread ID opens",
		"  the thread's latest file and names the earlier ones on stderr.",
		"",
		"Examples:",
		"  agentscript codex 019f91bc-123f-7692-8a78-21e54d6677e6",
		"  agentscript codex 019f91bc-123f-7692-8a78-21e54d6677e6 --last 80",
		"  agentscript codex 019f91bc-123f-7692-8a78-21e54d6677e6 --roots /custom/sessions",
		"",
		"Rendering flags are the same as `agentscript open`.",
	)
}

func printAntigravityHelp(w io.Writer) {
	writeLines(w,
		"agentscript antigravity - open an Antigravity conversation by UUID (alias: agy)",
		"",
		"Usage:",
		"  agentscript antigravity <session-id> [flags]",
		"  agentscript agy <session-id> [--roots <paths>] [flags]",
		"",
		"Antigravity CLI stores transcript JSONL under ~/.gemini/antigravity-cli/brain.",
		"On Windows the default is %USERPROFILE%\\.gemini\\antigravity-cli\\brain.",
		"Use --roots to search a custom brain directory or exported captures.",
		"",
		"Examples:",
		"  agentscript agy 019f91bc-123f-7692-8a78-21e54d6677e6 --last-turns 2",
		"  agentscript open --provider antigravity --latest 1",
		"",
		"Rendering flags are the same as for agentscript open.",
	)
}

func printSliceHelp(w io.Writer) {
	writeLines(w,
		"agentscript slice - render a stable block-index range or transcript tail",
		"",
		"Usage:",
		"  agentscript slice <path> <range> [flags]",
		"  agentscript slice <path> --last N [flags]",
		"  agentscript slice <path> --last-turns N [flags]",
		"  agentscript slice <path> --turn-slice 2:4 [flags]",
		"",
		"Tail selection counts blocks or numbered user turns before display filters.",
		"Use --max-chars N to page at block boundaries. JSON includes next.index and next.command when truncated.",
		"",
		"Examples:",
		"  agentscript slice transcript.jsonl 0:100",
		"  agentscript slice transcript.jsonl 100: --out new-task.md --format md",
		"  agentscript slice transcript.jsonl --last 80 --max-chars 20000",
		"  agentscript slice --last-turns 3 transcript.jsonl --messages-only",
	)
}

func printSearchHelp(w io.Writer) {
	writeLines(w,
		"agentscript search - search Claude Code, Codex, and Antigravity transcript history",
		"",
		"Usage:",
		"  agentscript search <query> [flags]",
		"",
		"By default all query arguments must match the same block and all discovered history is searched.",
		"Use --any for OR matching, --near N for multi-block proximity, and --latest N to limit history.",
		"Results do not depend on the search index. Sessions outside it are read from their transcripts,",
		"so a search over all of a long history takes longer; see `agentscript index`.",
		"",
		"Important flags:",
		"  --project name         filter by normalized project/cwd",
		"  --since 30d            filter by date/duration",
		"  --provider name        filter by claude, codex, or antigravity",
		"  --limit 20             maximum matching sessions printed",
		"  --hits 3               maximum hits printed per session",
		"  --format json          structured output",
		"  --refresh              refresh the session catalog first",
		"",
		"Examples:",
		"  agentscript search \"r2 cors\"",
		"  agentscript search push rejected --near 20",
		"  agentscript search permission denied --any --provider codex",
		"  agentscript search publish-pr --project agentscript --since 90d",
	)
}

func printListHelp(w io.Writer) {
	writeLines(w,
		"agentscript list - list latest discovered transcripts",
		"",
		"Usage:",
		"  agentscript list [--latest 50] [--provider claude|codex|antigravity] [--project name] [--since 30d]",
		"",
		"Compressed Codex sessions (.jsonl.zst) are listed once, as the plain file when both exist.",
		"Codex sessions you archived are included.",
	)
}

func writeLines(w io.Writer, lines ...string) {
	for _, line := range lines {
		_, _ = fmt.Fprintln(w, line)
	}
}
