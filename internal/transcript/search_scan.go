package transcript

import (
	"bufio"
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

// sourceScanner decides from a file's raw text whether it could hold a match.
// It first looks for literals that a match must contain, which costs little
// more than decoding, and reads line by line only when those cannot decide.
type sourceScanner struct {
	opts     SearchOptions
	compiled []*regexp.Regexp
	needles  [][]byte
	// For each query, the sets of needles it requires. A match holds at least
	// one needle from every set.
	required [][][]int
	fold     bool
	decides  bool
	longest  int
}

func newSourceScanner(opts SearchOptions, compiled []*regexp.Regexp) *sourceScanner {
	s := &sourceScanner{opts: opts, compiled: compiled, fold: opts.Regex || !opts.CaseSensitive, decides: !opts.Regex, longest: 1}
	for i, query := range opts.Queries {
		var sets [][]string
		if opts.Regex {
			if parsed, err := syntax.Parse(compiled[i].String(), syntax.Perl); err == nil {
				sets = requiredLiterals(parsed)
			}
		} else if literal, ok := foldLiteral(query, s.fold); ok {
			sets = [][]string{{literal}}
		} else {
			s.decides = false
		}
		var required [][]int
		for _, set := range sets {
			var indexes []int
			for _, literal := range set {
				indexes = append(indexes, len(s.needles))
				s.needles = append(s.needles, []byte(literal))
				s.longest = max(s.longest, len(literal))
			}
			required = append(required, indexes)
		}
		s.required = append(s.required, required)
	}
	return s
}

// foldLiteral prepares a literal for text folded by lowerASCII, which cannot
// stand in for Unicode case folding.
func foldLiteral(literal string, fold bool) (string, bool) {
	if !fold {
		return literal, true
	}
	for i := range len(literal) {
		if literal[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	return strings.ToLower(literal), true
}

// requiredLiterals returns sets of literals, in lower case, such that every
// match of re contains at least one literal from each set.
func requiredLiterals(re *syntax.Regexp) [][]string {
	switch re.Op {
	case syntax.OpLiteral:
		if literal, ok := foldLiteral(string(re.Rune), true); ok {
			return [][]string{{literal}}
		}
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiterals(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min > 0 {
			return requiredLiterals(re.Sub[0])
		}
	case syntax.OpConcat:
		var out [][]string
		for _, sub := range re.Sub {
			out = append(out, requiredLiterals(sub)...)
		}
		return out
	case syntax.OpAlternate:
		var union []string
		for _, sub := range re.Sub {
			sets := requiredLiterals(sub)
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

// matches stops reading at the first proof, so an error means that nothing was
// found before it.
func (s *sourceScanner) matches(path string) (bool, error) {
	found := make([]bool, len(s.needles))
	if !s.possible(found) {
		if ok, err := s.scanChunks(path, found); !ok || err != nil {
			return false, err
		}
	}
	if s.decides {
		return true, nil
	}
	return s.scanLines(path)
}

// possible reports whether the literals found so far allow a match.
func (s *sourceScanner) possible(found []bool) bool {
	return s.enough(func(query int) bool {
		for _, set := range s.required[query] {
			if !slices.ContainsFunc(set, func(needle int) bool { return found[needle] }) {
				return false
			}
		}
		return true
	})
}

func (s *sourceScanner) enough(matched func(query int) bool) bool {
	for i := range s.opts.Queries {
		if matched(i) == (s.opts.Mode == SearchAny) {
			return s.opts.Mode == SearchAny
		}
	}
	return s.opts.Mode != SearchAny
}

func (s *sourceScanner) scanChunks(path string, found []bool) (bool, error) {
	f, err := openTranscript(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	// Carry the end of each chunk so a needle across a boundary is seen whole.
	overlap := s.longest - 1
	buf := make([]byte, overlap+searchChunkSize)
	kept := 0
	for {
		n, readErr := io.ReadFull(f, buf[kept:])
		chunk := buf[:kept+n]
		if s.fold {
			lowerASCII(chunk[kept:])
		}
		for i, needle := range s.needles {
			found[i] = found[i] || bytes.Contains(chunk, needle)
		}
		if s.possible(found) {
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

func (s *sourceScanner) scanLines(path string) (bool, error) {
	f, err := openTranscript(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	queries := make([][]byte, len(s.opts.Queries))
	for i, query := range s.opts.Queries {
		queries[i] = []byte(strings.ToLower(query))
	}
	found := make([]bool, len(queries))
	r := bufio.NewReaderSize(f, searchChunkSize)
	for {
		line, readErr := r.ReadBytes('\n')
		if !s.opts.Regex {
			// Only queries that need Unicode case folding get here.
			line = bytes.ToLower(line)
		}
		for i := range found {
			if s.opts.Regex {
				found[i] = found[i] || s.compiled[i].Match(line)
			} else {
				found[i] = found[i] || bytes.Contains(line, queries[i])
			}
		}
		if s.enough(func(query int) bool { return found[query] }) {
			return true, nil
		}
		if readErr == io.EOF {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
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
