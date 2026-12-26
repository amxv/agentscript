package transcript

import (
	"bytes"
	"encoding/binary"
	"io"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"
)

const searchChunkSize = 256 * 1024

// literalFilter rules out text that cannot hold a match, by looking for
// literals that every match contains. It never rules out a real match: what
// passes is then parsed and matched exactly.
type literalFilter struct {
	mode    SearchMode
	near    bool
	needles [][]byte
	// For each query, the sets of needles it requires. A match holds at least
	// one needle from every set.
	required [][][]int
	fold     bool
	longest  int
	folded   []byte
}

// expandLiteral turns text that a match contains into the literal sets that
// must then be present, in the form in which the filtered text stores them.
type expandLiteral func(literal string, fold bool) [][]string

func newLiteralFilter(opts SearchOptions, compiled []*regexp.Regexp, expand expandLiteral) *literalFilter {
	f := &literalFilter{mode: opts.Mode, near: opts.Near > 0, fold: opts.Regex || !opts.CaseSensitive, longest: 1}
	for i, query := range opts.Queries {
		var sets [][]string
		if opts.Regex {
			if parsed, err := syntax.Parse(compiled[i].String(), syntax.Perl); err == nil {
				sets = requiredLiterals(parsed, expand)
			}
		} else {
			if f.fold {
				query = strings.ToLower(query)
			}
			sets = expand(query, f.fold)
		}
		var required [][]int
		for _, set := range sets {
			var indexes []int
			for _, literal := range set {
				indexes = append(indexes, len(f.needles))
				f.needles = append(f.needles, []byte(literal))
				f.longest = max(f.longest, len(literal))
			}
			required = append(required, indexes)
		}
		f.required = append(f.required, required)
	}
	return f
}

// newSourceFilter filters transcripts as stored; newIndexFilter filters the
// searchText of one block.
func newSourceFilter(opts SearchOptions, compiled []*regexp.Regexp) *literalFilter {
	return newLiteralFilter(opts, compiled, sourceLiterals)
}

func newIndexFilter(opts SearchOptions, compiled []*regexp.Regexp) *literalFilter {
	return newLiteralFilter(opts, compiled, indexLiterals)
}

// requiredLiterals returns sets of literals such that every match of re
// contains at least one literal from each set.
func requiredLiterals(re *syntax.Regexp, expand expandLiteral) [][]string {
	switch re.Op {
	case syntax.OpLiteral:
		return expand(strings.ToLower(string(re.Rune)), true)
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiterals(re.Sub[0], expand)
	case syntax.OpRepeat:
		if re.Min > 0 {
			return requiredLiterals(re.Sub[0], expand)
		}
	case syntax.OpConcat:
		var out [][]string
		for _, sub := range re.Sub {
			out = append(out, requiredLiterals(sub, expand)...)
		}
		return out
	case syntax.OpAlternate:
		var union []string
		for _, sub := range re.Sub {
			sets := requiredLiterals(sub, expand)
			if len(sets) == 0 {
				return nil
			}
			// The set with the longest literals rules out the most text.
			union = append(union, slices.MaxFunc(sets, func(a, b []string) int {
				return shortest(a) - shortest(b)
			})...)
		}
		return [][]string{union}
	}
	return nil
}

func shortest(literals []string) int {
	n := len(literals[0])
	for _, literal := range literals {
		n = min(n, len(literal))
	}
	return n
}

// foldTwins adds the letters outside ASCII that case folding turns into ASCII
// ones, since lowerASCII does not. Any of them lets the text through.
func foldTwins(literals []string, fold bool) []string {
	if !fold {
		return literals
	}
	for ascii, twin := range map[string]string{"k": "\u212a", "i": "\u0130", "s": "\u017f"} {
		if strings.Contains(literals[0], ascii) {
			literals = append(literals, twin)
		}
	}
	return literals
}

// indexLiterals splits at line breaks, because hidden blocks are cut out of a
// block's text there, and at letters that lowerASCII does not fold.
func indexLiterals(literal string, fold bool) [][]string {
	var sets [][]string
	for _, part := range strings.FieldsFunc(literal, func(r rune) bool {
		return r == '\n' || r == utf8.RuneError || fold && r >= utf8.RuneSelf
	}) {
		sets = append(sets, foldTwins([]string{part}, fold))
	}
	return sets
}

// Words that the parsers write themselves: block kinds, names and labels, and
// what encoding/json escapes to.
var synthesizedText = []string{
	string(KindUser), string(KindAssistant), string(KindThinking), string(KindSystem),
	string(KindToolCall), string(KindToolResult), string(KindCommand), string(KindCommandResult),
	"bash", "edit", "write", "cd", "mcp", "image attachment", "tool reference",
	"changes", "raw", "file_path", "is_new", "content", "old_string", "new_string", "true", "false",
	"u003c", "u003e", "u0026", "u2028", "u2029", "ufffd", "u0008", "u000c", "u007f",
}

var (
	// JSON, nested JSON and quoting never change these characters or what
	// joins them.
	storedVerbatim = regexp.MustCompile("[A-Za-z0-9 _./@%=~#!*?^|;()$`-]+")
	// The parser joins "cd <folder>", and MCP server and tool names with "__".
	// A query can end inside either.
	joinedStart = regexp.MustCompile("^(?i:c?d )")
	// encoding/json writes <, > and & as escapes, which run into the next word.
	escapedStart = regexp.MustCompile("^(?i:u?0{0,2}(3c|3e|26)|u?202[89])")
	joinedNames  = regexp.MustCompile("__+")
	// Parsing keeps 16 digits of a number, pads the rest with zeros, and
	// writes small fractions with an exponent.
	paddedNumber = regexp.MustCompile("[0-9]{16}|^[0-9]*0$")
	smallNumber  = regexp.MustCompile("^[0-9.]*(e(-[0-9]*)?)?$")
)

// sourceLiterals keeps the parts of a literal that a transcript must contain
// as written. Parsing unescapes JSON, joins arguments and adds words of its
// own, so everything else is left for exact matching to decide.
func sourceLiterals(literal string, fold bool) [][]string {
	var sets [][]string
	for _, run := range storedVerbatim.FindAllString(literal, -1) {
		run = escapedStart.ReplaceAllString(run, "")
		for _, part := range joinedNames.Split(run, -1) {
			part = strings.Trim(joinedStart.ReplaceAllString(strings.Trim(part, " _"), ""), " _")
			set := storedForms(part)
			if set == nil {
				continue
			}
			if words := strings.Fields(part); len(words) > 1 {
				// A command may be stored as a list of arguments. The shell
				// tool of older Codex versions joins them without quoting, so
				// there any space can be a join; its words still have to match.
				set = append(set, strings.ReplaceAll(part, " ", `","`), strings.ReplaceAll(part, " ", `", "`),
					`\"command\":[`, `\"command\": [`)
				for _, word := range words {
					if form := storedForms(word); form != nil && len(word) > 2 {
						sets = append(sets, foldTwins(form, fold))
					}
				}
			}
			sets = append(sets, foldTwins(set, fold))
		}
	}
	return sets
}

// storedForms returns what stands for part in a transcript, or nil when
// parsing could have written it.
func storedForms(part string) []string {
	if part == "" || paddedNumber.MatchString(part) || slices.ContainsFunc(synthesizedText, func(text string) bool {
		return strings.Contains(text, strings.ToLower(part))
	}) {
		return nil
	}
	if smallNumber.MatchString(part) {
		return []string{part, "0.000000"}
	}
	return []string{part}
}

// possible reports whether the literals found so far allow a match. Near
// queries match in different blocks, so one is enough for a single block.
func (f *literalFilter) possible(found []bool, any bool) bool {
	for _, sets := range f.required {
		matched := !slices.ContainsFunc(sets, func(set []int) bool {
			return !slices.ContainsFunc(set, func(needle int) bool { return found[needle] })
		})
		if matched == any {
			return any
		}
	}
	return !any
}

func (f *literalFilter) matchesFile(path string) (bool, error) {
	found := make([]bool, len(f.needles))
	any := f.mode == SearchAny
	if f.possible(found, any) {
		return true, nil
	}
	file, err := openTranscript(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	// Carry the end of each chunk so a needle across a boundary is seen whole.
	overlap := f.longest - 1
	buf := make([]byte, overlap+searchChunkSize)
	kept := 0
	for {
		n, readErr := io.ReadFull(file, buf[kept:])
		chunk := buf[:kept+n]
		if f.fold {
			lowerASCII(chunk[kept:])
		}
		f.look(chunk, found)
		if f.possible(found, any) {
			return true, nil
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
		kept = copy(buf, chunk[len(chunk)-overlap:])
	}
}

func (f *literalFilter) look(text []byte, found []bool) {
	for i, needle := range f.needles {
		found[i] = found[i] || bytes.Contains(text, needle)
	}
}

// clone returns a filter for use by another goroutine.
func (f *literalFilter) clone() *literalFilter {
	c := *f
	c.folded = nil
	return &c
}

func (f *literalFilter) matchesBlock(text []byte) bool {
	any := f.mode == SearchAny || f.near
	found := make([]bool, len(f.needles))
	if f.possible(found, any) {
		return true
	}
	if f.fold {
		f.folded = append(f.folded[:0], text...)
		lowerASCII(f.folded)
		text = f.folded
	}
	f.look(text, found)
	return f.possible(found, any)
}

// lowerASCII folds eight bytes at a time; a byte loop costs more than decoding.
func lowerASCII(data []byte) {
	const ones = 0x0101010101010101
	i := 0
	for ; i+8 <= len(data); i += 8 {
		word := binary.LittleEndian.Uint64(data[i:])
		// Each byte's high bit says whether its low seven bits reach 'A', or
		// pass 'Z'. Bytes with their own high bit set are not ASCII.
		low := word &^ (0x80 * ones)
		upper := (low + (0x80-'A')*ones) &^ (low + (0x7f-'Z')*ones) &^ word & (0x80 * ones)
		binary.LittleEndian.PutUint64(data[i:], word|upper>>2)
	}
	for ; i < len(data); i++ {
		if data[i]-'A' < 26 {
			data[i] |= 0x20
		}
	}
}
