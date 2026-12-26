package transcript

import (
	"sync"
	"sync/atomic"
)

// inParallel calls work for 0 to n-1 on the given number of goroutines.
func inParallel(n, workers int, work func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(workers, n) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				work(i)
			}
		})
	}
	wg.Wait()
}

// batchBytes bounds the decoded transcripts held at once while searching or
// indexing. Parsing takes several times a transcript's own size.
const batchBytes = 128 << 20

// forEachSession calls work for every session, up to four at a time, holding
// back when large transcripts would not fit in batchBytes together. One larger
// than the whole budget runs alone.
func forEachSession(sessions []Session, work func(i int, session Session)) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	released := sync.NewCond(&mu)
	free := int64(batchBytes)
	for i, session := range sessions {
		size := session.Size
		if isCompressed(session.Path) {
			size = max(size, int64(decodedSizeHint(session.Path)))
		}
		size = min(max(size, batchBytes/4), batchBytes)
		mu.Lock()
		for free < size {
			released.Wait()
		}
		free -= size
		mu.Unlock()
		wg.Go(func() {
			defer func() {
				mu.Lock()
				free += size
				mu.Unlock()
				released.Signal()
			}()
			work(i, session)
		})
	}
	wg.Wait()
}
