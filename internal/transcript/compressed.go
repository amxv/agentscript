package transcript

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Codex compresses a session it has not touched for a week from <name>.jsonl
// to <name>.jsonl.zst, keeping its modification time, and restores the plain
// file when the session is resumed. Its databases keep the plain path.
const (
	plainExt      = ".jsonl"
	compressedExt = ".jsonl.zst"
)

// transcriptExt is filepath.Ext in lower case, with .jsonl.zst as one extension.
func transcriptExt(path string) string {
	if len(path) >= len(compressedExt) && strings.EqualFold(path[len(path)-len(compressedExt):], compressedExt) {
		return compressedExt
	}
	return strings.ToLower(filepath.Ext(path))
}

func isCompressed(path string) bool { return transcriptExt(path) == compressedExt }

// transcriptName is the file name without its transcript extension.
func transcriptName(path string) string {
	base := filepath.Base(path)
	if isCompressed(base) {
		return base[:len(base)-len(compressedExt)]
	}
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// plainPath names the uncompressed form of a transcript path.
func plainPath(path string) string {
	if isCompressed(path) {
		return path[:len(path)-len(compressedExt)+len(plainExt)]
	}
	return path
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// storedTranscript returns path when it exists, or else the other form of the
// same session. A path with neither form is returned unchanged.
func storedTranscript(path string) string {
	if isFile(path) {
		return path
	}
	other := plainPath(path)
	if transcriptExt(path) == plainExt {
		other = path + ".zst"
	}
	if other != path && isFile(other) {
		return other
	}
	return path
}

// zstdReader decodes one file at a time. It reads only as far as its caller
// does and owns no goroutines, so the pool may drop it. Buffering matters: the
// decoder asks for three bytes at a time between blocks.
type zstdReader struct {
	input   *bufio.Reader
	decoder *zstd.Decoder
}

// Discovery and search open thousands of files, so readers are reused.
var zstdReaders = sync.Pool{New: func() any {
	// The window limit is the zstd CLI's.
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(128<<20))
	if err != nil {
		panic(err) // The options above are constant.
	}
	return &zstdReader{input: bufio.NewReaderSize(nil, 64*1024), decoder: decoder}
}}

type compressedFile struct {
	file *os.File
	*zstdReader
}

// openTranscript streams a transcript's JSON lines from either storage form.
func openTranscript(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil || !isCompressed(path) {
		return f, err
	}
	r := zstdReaders.Get().(*zstdReader)
	r.input.Reset(f)
	if err := r.decoder.Reset(r.input); err != nil {
		zstdReaders.Put(r)
		_ = f.Close()
		return nil, damagedTranscript(path, err)
	}
	return &compressedFile{file: f, zstdReader: r}, nil
}

func (c *compressedFile) Read(p []byte) (int, error) {
	n, err := c.decoder.Read(p)
	if err == io.EOF && n == 0 {
		// The decoder reports an empty file, which holds no frame, as a clean end.
		if info, statErr := c.file.Stat(); statErr == nil && info.Size() == 0 {
			err = io.ErrUnexpectedEOF
		}
	}
	if err != nil && err != io.EOF {
		err = damagedTranscript(c.file.Name(), err)
	}
	return n, err
}

func (r *zstdReader) release() {
	_ = r.decoder.Reset(nil)
	r.input.Reset(nil)
	zstdReaders.Put(r)
}

func (c *compressedFile) Close() error {
	c.release()
	c.zstdReader = nil
	return c.file.Close()
}

func damagedTranscript(path string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	return fmt.Errorf("compressed transcript %s is damaged or incomplete: %w", path, err)
}

// readTranscript returns a whole transcript as plain JSON lines.
func readTranscript(path string) ([]byte, error) {
	if !isCompressed(path) {
		return os.ReadFile(path)
	}
	f, err := openTranscript(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out bytes.Buffer
	out.Grow(decodedSizeHint(path) + bytes.MinRead)
	if _, err := out.ReadFrom(f); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// decodedSizeHint avoids regrowing a large buffer while decoding. It ignores a
// declared size too large for the file, as a damaged header could hold one.
func decodedSizeHint(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	head := make([]byte, zstd.HeaderMaxSize)
	n, _ := io.ReadFull(f, head)
	var header zstd.Header
	if header.Decode(head[:n]) != nil || !header.HasFCS || header.FrameContentSize > uint64(info.Size())*64 {
		return 0
	}
	return int(header.FrameContentSize)
}
