package transport

import (
	"bytes"
	"errors"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// ErrDecodedPayloadTooLarge is returned when a compressed payload expands past
// the caller's decoded byte budget.
var ErrDecodedPayloadTooLarge = errors.New("decoded zstd payload exceeds limit")

var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(1<<20),
			zstd.WithDecoderMaxMemory(16<<20),
		)
		if err != nil {
			return nil
		}
		return dec
	},
}

// DecodeZstdBounded decompresses src while capping both decoder window memory
// and emitted bytes to maxDecoded before allocating past the budget.
func DecodeZstdBounded(src []byte, maxDecoded int64) ([]byte, error) {
	if maxDecoded <= 0 {
		return nil, ErrDecodedPayloadTooLarge
	}
	dec, _ := zstdDecoderPool.Get().(*zstd.Decoder)
	if dec == nil {
		var err error
		dec, err = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(1<<20),
			zstd.WithDecoderMaxMemory(16<<20),
		)
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		_ = dec.Reset(nil)
		zstdDecoderPool.Put(dec)
	}()

	if err := dec.Reset(bytes.NewReader(src)); err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(dec, maxDecoded+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > maxDecoded {
		return nil, ErrDecodedPayloadTooLarge
	}
	return out, nil
}
