// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
)

type countedStream struct {
	io.Reader
	d *countedDisk
}

func (r countedStream) Close() error { r.d.closed = true; return nil }

func (r countedStream) Read(p []byte) (int, error) {
	n, e := r.Reader.Read(p)
	r.d.bytes += int64(n)
	return n, e
}

type countedDisk struct {
	StorageAPI
	data             []byte
	bytes, requested int64
	closed, remote   bool
	ctx              context.Context
}

func (d *countedDisk) IsLocal() bool { return !d.remote }

func (d *countedDisk) ReadFileStream(ctx context.Context, _, _ string, off, l int64) (io.ReadCloser, error) {
	if off+l > int64(len(d.data)) {
		return nil, errFileCorrupt
	}
	d.requested = l
	d.ctx = ctx
	return countedStream{bytes.NewReader(d.data[off : off+l]), d}, nil
}

const testReadBlock = 1 << 20

func decodeRange(ctx context.Context, e Erasure, d *countedDisk, off, n int64, w io.Writer) (int64, error) {
	d.bytes = 0
	d.closed = false
	rr := newBitrotReader(ctx, d, nil, "bucket", "object", e.ShardFileOffset(off, n, 4*testReadBlock), HighwayHash256S, nil, e.ShardSize())
	rs := []io.ReaderAt{rr}
	_, err := e.Decode(ctx, w, rs, off, n, 4*testReadBlock, []bool{true})
	closeBitrotReaders(rs)
	return d.bytes, err
}

type cancelRead struct{ cancel context.CancelFunc }

func (w cancelRead) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }

func TestMinigoRangeIO(t *testing.T) {
	minigoDecodePool(t)
	e, err := NewErasure(t.Context(), 1, 0, testReadBlock)
	if err != nil {
		t.Fatal(err)
	}
	var disk bytes.Buffer
	w := newStreamingBitrotWriterBuffer(&disk, HighwayHash256S, testReadBlock)
	for i := 0; i < 4; i++ {
		if _, err = w.Write(bytes.Repeat([]byte{byte(i + 1)}, testReadBlock)); err != nil {
			t.Fatal(err)
		}
	}
	d := &countedDisk{data: disk.Bytes()}
	const blockBytes = testReadBlock + 32
	for _, v := range []struct{ off, n, blocks int64 }{{0, 4096, 1}, {testReadBlock - 4096, 4096, 1}, {0, testReadBlock, 1}, {0, testReadBlock + 1, 2}, {3 * testReadBlock, testReadBlock, 1}} {
		var out bytes.Buffer
		got, err := decodeRange(t.Context(), e, d, v.off, v.n, &out)
		if err != nil || int64(out.Len()) != v.n || got != blockBytes*v.blocks || got != d.requested || !d.closed {
			t.Fatalf("range %+v: length=%d, read=%d, requested=%d, error=%v", v, out.Len(), got, d.requested, err)
		}
		for i, x := range out.Bytes() {
			if x != byte((int64(i)+v.off)/testReadBlock+1) {
				t.Fatal("wrong output byte", i)
			}
		}
	}
	for _, remote := range []bool{false, true} {
		d.remote = remote
		ctx, cancel := context.WithCancel(t.Context())
		got, err := decodeRange(ctx, e, d, 0, 4*testReadBlock, cancelRead{cancel})
		cancel()
		if !errors.Is(err, context.Canceled) || got != blockBytes || !d.closed || d.ctx != ctx {
			t.Fatalf("cancelled read consumed %d bytes, err=%v", got, err)
		}
	}
	d.data[9000] ^= 123
	if _, err = decodeRange(t.Context(), e, d, 0, 4096, io.Discard); err == nil {
		t.Fatal("corrupt block accepted")
	}
	if _, err = e.Decode(t.Context(), io.Discard, nil, 1, math.MaxInt64, math.MaxInt64, nil); !errors.Is(err, errInvalidArgument) {
		t.Fatal(err)
	}
}

func TestMinigoBlockPolicy(t *testing.T) {
	p, err := parseObjectBlocks("128", "rw-test, rw-second")
	if err != nil || p.forBucket("rw-second") != 128<<10 || p.forBucket("other") != blockSizeV2 {
		t.Fatal(p, err)
	}
	p, err = parseObjectBlocks("256", "")
	if err != nil || p.forBucket("rw-test") != 256<<10 || p.forBucket(minioMetaBucket) != blockSizeV2 {
		t.Fatal(p, err)
	}
	for _, v := range []string{"-1", "0", "127", "2048", "128KiB", ""} {
		if _, err = parseObjectBlocks(v, "rw-test"); err == nil {
			t.Fatal(v)
		}
	}
	if _, err = parseObjectBlocks("128", "rw-test,"); err == nil {
		t.Fatal("empty bucket accepted")
	}
}

func BenchmarkMinigoBlocks(b *testing.B) {
	minigoDecodePool(b)
	const total = 4 << 20
	for _, bs := range []int64{1 << 20, 256 << 10, 128 << 10, 64 << 10} {
		e, err := NewErasure(context.Background(), 1, 0, bs)
		if err != nil {
			b.Fatal(err)
		}
		var disk bytes.Buffer
		w := newStreamingBitrotWriterBuffer(&disk, HighwayHash256S, bs)
		block := bytes.Repeat([]byte{9}, int(bs))
		for pos := int64(0); pos < total; pos += bs {
			if _, err = w.Write(block); err != nil {
				b.Fatal(err)
			}
		}
		d := &countedDisk{data: disk.Bytes()}
		for _, n := range []int64{16 << 10, total} {
			b.Run(fmt.Sprintf("block%dKiB/read%dKiB", bs/1024, n/1024), func(b *testing.B) {
				b.ReportAllocs()
				var sum int64
				for i := 0; i < b.N; i++ {
					off := int64(0)
					if n < total {
						off = (int64(i) * 1000003) % (total - n)
					}
					got, err := decodeRange(b.Context(), e, d, off, n, io.Discard)
					if err != nil {
						b.Fatal(err)
					}
					sum += got
				}
				b.ReportMetric(float64(sum)/float64(b.N)/1024, "shardKiB/op")
			})
		}
	}
}
