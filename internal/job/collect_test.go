package job

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// fakeLogStore is the narrow JobLogStore a consolidation test needs: chunks in,
// one stored capture out.
type fakeLogStore struct {
	chunks    map[int][]model.JobLogChunk
	stored    map[string]client.CapturedInput
	readErr   error
	truncated bool
}

func newFakeLogStore() *fakeLogStore {
	return &fakeLogStore{
		chunks: map[int][]model.JobLogChunk{},
		stored: map[string]client.CapturedInput{},
	}
}

func (f *fakeLogStore) ReadJobLogChunks(ctx context.Context, jobID string, segment, limit int) ([]model.JobLogChunk, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.chunks[segment], nil
}

func (f *fakeLogStore) StoreCaptured(ctx context.Context, in client.CapturedInput) (*client.ExecResult, error) {
	f.stored[in.Key] = in
	return &client.ExecResult{Status: "changed", DocHash: in.Key, Truncated: f.truncated}, nil
}

func TestCollectSegmentConcatenatesChunks(t *testing.T) {
	store := newFakeLogStore()
	store.chunks[0] = []model.JobLogChunk{
		{JobID: "j1", Segment: 0, Seq: 1, Text: "hello "},
		{JobID: "j1", Segment: 0, Seq: 2, Text: "world"},
	}
	// A chunk from another segment must never leak into this document.
	store.chunks[0] = append(store.chunks[0], model.JobLogChunk{JobID: "j1", Segment: 1, Seq: 3, Text: "other"})

	hash, truncated, err := CollectSegment(context.Background(), store, "j1", 0, client.DefaultExecMaxBytes)
	if err != nil {
		t.Fatalf("CollectSegment: %v", err)
	}
	if truncated {
		t.Error("truncated = true for a small segment")
	}
	if len(hash) != 64 {
		t.Fatalf("hash = %q, want a 64-char doc id", hash)
	}
	in, ok := store.stored[hash]
	if !ok {
		t.Fatalf("nothing stored under %q; stored keys %v", hash, keysOf(store.stored))
	}
	if got := string(in.Data); got != "hello world" {
		t.Errorf("stored data = %q, want the two chunks concatenated", got)
	}
	if !strings.Contains(in.URL, "exec://job/j1/0") {
		t.Errorf("url = %q, want the segment identity", in.URL)
	}
	if in.MaxBytes != client.DefaultExecMaxBytes {
		t.Errorf("max bytes = %d, want the exec default", in.MaxBytes)
	}
}

// TestCollectSegmentRefusesAFullChunkPage pins the no-silent-truncation rule: a
// full result-window page cannot be proven complete (a size above 10000 is a raw
// 400), so the segment is refused and the live chunks are kept.
func TestCollectSegmentRefusesAFullChunkPage(t *testing.T) {
	store := newFakeLogStore()
	chunks := make([]model.JobLogChunk, collectChunkLimit)
	for i := range chunks {
		chunks[i] = model.JobLogChunk{JobID: "j1", Segment: 0, Seq: i + 1, Text: "x"}
	}
	store.chunks[0] = chunks

	_, _, err := CollectSegment(context.Background(), store, "j1", 0, client.DefaultExecMaxBytes)
	if err == nil || !strings.Contains(err.Error(), "or more") {
		t.Fatalf("err = %v, want a refusal for a full chunk page", err)
	}
	if len(store.stored) != 0 {
		t.Errorf("a partial segment was stored anyway: %v", keysOf(store.stored))
	}
}

func TestCollectSegmentEmptyProducesEmptyHash(t *testing.T) {
	store := newFakeLogStore()
	store.chunks[0] = []model.JobLogChunk{
		{JobID: "j1", Segment: 0, Seq: 1, Text: ""},
	}
	hash, _, err := CollectSegment(context.Background(), store, "j1", 0, client.DefaultExecMaxBytes)
	if err != nil {
		t.Fatalf("CollectSegment: %v", err)
	}
	if hash != "" {
		t.Errorf("hash = %q, want empty for a segment with no text", hash)
	}
	if len(store.stored) != 0 {
		t.Errorf("an empty segment stored a document: %v", keysOf(store.stored))
	}
}

func TestCollectSegmentPropagatesReadErrors(t *testing.T) {
	store := newFakeLogStore()
	store.readErr = errors.New("store down")
	if _, _, err := CollectSegment(context.Background(), store, "j1", 0, client.DefaultExecMaxBytes); err == nil {
		t.Fatal("a read failure must not be reported as an empty segment")
	}
}

// TestCollectSegmentUsesTheCallerBudget pins both halves of the consolidation
// fix: the budget is what the caller passed (not the exec default, which could
// be smaller than the segment), and a truncated store answer is reported.
func TestCollectSegmentUsesTheCallerBudget(t *testing.T) {
	store := newFakeLogStore()
	store.truncated = true
	store.chunks[0] = []model.JobLogChunk{{JobID: "j1", Segment: 0, Seq: 1, Text: "long output"}}

	const budget int64 = 8 << 20
	hash, truncated, err := CollectSegment(context.Background(), store, "j1", 0, budget)
	if err != nil {
		t.Fatalf("CollectSegment: %v", err)
	}
	if !truncated {
		t.Error("truncated = false, want the store's truncated answer propagated")
	}
	in, ok := store.stored[hash]
	if !ok {
		t.Fatalf("nothing stored under %q; stored keys %v", hash, keysOf(store.stored))
	}
	if in.MaxBytes != budget {
		t.Errorf("max bytes = %d, want the caller's %d", in.MaxBytes, budget)
	}
}

func keysOf(m map[string]client.CapturedInput) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
