package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// collectChunkLimit bounds one segment's chunk read. A default segment holds
// roughly 128 chunks; the headroom covers a config with smaller chunks. The read
// stays at the OpenSearch result window (10000): a `from+size` above it is a raw
// 400, so the cap is DETECTED from a full page (a segment with 10000 or more
// chunks is refused rather than consolidated without its tail).
const collectChunkLimit = 10000

// JobLogStore is the slice of *client.Client that consolidation needs. Narrow
// so the test fake is a map, not an OpenSearch server.
type JobLogStore interface {
	ReadJobLogChunks(ctx context.Context, jobID string, segment, limit int) ([]model.JobLogChunk, error)
	StoreCaptured(ctx context.Context, in client.CapturedInput) (*client.ExecResult, error)
}

// CollectSegment concatenates the live chunks of one segment and stores them as
// one docs-index document, returning that document's hash and whether the store
// had to cut it (the head+tail policy dropped its middle) because the segment
// was larger than maxBytes. One document per segment is what keeps a long job
// readable: each closed segment is durable even while a later one is still
// streaming. An empty segment stores nothing and returns an empty hash.
//
// maxBytes is the storage budget for this segment. The caller must pass at
// least the streamer's rotation threshold, otherwise a fully captured segment
// would be truncated in the middle on the way to the docs index.
func CollectSegment(ctx context.Context, store JobLogStore, jobID string, segment int, maxBytes int64) (string, bool, error) {
	if jobID == "" {
		return "", false, fmt.Errorf("collect job log: empty job id")
	}
	chunks, err := store.ReadJobLogChunks(ctx, jobID, segment, collectChunkLimit)
	if err != nil {
		return "", false, fmt.Errorf("collect job log: %w", err)
	}
	if len(chunks) >= collectChunkLimit {
		// A full page cannot be proven complete (the next chunk may exist, and a
		// size above the result window is a 400). Refuse instead of storing a
		// document that silently lacks its tail: the error keeps the live chunks
		// (and the record) alive for a later read or a config fix.
		return "", false, fmt.Errorf("collect job log: segment %d has %d or more chunks; not consolidating, the live chunks are kept (lower job_log_segment_bytes so a segment holds fewer chunks)", segment, collectChunkLimit)
	}
	var b strings.Builder
	for _, chunk := range chunks {
		if chunk.Segment != segment {
			continue
		}
		b.WriteString(chunk.Text)
	}
	if b.Len() == 0 {
		return "", false, nil
	}
	res, err := store.StoreCaptured(ctx, client.CapturedInput{
		Key:      segmentDocKey(jobID, segment),
		URL:      fmt.Sprintf("exec://job/%s/%d", jobID, segment),
		Title:    fmt.Sprintf("job %s segment %d", jobID, segment),
		Data:     []byte(b.String()),
		MaxBytes: maxBytes,
	})
	if err != nil {
		return "", false, fmt.Errorf("collect job log: %w", err)
	}
	return res.DocHash, res.Truncated, nil
}

// segmentDocKey is the docs-index identity of one consolidated segment. It is
// hashed like execKeyHash so the document id is path-safe, and it names the
// same document across retries.
func segmentDocKey(jobID string, segment int) string {
	sum := sha256.Sum256([]byte("job\x00" + jobID + "\x00" + strconv.Itoa(segment)))
	return hex.EncodeToString(sum[:])
}
