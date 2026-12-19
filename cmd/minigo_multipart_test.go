// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
)

type lateFailureDisk struct{ StorageAPI }

func (*lateFailureDisk) CreateFile(_ context.Context, _, _, _ string, n int64, r io.Reader) error {
	got, e := io.Copy(io.Discard, r)
	if e != nil {
		return e
	}
	if got != n {
		return io.ErrUnexpectedEOF
	}
	return errFaultyDisk
}

func TestMinigoLateWriteFailure(t *testing.T) {
	minigoDecodePool(t)
	w := newStreamingBitrotWriter(&lateFailureDisk{}, "", "v", "p", 16384, HighwayHash256S, 1<<20)
	if _, err := w.Write(make([]byte, 16384)); err != nil {
		t.Fatal(err)
	}
	if err := closeBitrotWriters([]io.Writer{w})[0]; !errors.Is(err, errFaultyDisk) {
		t.Fatalf("post-drain failure lost: %v", err)
	}
}

type failedCommitDisk struct{ StorageAPI }

func (d *failedCommitDisk) RenameData(ctx context.Context, sv, sp string, f FileInfo, dv, dp string, opts RenameOptions) (RenameDataResp, error) {
	if dv == "retry-bucket" {
		return RenameDataResp{}, errFaultyDisk
	}
	return d.StorageAPI.RenameData(ctx, sv, sp, f, dv, dp, opts)
}

func TestMinigoMultipartRetry(t *testing.T) {
	for _, n := range []int{1, 4} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			previous := newObjectBlocks
			newObjectBlocks = objectBlockPolicy{size: 128 << 10}
			defer func() { newObjectBlocks = previous }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			obj, dirs, err := prepareErasure(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			defer removeRoots(dirs)
			defer obj.Shutdown(context.Background())
			bucket, key := "retry-bucket", "retry"
			if err = obj.MakeBucket(ctx, bucket, MakeBucketOptions{}); err != nil {
				t.Fatal(err)
			}
			opts := ObjectOptions{}
			created, err := obj.NewMultipartUpload(ctx, bucket, key, opts)
			if err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte{8}, 1<<20)
			pi, err := obj.PutObjectPart(ctx, bucket, key, created.UploadID, 2, mustGetPutObjReader(t, bytes.NewReader(data), int64(len(data)), getMD5Hash(data), ""), opts)
			if err != nil {
				t.Fatal(err)
			}
			xl := *obj.(*erasureServerPools).serverPools[0].sets[0]
			orig := xl.getDisks
			xl.getDisks = func() []StorageAPI {
				disks := append([]StorageAPI(nil), orig()...)
				for i := 0; i <= len(disks)/2; i++ {
					disks[i] = &failedCommitDisk{disks[i]}
				}
				return disks
			}
			parts := []CompletePart{{PartNumber: 2, ETag: pi.ETag}}
			if _, err = xl.CompleteMultipartUpload(ctx, bucket, key, created.UploadID, parts, opts); !errors.As(err, new(InsufficientWriteQuorum)) {
				t.Fatalf("expected quorum failure: %v", err)
			}
			if _, err = obj.CompleteMultipartUpload(ctx, bucket, key, created.UploadID, parts, opts); err != nil {
				t.Fatalf("retry: %v", err)
			}
			xl.getDisks = orig
			fi, _, _, err := xl.getObjectFileInfo(ctx, bucket, key, opts, false)
			if err != nil || fi.Erasure.BlockSize != 128<<10 {
				t.Fatalf("persisted block size %d, err=%v", fi.Erasure.BlockSize, err)
			}
			r, err := obj.GetObjectNInfo(ctx, bucket, key, nil, nil, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			b, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(data, b) {
				t.Fatalf("retry bytes=%d err=%v", len(b), err)
			}
		})
	}
}

type partTableDisk struct {
	StorageAPI
	infos []*ObjectPartInfo
}

func (d *partTableDisk) ReadParts(context.Context, string, ...string) ([]*ObjectPartInfo, error) {
	return d.infos, nil
}

func TestMinigoPartVotes(t *testing.T) {
	disk := func(tag, failure string) StorageAPI {
		return &partTableDisk{infos: []*ObjectPartInfo{{Number: 1, ETag: tag, Error: failure}}}
	}
	for _, tc := range []struct {
		disks []StorageAPI
		q     int
		want  error
	}{
		{[]StorageAPI{disk("", errFileNotFound.Error())}, 1, InvalidPart{PartNumber: 1}},
		{[]StorageAPI{disk("", errFaultyDisk.Error())}, 1, errFaultyDisk},
		{[]StorageAPI{disk("", context.Canceled.Error())}, 1, context.Canceled},
		{[]StorageAPI{disk("", errFileCorrupt.Error())}, 1, errFileCorrupt},
		{[]StorageAPI{disk("a", ""), disk("b", "")}, 1, errErasureReadQuorum},
		{[]StorageAPI{disk("a", ""), disk("b", ""), disk("a", "")}, 2, nil},
	} {
		v, err := readParts(t.Context(), tc.disks, "bucket", []string{"obj/part.1.meta"}, []int{1}, tc.q)
		if !errors.Is(err, tc.want) || err == nil && v[0].ETag != "a" {
			t.Errorf("want %v got %v (%v)", tc.want, err, v)
		}
	}
}

func BenchmarkMinigoPartTable(b *testing.B) {
	for _, n := range []int{10, 100, 500, 1000, 2000} {
		d := &partTableDisk{}
		names := make([]string, n)
		nums := make([]int, n)
		for i := 0; i < n; i++ {
			d.infos = append(d.infos, &ObjectPartInfo{Number: i + 1, ETag: "etag"})
			names[i] = fmt.Sprintf("obj/part.%d.meta", i+1)
			nums[i] = i + 1
		}
		b.Run(fmt.Sprintf("parts=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for j := 0; j < b.N; j++ {
				infos, err := readParts(context.Background(), []StorageAPI{d}, "bucket", names, nums, 1)
				if err != nil || len(infos) != n || infos[n-1].ETag != "etag" {
					b.Fatal(err)
				}
			}
		})
	}
}
