// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"fmt"
	"strconv"
	"strings"
)

// This immutable startup policy is applied only at PUT and multipart initiation.
// Reads, repairs and in-progress uploads always use the stored erasure geometry.
type objectBlockPolicy struct {
	size    int64
	buckets map[string]struct{}
}

var newObjectBlocks objectBlockPolicy

func parseObjectBlocks(size, buckets string) (objectBlockPolicy, error) {
	var p objectBlockPolicy
	if size == "" && buckets == "" {
		return p, nil
	}
	kib, err := strconv.Atoi(size)
	if err != nil || (kib != 64 && kib != 128 && kib != 256 && kib != 512 && kib != 1024) {
		return p, fmt.Errorf("MINIGO_BLOCK_SIZE_KIB must be 64, 128, 256, 512 or 1024")
	}
	p.size = int64(kib) << 10
	if buckets != "" {
		p.buckets = make(map[string]struct{})
		for name := range strings.SplitSeq(buckets, ",") {
			name = strings.TrimSpace(name)
			if !IsValidBucketName(name) || isMinioMetaBucketName(name) {
				return objectBlockPolicy{}, fmt.Errorf("invalid bucket in MINIGO_BLOCK_SIZE_BUCKETS")
			}
			p.buckets[name] = struct{}{}
		}
	}
	return p, nil
}

func (p objectBlockPolicy) forBucket(bucket string) int64 {
	if p.size == 0 || isMinioMetaBucketName(bucket) {
		return blockSizeV2
	}
	if _, ok := p.buckets[bucket]; len(p.buckets) > 0 && !ok {
		return blockSizeV2
	}
	return p.size
}
