// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package scrubber

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"github.com/bits-and-blooms/bloom/v3"
)

func TestParseRow(t *testing.T) {
	cols, err := parseFileSchema(testFileSchema)
	if err != nil {
		t.Fatal(err)
	}
	sha := testSHA("x")
	blob := testBlobKey("v1/", sha)
	const date = "2026-12-15T01:23:45.000Z"

	row, ok, err := parseRow([]string{"b", blob, "10", date}, cols, "v1/")
	if err != nil || !ok {
		t.Fatalf("parseRow(blob) = %v, %v; want ok", ok, err)
	}
	wantTime := time.Date(2026, 12, 15, 1, 23, 45, 0, time.UTC)
	if row.Key != blob || hex.EncodeToString(row.SHA256[:]) != sha || row.Size != 10 || !row.LastModified.Equal(wantTime) {
		t.Errorf("parseRow(blob) = %+v", row)
	}

	// Rows that aren't blobs are skipped, whatever their other columns.
	for _, rec := range [][]string{
		{"b", "v1/inventory/x", "", ""},
		{"b", "v1/%zz", "x", "x"},
		{"b", testBlobKey("v2/", sha), "10", date},
	} {
		if _, ok, err := parseRow(rec, cols, "v1/"); ok || err != nil {
			t.Errorf("parseRow(%q) = %v, %v; want skipped", rec, ok, err)
		}
	}

	// Blobs with bad columns are errors.
	for _, rec := range [][]string{
		{"b", blob, "", date},
		{"b", blob, "10", ""},
	} {
		if _, _, err := parseRow(rec, cols, "v1/"); err == nil {
			t.Errorf("parseRow(%q) succeeded; want error", rec)
		}
	}
}

// TestBlobFilterSalt checks that filters of the same blobs have different
// false positives.
func TestBlobFilterSalt(t *testing.T) {
	const n = 10_000
	m, k := bloom.EstimateParameters(n, 0.01)
	f1, f2 := newBlobFilter(m, k), newBlobFilter(m, k)
	for i := range n {
		sha := testBlobSHA("in" + strconv.Itoa(i))
		f1.add(sha)
		f2.add(sha)
	}
	var fp1, both int
	for i := range 10 * n {
		sha := testBlobSHA("out" + strconv.Itoa(i))
		if f1.has(sha) {
			fp1++
			if f2.has(sha) {
				both++
			}
		}
	}
	// Independent filters share about 1% of their false positives.
	if fp1 == 0 || both > fp1/10 {
		t.Errorf("%d false positives, %d of them in both filters", fp1, both)
	}
}

func testBlobSHA(s string) blobSHA {
	return sha256.Sum256([]byte(s))
}
