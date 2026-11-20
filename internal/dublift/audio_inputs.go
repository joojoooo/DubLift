package dublift

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
)

// Cache small HLS responses for the lifetime of an audio attempt. For larger
// ones retain a digest per 64 KiB so a probe can stop early and the decoder
// can still verify every byte they both consumed before publishing a fragment.
type audioProbeInputs struct {
	mu        sync.Mutex
	remaining int64
	cached    int
	responses map[audioProbeResource]*audioProbeResponse
}

type audioProbeResource struct{ url, byteRange string }
type audioProbeResponse struct {
	header   http.Header
	status   int
	extent   string
	length   int64 // declared length, or -1 until EOF for chunked responses
	observed int64 // longest prefix examined by any reader
	blocks   [][sha256.Size]byte
	data     []byte
}

type audioProbeInputsKey struct{}

func withAudioProbeInputs(ctx context.Context) context.Context {
	return context.WithValue(ctx, audioProbeInputsKey{}, &audioProbeInputs{remaining: 2 << 20, responses: make(map[audioProbeResource]*audioProbeResponse)})
}

func (p *audioProbeInputs) serve(w http.ResponseWriter, key audioProbeResource) bool {
	p.mu.Lock()
	response := p.responses[key]
	hit := response != nil && response.data != nil && response.observed == response.length
	p.mu.Unlock()
	if hit {
		copyMediaHeaders(w.Header(), response.header)
		w.WriteHeader(response.status)
		w.Write(response.data)
	}
	return hit
}

type audioProbeWriter struct {
	http.ResponseWriter
	inputs   *audioProbeInputs
	key      audioProbeResource
	ctx      context.Context
	response *audioProbeResponse
	offset   int64
	block    int
	invalid  bool
}

func (w *audioProbeWriter) WriteHeader(status int) {
	if status == http.StatusOK || status == http.StatusPartialContent {
		size, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
		if err != nil {
			size = -1
		}
		extent := w.Header().Get("Content-Range")
		if status == http.StatusPartialContent {
			if a, b, _, err := parseContentRange(extent); err == nil {
				size = b - a + 1
			}
		}
		p := w.inputs
		p.mu.Lock()
		r := p.responses[w.key]
		if r == nil {
			r = &audioProbeResponse{status: status, extent: extent, length: size}
			if size >= 0 && size <= p.remaining && p.cached < 8 {
				r.header = w.Header().Clone()
				p.cached++
				r.data = make([]byte, size)
				p.remaining -= size
			}
			p.responses[w.key] = r
		} else if r.status != status || r.length >= 0 && size >= 0 && r.length != size || r.extent != extent {
			w.invalid = true
			recordMediaInputFailure(w.ctx, errAudioInputChanged)
		}
		w.response = r
		p.mu.Unlock()
	}
	w.ResponseWriter.WriteHeader(status)
}

var errAudioInputChanged = errors.New("HLS resource changed during audio extraction")

func (w *audioProbeWriter) Write(data []byte) (int, error) {
	if w.invalid {
		return 0, errAudioInputChanged
	}
	r := w.response
	if r != nil && len(data) > 0 {
		digest := sha256.Sum256(data)
		p := w.inputs
		p.mu.Lock()
		switch {
		case r.length >= 0 && w.offset+int64(len(data)) > r.length, w.block < len(r.blocks) && r.blocks[w.block] != digest:
			p.mu.Unlock()
			recordMediaInputFailure(w.ctx, errAudioInputChanged)
			return 0, errAudioInputChanged
		case w.block == len(r.blocks):
			r.blocks = append(r.blocks, digest)
			if r.data != nil {
				copy(r.data[w.offset:], data)
			}
		}
		w.block++
		w.offset += int64(len(data))
		r.observed = max(r.observed, w.offset)
		p.mu.Unlock()
	}
	return w.ResponseWriter.Write(data)
}

// Socket read boundaries vary between requests. Fingerprint fixed-size
// blocks, preserving premature EOF from a response with a declared length.
// Return every byte consumed, even when the block must be discarded.
func (w *audioProbeWriter) readBlock(src io.Reader, buf []byte) (int, error) {
	var n int
	for n < len(buf) {
		count, err := src.Read(buf[n:])
		n += count
		if err == io.EOF {
			end := w.offset + int64(n)
			w.inputs.mu.Lock()
			r := w.response
			if r.length >= 0 && r.length != end {
				err = io.ErrUnexpectedEOF
			} else if end < r.observed {
				err = errAudioInputChanged
			} else {
				r.length = end
			}
			w.inputs.mu.Unlock()
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
