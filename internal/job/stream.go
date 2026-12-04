package job

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/NemoNobody/velruna/internal/model"
	"github.com/NemoNobody/velruna/internal/secretguard"
)

const (
	// DefaultStreamChunkBytes is the live chunk size. 64 KiB is small enough to
	// stay below a single index refresh and large enough that a chatty build
	// does not turn the store into a per-line write amplifier.
	DefaultStreamChunkBytes = 64 << 10

	// DefaultStreamRedactTailBytes is the redaction overlap window: the newest
	// bytes are held back until the next chunk arrives, so a credential split
	// across a chunk boundary is still seen whole. Secrets longer than the
	// window may still be cut (docs/jobs.md documents that residual risk).
	DefaultStreamRedactTailBytes = 8 << 10

	// streamAppendRetries bounds a single chunk's store retries. Retrying is
	// safe because AppendJobLogChunk is idempotent on (job, segment, seq).
	streamAppendRetries = 2

	// streamQueueSize bounds the chunk queue between the producer (the
	// command's output copier) and the store writer. When the store cannot
	// keep up the queue fills and the producer drops chunks rather than block,
	// so a store outage stalls the command's log, never the command itself.
	streamQueueSize = 16

	// streamLogField names the redaction audit field of the live stream.
	streamLogField = "job_log"
)

// ChunkSink stores one live chunk. It is deliberately narrow: the streamer
// needs nothing else from *client.Client, and a test fake is a map behind three
// lines of code.
type ChunkSink interface {
	AppendJobLogChunk(ctx context.Context, chunk *model.JobLogChunk) error
}

// StreamOptions configures a Streamer. Zero values fall back to the defaults
// above so the worker passes only what the resolved config overrides.
type StreamOptions struct {
	JobID           string
	Sink            ChunkSink
	ChunkBytes      int           // ≈ chunk size; default 64 KiB
	SegmentBytes    int64         // rotation threshold; 0 disables rotation
	MaxTotalBytes   int64         // total budget; 0 = unlimited
	RedactTailBytes int           // overlap window; default 8 KiB
	AppendTimeout   time.Duration // per-append bound; default 10s
	// Context is the base context of the appends. It lets the final flush
	// outlive a canceled worker context.
	Context context.Context
	// Now is injectable for tests.
	Now func() time.Time
}

// StreamStats is what a finished job reports about its live output.
type StreamStats struct {
	// Segments counts closed segments; the current one is not included until
	// it is closed by rotation or Flush.
	Segments int
	// Segment is the current segment index (0 before rotation, then ++).
	Segment int
	// Bytes is the raw byte count accepted into emitted chunks.
	Bytes int64
	// Chunks is the number of chunks actually handed to the sink.
	Chunks int
	// Dropped is the rune count discarded: output that crossed MaxTotalBytes,
	// or chunks the store could not keep up with (the queue was full). Either
	// way it is output the reader will not find in the log.
	Dropped int64
	// Errors counts failed store appends, retries included. The stream never
	// fails the job over a store hiccup; it records and continues.
	Errors int
}

// Streamer is the io.Writer the worker hands to the command's stdout/stderr.
//
// It is the one place where the write-order invariant meets redaction: text is
// redacted before it is chunked, and a tail window is never emitted until the
// next write (or Flush), so a secret cannot be split by a chunk boundary and
// escape the guard in halves. Seq is monotonic per job across segments, so a
// reader detects gaps without trusting index internals.
type Streamer struct {
	opts StreamOptions

	// queue carries redacted pieces from the producer (Write) to the writer
	// goroutine. The writer owns seq, segment, segSize and closed; the producer
	// owns pending and accept. stats and lastErr are shared and mu-guarded.
	queue chan chunkPiece
	done  chan struct{}

	mu      sync.Mutex
	pending []byte
	// final holds the EOF tail: chunks released by Flush that must not be
	// dropped and cannot be sent through the queue (Flush holds mu while
	// pumping, and the writer needs mu to finish a chunk — a blocking send
	// there would deadlock). The writer drains the queue first, then this
	// slice, so the order is preserved.
	final  []chunkPiece
	accept int64
	stats  StreamStats

	// seq, segment and segSize are touched only by the writer goroutine, so it
	// reads them without mu. closed and lastErr are written by the writer under
	// mu and read by Stats/ClosedSegments/Err under mu.
	seq     int
	segment int
	segSize int64
	closed  []int
	lastErr error
}

// chunkPiece is one redacted chunk queued for the store writer. rawLen is the
// raw byte count it was released from, so the writer can advance the stored-byte
// and rotation accounting without re-deriving it from the redacted text.
type chunkPiece struct {
	text   string
	rawLen int
	ts     time.Time
}

// NewStreamer returns a streamer bound to one job. It starts the store writer
// goroutine immediately; Flush drains it and stops it.
func NewStreamer(opts StreamOptions) *Streamer {
	s := &Streamer{
		opts:  opts,
		queue: make(chan chunkPiece, streamQueueSize),
		done:  make(chan struct{}),
	}
	go s.writer()
	return s
}

// Write buffers the command's output and emits whatever is old enough to be
// final. It never returns an error: a store failure must not kill a running
// command, so errors are counted and reported through Stats/Err instead.
func (s *Streamer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(p)
	if s.opts.MaxTotalBytes > 0 {
		remaining := s.opts.MaxTotalBytes - s.accept
		if remaining <= 0 {
			s.stats.Dropped += int64(utf8.RuneCount(p))
			return n, nil
		}
		if int64(len(p)) > remaining {
			keep := safeRuneCut(p, int(remaining))
			if keep <= 0 && len(s.pending) > 0 && !utf8.Valid(s.pending) {
				// p opens with continuation bytes that finish a rune begun in an
				// earlier Write. safeRuneCut backs off to a rune start and reports
				// 0, dropping the whole Write; those leading continuations are
				// still valid to take, and taking them keeps a budget that ends
				// mid-rune from silently swallowing a later Write whole.
				keep = leadingContinuationBytes(p, int(remaining))
			}
			if keep <= 0 {
				// The first rune alone exceeds the budget: nothing valid fits.
				s.stats.Dropped += int64(utf8.RuneCount(p))
				return n, nil
			}
			s.stats.Dropped += int64(utf8.RuneCount(p[keep:]))
			p = p[:keep]
		}
	}
	s.pending = append(s.pending, p...)
	s.accept += int64(len(p))
	s.pump(false)
	return n, nil
}

// Flush emits the held tail and drains the store writer before returning, so
// consolidation sees every chunk that was accepted and the current segment is
// closed. It is the worker's last act before consolidation.
func (s *Streamer) Flush() error {
	s.mu.Lock()
	s.pump(true)
	close(s.queue)
	s.mu.Unlock()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// Stats returns a snapshot of the counters.
func (s *Streamer) Stats() StreamStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// ClosedSegments lists the segments that are complete and ready to be
// consolidated, in production order.
func (s *Streamer) ClosedSegments() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int, len(s.closed))
	copy(out, s.closed)
	return out
}

// Err is the last store error the streamer swallowed.
func (s *Streamer) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// pump emits everything that is safe to emit. Callers hold s.mu.
func (s *Streamer) pump(final bool) {
	for len(s.pending) > 0 {
		var release int
		if final {
			// At EOF the whole remaining buffer is present, so a redaction
			// match cannot be split: emit it in one piece.
			release = len(s.pending)
		} else {
			// Hold the redaction window plus a full chunk; anything newer than
			// the window may still be the first half of a secret.
			if len(s.pending) < s.chunkBytes()+s.tailBytes() {
				return
			}
			release = s.chunkBytes()
			// A detected span that crosses the candidate cut would be leaked in
			// halves. Back the cut off until it lands between spans; a secret is
			// bounded, so halving reaches a safe point quickly, and the withheld
			// bytes stay buffered for the next round.
			for release > 0 && s.straddlesBoundary(release) {
				release /= 2
				release = safeRuneCut(s.pending, release)
			}
		}
		release = safeRuneCut(s.pending, release)
		if release <= 0 {
			if !final {
				return
			}
			// EOF with only continuation bytes left: they are the command's own
			// invalid tail, not a boundary we created.
			release = len(s.pending)
		}
		s.enqueue(s.redact(s.pending[:release]), release, final)
		s.pending = s.pending[release:]
	}
}

// straddlesBoundary reports whether a credential span crosses release. The
// check is exact for the guard's own notion of a match: redaction is
// deterministic and per-span, so re-redacting the prefix and the suffix
// separately reproduces the whole-buffer result unless a span spans the cut.
func (s *Streamer) straddlesBoundary(release int) bool {
	look := release + s.tailBytes()
	if look > len(s.pending) {
		look = len(s.pending)
	}
	prefix, _ := secretguard.RedactAll(streamLogField, string(s.pending[:release]))
	whole, _ := secretguard.RedactAll(streamLogField, string(s.pending[:look]))
	suffix, _ := secretguard.RedactAll(streamLogField, string(s.pending[release:look]))
	return whole != prefix+suffix
}

// redact runs the full write guard over one chunk.
func (s *Streamer) redact(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	red, _ := secretguard.RedactAll(streamLogField, string(b))
	return red
}

// enqueue hands one redacted chunk to the store writer without blocking on the
// store. Callers hold s.mu. A full queue means the store cannot keep up with
// the command's output: the chunk is dropped and counted, so the command keeps
// running and the reader sees the gap in Dropped. At EOF (final) the tail is
// kept in a separate buffer the writer drains after the queue — it must not be
// dropped, and a blocking send here would deadlock (Flush holds mu while the
// writer needs it to finish a chunk).
func (s *Streamer) enqueue(text string, rawLen int, final bool) {
	if text == "" {
		return
	}
	pc := chunkPiece{text: text, rawLen: rawLen, ts: s.now()}
	if final {
		s.final = append(s.final, pc)
		return
	}
	select {
	case s.queue <- pc:
	default:
		s.stats.Dropped += int64(utf8.RuneCountInString(text))
	}
}

// writer drains the queue in order, assigns seq and segment, and performs the
// store appends. It is the sole owner of seq/segment/segSize/closed, so chunks
// are numbered and segmented exactly as if the appends were synchronous. The
// counters advance only on a successful append: a chunk the store rejected for
// good is missing from the log, so claiming its bytes and its chunk would make
// log_bytes lie about output nobody can read.
func (s *Streamer) writer() {
	for pc := range s.queue {
		s.writeChunk(pc)
	}
	s.mu.Lock()
	tail := s.final
	s.final = nil
	s.mu.Unlock()
	for _, pc := range tail {
		s.writeChunk(pc)
	}
	s.mu.Lock()
	if s.segSize > 0 {
		s.closeSegment()
	}
	close(s.done)
	s.mu.Unlock()
}

func (s *Streamer) writeChunk(pc chunkPiece) {
	s.seq++
	chunk := &model.JobLogChunk{
		JobID:   s.opts.JobID,
		Segment: s.segment,
		Seq:     s.seq,
		Text:    pc.text,
		TS:      pc.ts,
	}
	if err := s.appendChunk(chunk); err != nil {
		return
	}
	s.mu.Lock()
	s.stats.Bytes += int64(pc.rawLen)
	s.stats.Chunks++
	s.segSize += int64(pc.rawLen)
	if s.opts.SegmentBytes > 0 && s.segSize >= s.opts.SegmentBytes {
		s.closeSegment()
	}
	s.mu.Unlock()
}

// appendChunk retries a bounded number of times, then records the failure and
// returns it. A permanently failed chunk leaves a gap in seq; that is honest —
// Errors counts it and the caller must not count its bytes as stored. It is
// called by the writer goroutine without s.mu held, so the Error/lastErr
// accounting is guarded separately.
func (s *Streamer) appendChunk(chunk *model.JobLogChunk) error {
	timeout := s.opts.AppendTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	base := s.opts.Context
	if base == nil {
		base = context.Background()
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		callCtx, cancel := context.WithTimeout(base, timeout)
		err := s.opts.Sink.AppendJobLogChunk(callCtx, chunk)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		s.mu.Lock()
		s.lastErr = err
		s.stats.Errors++
		s.mu.Unlock()
		if attempt >= streamAppendRetries {
			return lastErr
		}
	}
}

// closeSegment marks the current segment complete and starts the next one.
// Callers hold s.mu.
func (s *Streamer) closeSegment() {
	s.closed = append(s.closed, s.segment)
	s.segment++
	s.segSize = 0
	s.stats.Segments = len(s.closed)
}

func (s *Streamer) chunkBytes() int {
	if s.opts.ChunkBytes > 0 {
		return s.opts.ChunkBytes
	}
	return DefaultStreamChunkBytes
}

func (s *Streamer) tailBytes() int {
	if s.opts.RedactTailBytes > 0 {
		return s.opts.RedactTailBytes
	}
	return DefaultStreamRedactTailBytes
}

func (s *Streamer) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now().UTC()
}

// safeRuneCut moves n back to the start of the rune that contains b[n], so a
// chunk boundary never splits a UTF-8 sequence. The withheld bytes stay in the
// pending buffer for the next chunk.
func safeRuneCut(b []byte, n int) int {
	if n >= len(b) {
		return len(b)
	}
	if n <= 0 {
		return 0
	}
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return n
}

// leadingContinuationBytes is the run of continuation bytes at the start of p,
// capped at budget. Those bytes belong to a rune begun in an earlier Write, so
// taking a prefix of them is safe: the buffer stays incomplete until the rest
// arrives, and no rune that begins past the budget is touched.
func leadingContinuationBytes(p []byte, budget int) int {
	n := 0
	for n < len(p) && !utf8.RuneStart(p[n]) {
		n++
	}
	if n > budget {
		n = budget
	}
	return n
}
