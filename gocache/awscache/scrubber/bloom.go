// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package scrubber

import (
	"crypto/rand"

	"github.com/bits-and-blooms/bloom/v3"
)

// blobFilter is a Bloom filter of the blobs that actions refer to. A false
// positive keeps a blob that no action refers to. It has no false negatives,
// which would delete blobs that actions refer to.
//
// It XORs each blob with a random salt, so each run's filter has different
// false positives, and a blob that one run keeps by mistake is probably
// deleted by the next. It isn't safe for concurrent use.
type blobFilter struct {
	*bloom.BloomFilter
	salt blobSHA
}

// newBlobFilter returns a filter of m bits with k hashes.
func newBlobFilter(m, k uint) *blobFilter {
	f := &blobFilter{BloomFilter: bloom.New(m, k)}
	rand.Read(f.salt[:])
	return f
}

func (f *blobFilter) add(sha blobSHA) {
	k := f.key(sha)
	f.Add(k[:])
}

func (f *blobFilter) has(sha blobSHA) bool {
	k := f.key(sha)
	return f.Test(k[:])
}

func (f *blobFilter) key(sha blobSHA) blobSHA {
	for i := range sha {
		sha[i] ^= f.salt[i]
	}
	return sha
}
