package job

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/NemoNobody/velruna/internal/model"
)

// fakeSink is an in-memory ChunkSink. It can be told to fail the next N
// appends, which is how the backpressure test pins "record and continue".
type fakeSink struct {
	mu       sync.Mutex
	chunks   []model.JobLogChunk
	failNext int
}

func (f *fakeSink) AppendJobLogChunk(ctx context.Context, chunk *model.JobLogChunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return errors.New("store unavailable")
	}
	f.chunks = append(f.chunks, *chunk)
	return nil
}

func (f *fakeSink) snapshot() []model.JobLogChunk {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.JobLogChunk, len(f.chunks))
	copy(out, f.chunks)
	return out
}

func (f *fakeSink) text() string {
	var b strings.Builder
	for _, c := range f.snapshot() {
		b.WriteString(c.Text)
	}
	return b.String()
}

func assertSeqContiguous(t *testing.T, chunks []model.JobLogChunk) {
	t.Helper()
	for i, c := range chunks {
		if c.Seq != i+1 {
			t.Fatalf("chunk %d has seq %d, want %d (seq must be monotonic without gaps)", i, c.Seq, i+1)
		}
	}
}

func TestStreamChunksAndSeqAreContiguous(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      8,
		RedactTailBytes: 4,
	})
	input := strings.Repeat("hello world\n", 4)

	if _, err := s.Write([]byte(input)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	chunks := sink.snapshot()
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want several", len(chunks))
	}
	assertSeqContiguous(t, chunks)
	if got := sink.text(); got != input {
		t.Errorf("stored text = %q, want the input %q", got, input)
	}
	for _, c := range chunks {
		if !utf8.ValidString(c.Text) {
			t.Errorf("chunk seq %d has invalid UTF-8: %q", c.Seq, c.Text)
		}
		if c.JobID != "j1" {
			t.Errorf("chunk job id = %q, want j1", c.JobID)
		}
	}
	stats := s.Stats()
	if stats.Bytes != int64(len(input)) || stats.Chunks != len(chunks) {
		t.Errorf("stats = %+v, want bytes %d and %d chunks", stats, len(input), len(chunks))
	}
}

func TestStreamRotatesSegmentsAndKeepsSeq(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      10,
		RedactTailBytes: 2,
		SegmentBytes:    25, // three 10-byte chunks fill a segment
	})
	input := strings.Repeat("line0\n", 20) // 120 bytes

	if _, err := s.Write([]byte(input)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	chunks := sink.snapshot()
	assertSeqContiguous(t, chunks)
	if got := sink.text(); got != input {
		t.Errorf("stored text = %q, want the input", got)
	}
	segments := map[int]bool{}
	last := -1
	for _, c := range chunks {
		if c.Segment < last {
			t.Fatalf("segment went backwards: %d after %d", c.Segment, last)
		}
		last = c.Segment
		segments[c.Segment] = true
	}
	if len(segments) < 2 {
		t.Fatalf("segments = %v, want at least two", segments)
	}
	closed := s.ClosedSegments()
	if len(closed) < 2 {
		t.Fatalf("closed segments = %v, want at least two", closed)
	}
	if stats := s.Stats(); stats.Segments != len(closed) {
		t.Errorf("stats.Segments = %d, want %d", stats.Segments, len(closed))
	}
}

func TestStreamMaxTotalBytesDropsTheRest(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      5,
		RedactTailBytes: 2,
		MaxTotalBytes:   20,
	})
	first := strings.Repeat("z ", 25)  // 50 bytes
	second := strings.Repeat("q ", 25) // 50 bytes

	if _, err := s.Write([]byte(first)); err != nil {
		t.Fatalf("Write(first): %v", err)
	}
	if _, err := s.Write([]byte(second)); err != nil {
		t.Fatalf("Write(second): %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	stats := s.Stats()
	if stats.Bytes != 20 {
		t.Errorf("stored bytes = %d, want the 20-byte cap", stats.Bytes)
	}
	if stats.Dropped != 80 {
		t.Errorf("dropped = %d, want 80 runes", stats.Dropped)
	}
	if got := len(sink.text()); got != 20 {
		t.Errorf("stored text length = %d, want 20", got)
	}
}

// TestStreamBudgetAcceptsContinuationBytes pins the budget edge: when the
// remaining budget is smaller than the rune, a Write that opens with the
// rune's continuation bytes must apply that prefix instead of dropping the
// whole write (taking a later rune start would exceed the budget).
func TestStreamBudgetAcceptsContinuationBytes(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      100,
		RedactTailBytes: 1,
		MaxTotalBytes:   3,
	})
	emoji := []byte("\U0001F600") // F0 9F 98 80
	// The first write accepts only the lead byte, leaving a 2-byte budget.
	if _, err := s.Write(emoji[:1]); err != nil {
		t.Fatalf("Write(lead): %v", err)
	}
	// The second write opens with continuation bytes; 2 of them fit.
	if _, err := s.Write(append(emoji[1:], 'x')); err != nil {
		t.Fatalf("Write(continuations): %v", err)
	}
	// Bytes counts emitted chunks; flush the held tail so the accepted prefix
	// is accounted.
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := s.Stats().Bytes; got != 3 {
		t.Errorf("accepted bytes = %d, want the full 3-byte budget (the whole write was dropped)", got)
	}
}

func TestStreamKeepsUTF8RunesWholeAcrossWrites(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      4,
		RedactTailBytes: 2,
	})
	euro := "\u20ac" // three bytes
	// Split the rune itself across two Writes.
	if _, err := s.Write([]byte("aaaa" + euro[:2])); err != nil {
		t.Fatalf("Write(first): %v", err)
	}
	if _, err := s.Write([]byte(euro[2:] + "bbbb")); err != nil {
		t.Fatalf("Write(second): %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	for _, c := range sink.snapshot() {
		if !utf8.ValidString(c.Text) {
			t.Errorf("chunk seq %d split a rune: %q", c.Seq, c.Text)
		}
	}
	want := "aaaa" + euro + "bbbb"
	if got := sink.text(); got != want {
		t.Errorf("stored text = %q, want %q", got, want)
	}
}

func TestStreamRedactsSecretSplitAcrossWrites(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      32,
		RedactTailBytes: 64,
	})
	prefix := strings.Repeat("x ", 100) // forces some chunks out before the secret
	if _, err := s.Write([]byte(prefix + "password=")); err != nil {
		t.Fatalf("Write(first): %v", err)
	}
	if _, err := s.Write([]byte("hunter2-secret-value\n")); err != nil {
		t.Fatalf("Write(second): %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := sink.text()
	if strings.Contains(got, "hunter2") {
		t.Fatalf("the secret survived the stream: %q", got)
	}
	if !strings.Contains(got, "velruna-redacted") {
		t.Fatalf("expected a redaction marker, got %q", got)
	}
}

func TestStreamRedactsLongSecretCrossingChunkBoundary(t *testing.T) {
	sink := &fakeSink{}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      2048,
		RedactTailBytes: 8 << 10,
	})
	input := strings.Repeat("x ", 10000) + "password=" + strings.Repeat("A", 4096) + "\n"
	// Feed in pieces so the secret really straddles a chunk boundary.
	for i := 0; i < len(input); i += 1000 {
		end := i + 1000
		if end > len(input) {
			end = len(input)
		}
		if _, err := s.Write([]byte(input[i:end])); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := sink.text()
	if strings.Contains(got, strings.Repeat("A", 64)) {
		t.Fatalf("the 4 KiB secret survived the stream")
	}
	if !strings.Contains(got, "velruna-redacted") {
		t.Fatalf("expected a redaction marker, got %q", got)
	}
}

func TestStreamStoreErrorsDoNotFailTheJob(t *testing.T) {
	sink := &fakeSink{failNext: 1 << 20}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      4,
		RedactTailBytes: 2,
	})
	n, err := s.Write([]byte("abcdefgh"))
	if err != nil {
		t.Fatalf("Write returned the store error: %v", err)
	}
	if n != len("abcdefgh") {
		t.Fatalf("Write = %d, want %d; a store failure must not shorten the write", n, len("abcdefgh"))
	}
	_ = s.Flush() // returns the last error; the job must not treat it as fatal

	if s.Stats().Errors == 0 {
		t.Error("failed appends were not counted")
	}
	stats := s.Stats()
	if stats.Bytes != 0 || stats.Chunks != 0 {
		t.Errorf("rejected chunks still advanced the counters: bytes=%d chunks=%d (log_bytes must only count stored bytes)",
			stats.Bytes, stats.Chunks)
	}
	if s.Err() == nil {
		t.Error("the last store error is not retained")
	}
	if len(sink.snapshot()) != 0 {
		t.Error("a failing sink stored chunks anyway")
	}
}

// blockingSink blocks its first append until released, simulating a store that
// is down. AppendJobLogChunk ignores ctx so the writer goroutine stays stuck
// for the duration of the test (the append timeout never fires).
type blockingSink struct {
	mu      sync.Mutex
	chunks  []model.JobLogChunk
	release chan struct{}
	blocked bool
}

func (b *blockingSink) AppendJobLogChunk(_ context.Context, chunk *model.JobLogChunk) error {
	b.mu.Lock()
	first := !b.blocked
	b.blocked = true
	b.mu.Unlock()
	if first {
		<-b.release
	}
	b.mu.Lock()
	b.chunks = append(b.chunks, *chunk)
	b.mu.Unlock()
	return nil
}

func (b *blockingSink) snapshot() []model.JobLogChunk {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]model.JobLogChunk, len(b.chunks))
	copy(out, b.chunks)
	return out
}

// TestStreamWriteDoesNotBlockOnSlowStore pins the async-sink fix: a Write must
// return immediately even when the store is stuck, and the overflow (chunks the
// store could not keep up with) must be counted in Dropped rather than blocking
// the command's output copier.
func TestStreamWriteDoesNotBlockOnSlowStore(t *testing.T) {
	sink := &blockingSink{release: make(chan struct{})}
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      256,
		RedactTailBytes: 64,
	})
	// Small chunks keep this test about the write path, not the CPU cost of
	// redaction: 33 chunks overflow the 16-slot queue, yet the redaction work
	// stays well inside the budget even under the race detector.
	input := []byte(strings.Repeat("hello world\n", 684))

	start := time.Now()
	n, err := s.Write(input)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	// The store is stuck (its append blocks forever), yet Write must return
	// well before a single append timeout: the append happens on the writer
	// goroutine, not under Write's lock.
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Write blocked for %s on a stuck store; it must return immediately", elapsed)
	}
	if n != len(input) {
		t.Fatalf("Write = %d, want %d", n, len(input))
	}
	if got := s.Stats().Dropped; got == 0 {
		t.Fatalf("overflow drops were not counted: stats=%+v", s.Stats())
	}

	// Unblock the store and drain; the writer must flush what it held and stop.
	close(sink.release)
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

// TestCollectBudgetCoversRedactionInflatedSegment pins the consolidation-budget
// fix: a segment whose stored text grew past the raw rotation threshold (via
// redaction markers) must fit within collectMaxBytes, so it is not falsely
// reported as truncated.
func TestCollectBudgetCoversRedactionInflatedSegment(t *testing.T) {
	sink := &fakeSink{}
	const segBytes int64 = 100
	chunkBytes := 16
	tailBytes := 1024
	s := NewStreamer(StreamOptions{
		JobID:           "j1",
		Sink:            sink,
		ChunkBytes:      chunkBytes,
		RedactTailBytes: tailBytes,
		SegmentBytes:    segBytes,
	})
	// Credential-shaped spans redact to a marker longer than the raw value, so
	// the stored text outgrows the raw bytes.
	input := strings.Repeat("password=hunter2 ", 12)
	if _, err := s.Write([]byte(input)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	budget := collectMaxBytes(segBytes, int64(chunkBytes), int64(tailBytes))
	sawInflated := false
	for _, seg := range s.ClosedSegments() {
		stored := 0
		for _, c := range sink.snapshot() {
			if c.Segment == seg {
				stored += len(c.Text)
			}
		}
		if int64(stored) > budget {
			t.Errorf("segment %d stores %d bytes, exceeding the consolidation budget %d", seg, stored, budget)
		}
		if int64(stored) > segBytes {
			sawInflated = true
		}
	}
	if !sawInflated {
		t.Error("no segment's stored text exceeded the raw threshold; redaction inflation is not exercised")
	}
}
