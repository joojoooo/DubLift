package dublift

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/iotest"
)

func TestAudioProbeChargesIncompleteBlocks(t *testing.T) {
	const block = 64 << 10
	for _, tc := range []struct {
		name   string
		err    error
		budget int64
	}{
		{"premature EOF", io.EOF, 2 * block},
		{"read failure", io.ErrUnexpectedEOF, 2 * block},
		{"budget exhausted", io.ErrUnexpectedEOF, block + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			failure := &mediaInputFailure{audio: true}
			ctx := withAudioProbeInputs(context.WithValue(t.Context(), mediaInputFailureKey{}, failure))
			inputs := ctx.Value(audioProbeInputsKey{}).(*audioProbeInputs)
			dst := httptest.NewRecorder()
			w := &audioProbeWriter{ResponseWriter: dst, inputs: inputs, ctx: ctx}
			w.Header().Set("Content-Length", strconv.Itoa(2*block))
			w.WriteHeader(http.StatusOK)
			budget := mediaReadBudget()
			budget.Store(tc.budget)
			const size = 2*block - 1
			src := io.MultiReader(bytes.NewReader(make([]byte, size)), iotest.ErrReader(tc.err))
			e.copyBudget(w, src, &mediaJob{ctx: ctx, budget: budget}, segmentLimit)
			if used := tc.budget - budget.Load(); used != size || e.Net.Bytes.Load() != size {
				t.Fatalf("read %d bytes, charged %d, recorded %d", size, used, e.Net.Bytes.Load())
			}
			if dst.Body.Len() != block || inputs.serve(httptest.NewRecorder(), w.key) {
				t.Fatal("served or cached an incomplete block")
			}
			if err, _ := failure.failure(); err == nil || errors.Is(err, errMediaReadBudget) != (tc.budget < size) {
				t.Fatalf("unexpected input failure: %v", err)
			}
		})
	}
}
