// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package scrubber

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tailscale/tb/gocache/awscache"
)

// TestRealAWS runs the scrubber against a real DynamoDB table and S3 bucket,
// named by $AWSCACHE_TEST_TABLE and $AWSCACHE_TEST_BUCKET, with credentials
// and region from the environment as usual. It's skipped without them.
//
// It touches only the objects under a prefix of its own, so that it can share
// the table and the bucket with other tests.
func TestRealAWS(t *testing.T) {
	table, bucket := os.Getenv("AWSCACHE_TEST_TABLE"), os.Getenv("AWSCACHE_TEST_BUCKET")
	if table == "" || bucket == "" {
		t.Skip("AWSCACHE_TEST_TABLE and AWSCACHE_TEST_BUCKET not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s3c := s3.NewFromConfig(awsCfg)

	id := rand.Text()
	root := "scrubber-test/" + id + "/"
	prefix := root + "blobs/"
	invPrefix := root + "inventory/"
	t.Cleanup(func() { deleteAll(t, s3c, bucket, root) })

	put := func(key string, body []byte) {
		t.Helper()
		if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &bucket,
			Key:    &key,
			Body:   bytes.NewReader(body),
		}); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(key string) bool {
		t.Helper()
		_, err := s3c.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: &bucket,
			Key:    &key,
		})
		if _, ok := errors.AsType[*s3types.NotFound](err); ok {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	}

	// A blob that an action refers to, which awscache writes.
	c, err := awscache.New(ctx, awscache.Config{
		Region:     os.Getenv("AWS_REGION"),
		Table:      table,
		Bucket:     bucket,
		BlobPrefix: prefix,
		Logf:       t.Logf,
		Retention:  2 * 24 * time.Hour, // let test actions expire soon
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	ns := awscache.Namespace("scrubber-test")
	data := make([]byte, 4096) // too large to be inline
	rand.Read(data)
	actionID := make([]byte, 32)
	rand.Read(actionID)
	g := awscache.Grant{
		CanWrite:       true,
		WriteNamespace: ns,
	}
	if err := c.Put(ctx, g, hex.EncodeToString(actionID), "abcd", int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	refKey := testBlobKey(prefix, hex.EncodeToString(sum[:]))
	if !exists(refKey) {
		t.Fatalf("awscache did not write %s", refKey)
	}

	// Blobs that no action refers to.
	oldKey := testBlobKey(prefix, testSHA(id+"old"))
	newKey := testBlobKey(prefix, testSHA(id+"new"))
	put(oldKey, []byte("old"))
	put(newKey, []byte("new"))

	// The report says that the blobs are older than they are, except
	// newKey. It also has blobs that are not in the bucket, as an earlier
	// run deleted them after S3 made the report. There are enough of them
	// for more than one DeleteObjects.
	const nGone = 1500
	created := time.UnixMilli(time.Now().UnixMilli())
	old := created.Add(-48 * time.Hour)
	rows := []reportRow{
		{bucket, refKey, 10, old},
		{bucket, oldKey, 100, old},
		{bucket, newKey, 1000, created.Add(-time.Hour)},
		// Not a blob.
		{bucket, prefix + "x", 1, old},
	}
	for i := range nGone {
		rows = append(rows, reportRow{bucket, testBlobKey(prefix, testSHA(id+"gone"+strconv.Itoa(i))), 1, old})
	}
	putReport(t, put, invPrefix+"2026-12-15T01-00Z/", bucket, created, rows)
	// An older report, and a newer one that S3 has not finished.
	putReport(t, put, invPrefix+"2026-12-14T01-00Z/", bucket, created.Add(-24*time.Hour), rows[:1])
	putReport(t, put, invPrefix+"2026-12-16T01-00Z/", bucket, created.Add(24*time.Hour), nil)

	cfg := Config{
		AWS:             awsCfg,
		Table:           table,
		Bucket:          bucket,
		BlobPrefix:      prefix,
		InventoryPrefix: invPrefix,
		MinAge:          24 * time.Hour,
		Logf:            t.Logf,
		Metrics:         NewMetrics(),
		FilterCapacity:  100_000,
	}
	check := func(got, want Stats) {
		t.Helper()
		// Other tests share the table.
		if got.Actions < 1 || got.BlobActions < 1 || got.Referenced < 1 {
			t.Errorf("Actions, BlobActions, Referenced = %d, %d, %d; want at least 1", got.Actions, got.BlobActions, got.Referenced)
		}
		want.Actions, want.BlobActions, want.Referenced = got.Actions, got.BlobActions, got.Referenced
		if !got.Report.Equal(want.Report) {
			t.Errorf("Report = %v; want %v", got.Report, want.Report)
		}
		want.Report = got.Report
		if got != want {
			t.Errorf("Stats = %+v; want %+v", got, want)
		}
	}
	want := Stats{
		Report: created,
		Blobs: BlobStats{
			Count: 3 + nGone,
			Bytes: 1110 + nGone,
		},
		Unreferenced: BlobStats{
			Count: 1 + nGone,
			Bytes: 100 + nGone,
		},
	}

	// Without Delete, a run deletes nothing.
	st, err := Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	check(st, want)
	if !exists(oldKey) {
		t.Errorf("%s deleted without Delete", oldKey)
	}

	cfg.Delete = true
	want.Deleted = want.Unreferenced
	st, err = Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	check(st, want)
	if exists(oldKey) {
		t.Errorf("%s not deleted", oldKey)
	}
	for _, k := range []string{refKey, newKey} {
		if !exists(k) {
			t.Errorf("%s deleted", k)
		}
	}
	if got := testutil.ToFloat64(cfg.Metrics.deletedBlobs); got != float64(want.Deleted.Count) {
		t.Errorf("deleted blobs metric = %v; want %v", got, want.Deleted.Count)
	}
	if got := testutil.ToFloat64(cfg.Metrics.filterCapacity); got != 100_000 {
		t.Errorf("filter capacity metric = %v; want 100000", got)
	}
	if got := testutil.ToFloat64(cfg.Metrics.reportBlobs); got != float64(want.Blobs.Count) {
		t.Errorf("report blobs metric = %v; want %v", got, want.Blobs.Count)
	}

	// A run does nothing until there is a new report.
	cfg.LastReport = st.Report
	if _, err := Run(ctx, cfg); !errors.Is(err, ErrNoNewReport) {
		t.Errorf("Run with LastReport = %v; want ErrNoNewReport", err)
	}
}

// reportRow is a row of an S3 Inventory report with the Size and
// LastModifiedDate fields.
type reportRow struct {
	Bucket       string
	Key          string
	Size         int64
	LastModified time.Time
}

// putReport writes, with put, an S3 Inventory report of bucket in dir, made
// at created, with rows. If rows is nil, it writes only a data file and no
// manifest, as S3 does while it makes a report.
func putReport(t *testing.T, put func(key string, body []byte), dir, bucket string, created time.Time, rows []reportRow) {
	t.Helper()
	var files []map[string]string
	// Two data files, as large reports have more than one.
	for i, part := range [][]reportRow{rows[:len(rows)/2], rows[len(rows)/2:]} {
		key := dir + "data/" + strconv.Itoa(i) + ".csv.gz"
		put(key, reportCSV(t, part))
		files = append(files, map[string]string{"key": key})
	}
	if rows == nil {
		return
	}
	m, err := json.Marshal(map[string]any{
		"sourceBucket":      bucket,
		"creationTimestamp": strconv.FormatInt(created.UnixMilli(), 10),
		"fileFormat":        "CSV",
		"fileSchema":        testFileSchema,
		"files":             files,
	})
	if err != nil {
		t.Fatal(err)
	}
	put(dir+"manifest.json", m)
}

// testFileSchema is the fileSchema of the manifest of an S3 Inventory report
// in CSV format with the Size and LastModifiedDate fields.
const testFileSchema = "Bucket, Key, Size, LastModifiedDate"

// reportCSV returns rows as a gzipped CSV file of an S3 Inventory report with
// the schema testFileSchema.
func reportCSV(t *testing.T, rows []reportRow) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	w := csv.NewWriter(zw)
	for _, r := range rows {
		w.Write([]string{
			r.Bucket,
			url.QueryEscape(r.Key),
			strconv.FormatInt(r.Size, 10),
			r.LastModified.UTC().Format("2006-01-02T15:04:05.000Z"),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// deleteAll deletes the objects under prefix in bucket.
func deleteAll(t *testing.T, c *s3.Client, bucket, prefix string) {
	ctx := context.Background()
	p := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{
		Bucket: &bucket,
		Prefix: &prefix,
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Errorf("listing %s: %v", prefix, err)
			return
		}
		var del []s3types.ObjectIdentifier
		for _, o := range page.Contents {
			del = append(del, s3types.ObjectIdentifier{Key: o.Key})
		}
		if len(del) == 0 {
			continue
		}
		if _, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &bucket,
			Delete: &s3types.Delete{
				Objects: del,
				Quiet:   aws.Bool(true),
			},
		}); err != nil {
			t.Errorf("deleting %s: %v", prefix, err)
		}
	}
}

func testSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func testBlobKey(prefix, sha string) string {
	return prefix + sha[:2] + "/" + sha + ".lz4"
}
