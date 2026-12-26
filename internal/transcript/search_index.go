package transcript

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// The search index holds one file per session: a JSON header line, then a zstd
// stream of blocks. Each block is a length-prefixed JSON record without its
// text, then the length-prefixed text that search matches against.
//
// The index is only ever a shortcut. Search reads a session that is not in it
// from its transcript, with the same result.
const (
	searchIndexVersion = 4
	searchIndexFolder  = "search-v3"
	searchIndexExt     = ".idx"
)

// searchIndexLimit caps what the index takes on disk. Variables so that tests
// can reach the limits with small fixtures.
var searchIndexLimit int64 = 500_000_000

// indexBatchBytes is how much a command collects before it takes the lock and
// writes. It is held in memory, never on disk.
var indexBatchBytes int64 = 16 << 20

// oldCacheFolders were written by earlier releases: 0.3.0 to 0.5.1 kept the
// index in search-v2 without a limit, and 0.3.0 kept its catalog in catalog-v1.
var oldCacheFolders = []string{"search-v1", "search-v2", "catalog-v1"}

type indexHeader struct {
	Version     int     `json:"version"`
	Path        string  `json:"path"`
	Size        int64   `json:"size"`
	ModUnixNano int64   `json:"mod_unix_nano"`
	Session     Session `json:"session"`
}

func (h indexHeader) describes(session Session) bool {
	return h.Version == searchIndexVersion && h.Path == session.Path && h.Size == session.Size && h.ModUnixNano == session.ModTime.UnixNano()
}

type indexRecord struct {
	Block
	TextLen int `json:"text_len"`
}

func searchIndexDir() string {
	return filepath.Join(cacheBaseDir(), searchIndexFolder)
}

// searchIndexPath keeps one index slot for a session in either storage form.
func searchIndexPath(path string) string {
	return filepath.Join(searchIndexDir(), cacheKey(plainPath(path))+searchIndexExt)
}

// searchText is everything search can match in a block.
func searchText(b Block) string {
	return strings.Join([]string{string(b.Kind), b.ToolName, b.Text, toolInputText(b)}, "\n")
}

// searchTextStart is where a block's own text begins in its searchText.
func searchTextStart(b Block) int { return len(b.Kind) + len(b.ToolName) + 2 }

var indexEncoders = sync.Pool{New: func() any {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true), zstd.WithWindowSize(4<<20))
	if err != nil {
		panic(err) // The options above are constant.
	}
	return encoder
}}

var errIndexEntryTooLarge = errors.New("session is too large to index")

// cappedBuffer stops an entry that would not be kept before it uses memory.
type cappedBuffer struct {
	bytes.Buffer
	limit int64
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if int64(b.Len()+len(p)) > b.limit {
		return 0, errIndexEntryTooLarge
	}
	return b.Buffer.Write(p)
}

func encodeIndexEntry(session Session, blocks []Block, limit int64) ([]byte, error) {
	header, err := json.Marshal(indexHeader{
		Version: searchIndexVersion, Path: session.Path, Size: session.Size,
		ModUnixNano: session.ModTime.UnixNano(), Session: session,
	})
	if err != nil {
		return nil, err
	}
	out := &cappedBuffer{limit: limit}
	if _, err := out.Write(append(header, '\n')); err != nil {
		return nil, err
	}
	encoder := indexEncoders.Get().(*zstd.Encoder)
	defer func() {
		encoder.Reset(nil)
		indexEncoders.Put(encoder)
	}()
	encoder.Reset(out)
	writeSized := func(data []byte) error {
		if _, err := encoder.Write(binary.AppendUvarint(nil, uint64(len(data)))); err != nil {
			return err
		}
		_, err := encoder.Write(data)
		return err
	}
	for _, block := range blocks {
		record := indexRecord{Block: block, TextLen: len(block.Text)}
		record.Text = ""
		data, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		if err := writeSized(data); err != nil {
			return nil, err
		}
		if err := writeSized([]byte(searchText(block))); err != nil {
			return nil, err
		}
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// indexEntry streams one session's blocks from the index.
type indexEntry struct {
	header indexHeader
	file   *os.File
	*zstdReader
	blocks       *bufio.Reader
	record, text bytes.Buffer
}

// openIndexEntry fails when the session is not indexed, or has changed since.
func openIndexEntry(session Session) (*indexEntry, bool) {
	f, err := os.Open(searchIndexPath(session.Path))
	if err != nil {
		return nil, false
	}
	e := &indexEntry{file: f, zstdReader: zstdReaders.Get().(*zstdReader)}
	e.input.Reset(f)
	line, err := e.input.ReadBytes('\n')
	if err != nil || json.Unmarshal(line, &e.header) != nil || !e.header.describes(session) || e.decoder.Reset(e.input) != nil {
		e.close()
		return nil, false
	}
	return e, true
}

// indexedSession returns what the index knows about an unchanged session.
func indexedSession(session Session) (Session, bool) {
	e, ok := openIndexEntry(session)
	if !ok {
		return Session{}, false
	}
	defer e.close()
	return e.header.Session, true
}

func (e *indexEntry) close() {
	e.zstdReader.release()
	_ = e.file.Close()
}

// next loads the following block's record and searchText.
func (e *indexEntry) next() error {
	if e.blocks == nil {
		e.blocks = bufio.NewReaderSize(e.decoder, 64*1024)
	}
	for i, part := range []*bytes.Buffer{&e.record, &e.text} {
		size, err := binary.ReadUvarint(e.blocks)
		if err != nil {
			if i > 0 && err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		part.Reset()
		if n, err := part.ReadFrom(io.LimitReader(e.blocks, int64(size))); err != nil {
			return err
		} else if uint64(n) != size {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func (e *indexEntry) block() (Block, error) {
	var record indexRecord
	if err := json.Unmarshal(e.record.Bytes(), &record); err != nil {
		return Block{}, err
	}
	start := searchTextStart(record.Block)
	if record.TextLen < 0 || start+record.TextLen > e.text.Len() {
		return Block{}, io.ErrUnexpectedEOF
	}
	record.Text = string(e.text.Bytes()[start : start+record.TextLen])
	return record.Block, nil
}

// search matches the session's blocks as they are read, and builds only those
// whose text passes the filter. Near queries span blocks, so those are kept.
func (e *indexEntry) search(session Session, opts SearchOptions, filter *literalFilter, compiled []*regexp.Regexp) (group SearchGroup, read bool, err error) {
	group.Session = session
	var blocks []Block
	for {
		if err := e.next(); err == io.EOF {
			break
		} else if err != nil {
			return SearchGroup{}, false, err
		}
		if !filter.matchesBlock(e.text.Bytes()) {
			continue
		}
		block, err := e.block()
		if err != nil {
			return SearchGroup{}, false, err
		}
		read = true
		blocks = append(blocks, block)
		if opts.Near == 0 {
			group.add(searchTranscript(session, blocks, opts, compiled), opts)
			blocks = blocks[:0]
		}
	}
	group.add(searchTranscript(session, blocks, opts, compiled), opts)
	return group, read, nil
}

// searchIndex adds sessions to the index and keeps it under searchIndexLimit.
//
// It keeps the sessions that were active most recently. Those are the ones
// that --since, --project and --latest searches are about, and the order does
// not depend on what is searched for: a word that matches everything fills the
// index once with the newest sessions and then stops, instead of writing every
// session and deleting most of them again. Sessions whose transcript is gone
// leave first.
//
// Every change happens under a lock shared by all agentscript processes, and
// room is made before a file is written, so the folder does not pass the limit
// even while several commands run.
type searchIndex struct {
	mu           sync.Mutex
	pending      []indexFile
	pendingBytes int64
	// Once the index is full, only sessions newer than its oldest are added.
	full    bool
	oldest  time.Time
	purged  bool
	written int64
	err     error
}

// An indexFile's modification time is that of its session.
type indexFile struct {
	path    string
	size    int64
	modTime time.Time
	data    []byte
}

func (f indexFile) older(other indexFile) int {
	if c := f.modTime.Compare(other.modTime); c != 0 {
		return c
	}
	return strings.Compare(f.path, other.path)
}

// openSearchIndex removes what earlier releases left and trims an index that
// is over the limit, so any command that calls it brings the cache in order.
func openSearchIndex() *searchIndex {
	x := &searchIndex{}
	x.commit(nil)
	return x
}

// wants reports whether an entry for session would be kept.
func (x *searchIndex) wants(session Session) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.err == nil && (!x.full || session.ModTime.After(x.oldest))
}

func (x *searchIndex) add(session Session, blocks []Block) {
	if !x.wants(session) {
		return
	}
	// No single session may crowd out the rest.
	data, err := encodeIndexEntry(session, blocks, searchIndexLimit/10)
	if err != nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.pending = append(x.pending, indexFile{path: searchIndexPath(session.Path), size: diskBytes(int64(len(data))), modTime: session.ModTime, data: data})
	x.pendingBytes += int64(len(data))
	if x.pendingBytes >= indexBatchBytes {
		x.flush()
	}
}

func (x *searchIndex) close() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.pending) > 0 {
		x.flush()
	}
	return x.err
}

func (x *searchIndex) flush() {
	batch := x.pending
	x.pending, x.pendingBytes = nil, 0
	x.commit(batch)
}

func (x *searchIndex) commit(batch []indexFile) {
	if x.err != nil {
		return
	}
	x.err = withIndexLock(func() error {
		for _, name := range oldCacheFolders {
			// A folder that an older agentscript is writing to goes next time.
			_ = os.RemoveAll(filepath.Join(cacheBaseDir(), name))
		}
		folder := scanIndexFolder()
		folder.shrink(searchIndexLimit, nil)
		slices.SortFunc(batch, func(a, b indexFile) int { return b.older(a) })
		var err error
		for _, file := range batch {
			if !x.purged && folder.total+file.size > searchIndexLimit {
				x.purged = true
				folder.dropDeletedSessions()
			}
			written, writeErr := folder.add(file)
			x.written += written
			err = errors.Join(err, writeErr)
		}
		x.full = folder.total > searchIndexLimit-searchIndexLimit/100
		if len(folder.files) > 0 {
			x.oldest = folder.files[0].modTime
		}
		return err
	})
}

// indexFolder is the index on disk while its lock is held, oldest file first.
type indexFolder struct {
	files []indexFile
	total int64
}

func scanIndexFolder() *indexFolder {
	folder := &indexFolder{}
	entries, _ := os.ReadDir(searchIndexDir())
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(searchIndexDir(), entry.Name())
		if strings.HasPrefix(entry.Name(), ".agentscript-") && os.Remove(path) == nil {
			continue // Left by a command that was killed; writers hold the lock.
		}
		folder.total += fileDiskBytes(info)
		if filepath.Ext(path) == searchIndexExt {
			folder.files = append(folder.files, indexFile{path: path, size: fileDiskBytes(info), modTime: info.ModTime()})
		}
	}
	slices.SortFunc(folder.files, indexFile.older)
	return folder
}

// remove deletes the files that drop selects. Windows refuses while another
// command reads one; such a file stays, and still counts.
func (d *indexFolder) remove(drop func(indexFile) bool) {
	d.files = slices.DeleteFunc(d.files, func(file indexFile) bool {
		if !drop(file) {
			return false
		}
		if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
			return false
		}
		d.total -= file.size
		return true
	})
}

// shrink drops the oldest files, or those older than keep, until total fits.
func (d *indexFolder) shrink(limit int64, keep *indexFile) {
	d.remove(func(file indexFile) bool {
		return d.total > limit && (keep == nil || file.older(*keep) < 0)
	})
}

func (d *indexFolder) dropDeletedSessions() {
	d.remove(func(file indexFile) bool {
		f, err := os.Open(file.path)
		if err != nil {
			return false
		}
		defer f.Close()
		line, err := bufio.NewReader(f).ReadBytes('\n')
		var header indexHeader
		if err != nil || json.Unmarshal(line, &header) != nil {
			return true
		}
		return !isFile(storedTranscript(header.Path))
	})
}

// add writes one entry if dropping older ones can make room for it.
func (d *indexFolder) add(file indexFile) (written int64, err error) {
	d.remove(func(old indexFile) bool { return old.path == file.path })
	room := searchIndexLimit - d.total
	for _, old := range d.files {
		if old.older(file) < 0 {
			room += old.size
		}
	}
	if room < file.size {
		return 0, nil
	}
	d.shrink(searchIndexLimit-file.size, &file)
	if d.total+file.size > searchIndexLimit {
		return 0, nil
	}
	if err := atomicWriteFile(file.path, file.data); err != nil {
		return 0, err
	}
	_ = os.Chtimes(file.path, file.modTime, file.modTime)
	if info, err := os.Stat(file.path); err == nil {
		file.size = max(file.size, fileDiskBytes(info))
	}
	written = int64(len(file.data))
	file.data = nil
	d.total += file.size
	at, _ := slices.BinarySearchFunc(d.files, file, indexFile.older)
	d.files = slices.Insert(d.files, at, file)
	return written, nil
}

// diskBytes rounds a length up to whole 4 KiB blocks, the usual minimum.
func diskBytes(length int64) int64 { return (length + 4095) &^ 4095 }

// withIndexLock runs change while no other agentscript changes the index. The
// operating system releases the lock if a command is killed.
func withIndexLock(change func() error) error {
	if err := os.MkdirAll(cacheBaseDir(), 0o755); err != nil {
		return err
	}
	path := searchIndexDir() + ".lock"
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		release, busy, err := tryLockFile(path)
		if err == nil {
			defer release()
			return change()
		}
		if !busy {
			return fmt.Errorf("lock the search index: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("the search index is in use by another agentscript command")
		}
	}
}

type IndexStatus struct {
	Sessions   int    `json:"sessions"`
	Cached     int    `json:"cached"`
	Stale      int    `json:"stale"`
	Missing    int    `json:"missing"`
	CacheBytes int64  `json:"cache_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
	CacheDir   string `json:"cache_dir"`
}

// GetIndexStatus counts the given sessions. The size is that of the whole index.
func GetIndexStatus(sessions []Session) IndexStatus {
	_ = openSearchIndex().close()
	return indexStatus(sessions)
}

func indexStatus(sessions []Session) IndexStatus {
	status := IndexStatus{Sessions: len(sessions), LimitBytes: searchIndexLimit, CacheDir: searchIndexDir()}
	for _, session := range sessions {
		session = refreshSessionStat(session)
		if _, ok := indexedSession(session); ok {
			status.Cached++
		} else if isFile(searchIndexPath(session.Path)) {
			status.Stale++
		} else {
			status.Missing++
		}
	}
	status.CacheBytes = scanIndexSize()
	return status
}

// scanIndexSize measures the folder without the lock, so it changes nothing.
func scanIndexSize() int64 {
	var total int64
	entries, _ := os.ReadDir(searchIndexDir())
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += fileDiskBytes(info)
		}
	}
	return total
}

// RebuildIndex indexes sessions again, newest first, and stops parsing once
// the rest would not be kept. A session that cannot be read does not stop it.
func RebuildIndex(sessions []Session, progress func(done, total int, session Session)) (IndexStatus, error) {
	sessions = slices.Clone(sessions)
	newestFirst(sessions)
	index := openSearchIndex()
	var mu sync.Mutex
	done := 0
	errs := make([]error, len(sessions))
	forEachSession(sessions, func(i int, session Session) {
		session = refreshSessionStat(session)
		if index.wants(session) {
			tr, err := ParseFile(session.Path)
			if err == nil {
				session.Provider = tr.Provider
				index.add(HydrateSessionFromTranscript(session, tr), tr.Blocks)
			}
			if err != nil {
				errs[i] = fmt.Errorf("could not index %s: %w", session.Path, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		done++
		if progress != nil {
			progress(done, len(sessions), session)
		}
	})
	err := errors.Join(append(errs, index.close())...)
	return indexStatus(sessions), err
}

func newestFirst(sessions []Session) {
	slices.SortStableFunc(sessions, func(a, b Session) int { return b.ModTime.Compare(a.ModTime) })
}

func ClearIndex() error {
	return withIndexLock(func() error {
		for _, name := range append([]string{searchIndexFolder}, oldCacheFolders...) {
			if err := os.RemoveAll(filepath.Join(cacheBaseDir(), name)); err != nil {
				return err
			}
		}
		return nil
	})
}
