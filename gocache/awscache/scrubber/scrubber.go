// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package scrubber deletes the S3 blobs of an [awscache.Cache] that no action
// references. DynamoDB TTL expires actions that are not used, but awscache
// doesn't delete blobs. Without a scrubber, the bucket grows unbounded.
//
// [Run] gets the full set of all blobs by reading the latest S3 inventory
// report, and the full set of referenced blobs by scanning the DynamoDB table.
// It then deletes all blobs older than [Config.MinAge] that aren't referenced
// by any actions.
//
// To limit its memory, a run keeps the set of referenced blobs in a Bloom
// filter, sized to hold [Config.FilterCapacity] different blobs with a false
// positive rate of at most [Config.FilterFalsePositiveRate]. With more blobs,
// the rate grows. A false positive keeps a blob that no action refers to. Each run's filter has different false positives, so
// the next run probably deletes the blob.
//
// [Config.MinAge] assumes that even if a recently touched blob is dangling due
// to edge cases like partially failed writes or an inconsistent snapshot of S3
// vs DynamoDB, it's more likely to be referenced again than older blobs so
// we don't delete recent blobs. However, an action write that references a
// dangling blob can arrive at any time, so we can't guarantee race-free blob
// deletion. Clients that find a dangling action during a GET will mark it for
// replacement on the next PUT.
package scrubber

import (
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/bits-and-blooms/bloom/v3"
	"github.com/tailscale/tb/gocache/awscache"
	"golang.org/x/sync/errgroup"
	"tailscale.com/types/logger"
)

const (
	// scanSegments is the number of parallel segments of the DynamoDB table
	// scan. It is low, so that the scan does not use much of the table's
	// throughput, which the CI hosts share.
	scanSegments = 4

	// deleteBatch is the number of blobs in one DeleteObjects, which is
	// the maximum that S3 permits.
	deleteBatch = 1000

	// deleteWorkers is the maximum number of DeleteObjects in progress.
	deleteWorkers = 16

	// reportDirLayout is the layout of the names of the directories of
	// S3 Inventory reports, such as "2026-12-15T01-00Z".
	reportDirLayout = "2006-01-02T15-04Z"
)

const (
	// defaultFilterCapacity and defaultFilterFalsePositiveRate are the
	// defaults of the Config fields of the same names. They make a filter
	// of about 114 MiB.
	defaultFilterCapacity          = 100_000_000
	defaultFilterFalsePositiveRate = 0.01

	// maxFilterBytes is the largest filter that a run makes, so that a bad
	// Config can't use all the memory.
	maxFilterBytes = 4 << 30
)

// ErrNoNewReport is the error from [Run] when the latest S3 Inventory report
// is not newer than [Config.LastReport].
var ErrNoNewReport = errors.New("scrubber: no new inventory report")

// Config configures a [Run].
type Config struct {
	AWS aws.Config // AWS is the AWS config for the DynamoDB and S3 clients.

	Table      string // Table is the DynamoDB table for the cache. It must match the [awscache.Config] of the cache's clients.
	Bucket     string // Bucket is the S3 bucket for the cache and inventory. It must match the [awscache.Config] of the cache's clients.
	BlobPrefix string // BlobPrefix is the prefix of the blob keys in the bucket. It must match the [awscache.Config] of the cache's clients.

	// InventoryPrefix is the prefix under which inventory reports are stored
	// in Bucket, ending in "/". It holds one directory for each report, named
	// by date. The reports must be in CSV and have Size and LastModifiedDate
	// fields. For example, set to "inventory/<bucket>/<inventory name>/" for
	// an inventory configuration whose destination prefix is "inventory".
	InventoryPrefix string

	// LastReport is the time of the report of the previous run. If the latest
	// report is not newer, Run does nothing and returns [ErrNoNewReport].
	LastReport time.Time

	// MinAge is the minimum modified age of a blob that a run deletes, at the
	// time of the report.
	MinAge time.Duration

	// Delete makes the run delete blobs. If it is false, the run only
	// counts the blobs that it would delete.
	Delete bool

	// FilterCapacity is the maximum number of blob references the run's Bloom
	// filter can find in the DynamoDB table before its false positive rate will
	// rise above the configured rate. When exceeded, a higher proportion of
	// unreferenced blobs will remain unevicted. It defaults to 100M blobs, which
	// requires about 114MiB at the default 1% false positive rate.
	FilterCapacity int64

	// FilterFalsePositiveRate sets the acceptable proportion of unreferenced
	// blobs that can remain unevicted after a full run as a fraction between
	// 0 and 1. The Bloom filter used to track referenced blobs needs about 1.2
	// bytes per blob at the default 1% (0.01), and 1.8 bytes per blob at 0.1%
	// (0.001).
	FilterFalsePositiveRate float64

	// Metrics are the metrics that the run records to. If nil, the run
	// records to metrics of its own.
	Metrics *Metrics

	// Logf is the logger. The default is log.Printf.
	Logf logger.Logf
}

// BlobStats contains count and byte stats for a specific grouping of blobs.
type BlobStats struct {
	Count int64 // Count is the number of blobs.
	Bytes int64 // Bytes is the total number of stored bytes for the blobs.
}

func (b BlobStats) String() string {
	return fmt.Sprintf("%d blobs (%d bytes)", b.Count, b.Bytes)
}

// Stats are the results of a [Run].
type Stats struct {
	Report time.Time // the time that S3 made the inventory report

	Actions     int64 // number of actions in the DynamoDB table
	BlobActions int64 // number of actions that refer to blobs
	Referenced  int64 // estimated number of different blobs that the actions refer to, from the Bloom filter

	Blobs        BlobStats // blobs in the S3 inventory report
	Unreferenced BlobStats // blobs in the S3 inventory report that are older than MinAge and no action refers to, less the Bloom filter's false positives
	Deleted      BlobStats // blobs that the run deleted; zero if [Config.Delete] is false
}

// Run does one complete scrub for the cache in cfg.
func Run(ctx context.Context, cfg Config) (Stats, error) {
	switch {
	case cfg.Table == "" || cfg.Bucket == "" || cfg.InventoryPrefix == "":
		return Stats{}, errors.New("scrubber: Table, Bucket, and InventoryPrefix must be set")
	case cfg.MinAge <= 0:
		return Stats{}, errors.New("scrubber: MinAge must be positive")
	case cfg.FilterCapacity < 0:
		return Stats{}, errors.New("scrubber: FilterCapacity must not be negative")
	case cfg.FilterFalsePositiveRate < 0 || cfg.FilterFalsePositiveRate >= 1:
		return Stats{}, errors.New("scrubber: FilterFalsePositiveRate must be from 0 to 1")
	}
	if cfg.FilterCapacity == 0 {
		cfg.FilterCapacity = defaultFilterCapacity
	}
	if cfg.FilterFalsePositiveRate == 0 {
		cfg.FilterFalsePositiveRate = defaultFilterFalsePositiveRate
	}
	m, k := bloom.EstimateParameters(uint(cfg.FilterCapacity), cfg.FilterFalsePositiveRate)
	if m/8 > maxFilterBytes {
		return Stats{}, fmt.Errorf("scrubber: a filter for %d blobs at a false positive rate of %v needs %d bytes, more than %d",
			cfg.FilterCapacity, cfg.FilterFalsePositiveRate, m/8, maxFilterBytes)
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics()
	}
	ddb := dynamodb.NewFromConfig(cfg.AWS)
	s3c := s3.NewFromConfig(cfg.AWS)

	runStart := time.Now()
	var st Stats
	report, err := latestReportManifest(ctx, cfg, s3c)
	if err != nil {
		return st, err
	}
	st.Report = report.created
	if !report.created.After(cfg.LastReport) {
		return st, ErrNoNewReport
	}
	cfg.Logf("scrubber: using the inventory report of %v, in %d files", report.created.UTC(), len(report.Files))

	refs := newBlobFilter(m, k)
	cfg.Metrics.filterCapacity.Set(float64(cfg.FilterCapacity))
	start := time.Now()
	if err := scanTable(ctx, cfg, ddb, refs, &st); err != nil {
		return st, err
	}
	d := cfg.Metrics.observePhase("scan", start)
	st.Referenced = int64(refs.ApproximatedSize())
	cfg.Logf("scrubber: scanned %d actions in %v; %d refer to blobs, about %d different ones",
		st.Actions, d.Round(time.Second), st.BlobActions, st.Referenced)
	if st.Referenced > cfg.FilterCapacity {
		// Continue: the run is still safe, but deletes fewer blobs.
		cfg.Logf("scrubber: actions refer to about %d different blobs, more than the FilterCapacity of %d; the run keeps more than %.2f%% of unreferenced blobs",
			st.Referenced, cfg.FilterCapacity, 100*cfg.FilterFalsePositiveRate)
	}
	if cfg.Delete && st.BlobActions == 0 {
		// Probably the wrong table. Don't delete every blob.
		cfg.Logf("scrubber: no actions in table %s refer to blobs; counting the unreferenced blobs, but not deleting them", cfg.Table)
		cfg.Delete = false
	}

	start = time.Now()
	err = deleteUnreferencedBlobs(ctx, cfg, s3c, report, refs, &st)
	if err != nil {
		return st, err
	}
	d = cfg.Metrics.observePhase("sweep", start)
	cfg.Metrics.reportBlobs.Set(float64(st.Blobs.Count))
	cfg.Logf("scrubber: swept %s in the report in %v; %s are unreferenced and older than %v; deleted %s",
		st.Blobs, d.Round(time.Second), st.Unreferenced, cfg.MinAge, st.Deleted)
	d = cfg.Metrics.observePhase("run", runStart)
	cfg.Logf("scrubber: done in %v", d.Round(time.Second))
	return st, nil
}

// blobSHA is the SHA-256 of the uncompressed content of a blob.
type blobSHA [32]byte

// manifest is the manifest.json of an S3 Inventory report.
type manifest struct {
	SourceBucket      string `json:"sourceBucket"`
	CreationTimestamp string `json:"creationTimestamp"` // Unix milliseconds
	FileFormat        string `json:"fileFormat"`
	FileSchema        string `json:"fileSchema"` // such as "Bucket, Key, Size"
	Files             []struct {
		Key string `json:"key"`
	} `json:"files"`

	created time.Time // from CreationTimestamp
	cols    reportCols
}

// latestReportManifest returns the manifest of the latest complete inventory report.
func latestReportManifest(ctx context.Context, cfg Config, c *s3.Client) (*manifest, error) {
	var dirs []string
	p := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{
		Bucket:    &cfg.Bucket,
		Prefix:    &cfg.InventoryPrefix,
		Delimiter: aws.String("/"),
	})
	for p.HasMorePages() {
		start := time.Now()
		page, err := p.NextPage(ctx)
		cfg.Metrics.observeOp("s3", "ListObjectsV2", err, start)
		if err != nil {
			return nil, fmt.Errorf("listing inventory reports: %w", err)
		}
		for _, cp := range page.CommonPrefixes {
			dir := aws.ToString(cp.Prefix)
			name := strings.TrimSuffix(strings.TrimPrefix(dir, cfg.InventoryPrefix), "/")
			// The other directories are "data" and "hive".
			if _, err := time.Parse(reportDirLayout, name); err == nil {
				dirs = append(dirs, dir)
			}
		}
	}
	// The names sort by time. S3 writes manifest.json after the data
	// files, so a report without one is not complete yet.
	slices.Sort(dirs)
	for _, dir := range slices.Backward(dirs) {
		m, err := getManifest(ctx, cfg, c, dir+"manifest.json")
		if errors.Is(err, errNotFound) {
			continue
		}
		return m, err
	}
	return nil, fmt.Errorf("no inventory reports in s3://%s/%s", cfg.Bucket, cfg.InventoryPrefix)
}

var errNotFound = errors.New("not found")

func getManifest(ctx context.Context, cfg Config, c *s3.Client, key string) (*manifest, error) {
	start := time.Now()
	out, err := c.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &cfg.Bucket,
		Key:    &key,
	})
	cfg.Metrics.observeOp("s3", "GetObject", err, start)
	if err != nil {
		if _, ok := errors.AsType[*s3types.NoSuchKey](err); ok {
			return nil, errNotFound
		}
		return nil, fmt.Errorf("getting s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	defer out.Body.Close()
	m := new(manifest)
	if err := json.NewDecoder(out.Body).Decode(m); err != nil {
		return nil, fmt.Errorf("decoding s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	if m.SourceBucket != cfg.Bucket || m.FileFormat != "CSV" {
		return nil, fmt.Errorf("s3://%s/%s is a %q report of bucket %q; want a CSV report of %q",
			cfg.Bucket, key, m.FileFormat, m.SourceBucket, cfg.Bucket)
	}
	if m.cols, err = parseFileSchema(m.FileSchema); err != nil {
		return nil, fmt.Errorf("s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	ms, err := strconv.ParseInt(m.CreationTimestamp, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("s3://%s/%s: bad creationTimestamp %q", cfg.Bucket, key, m.CreationTimestamp)
	}
	m.created = time.UnixMilli(ms)
	return m, nil
}

// scanTable scans the whole table, and adds the blobs that its actions refer
// to to refs, and the number of actions to st. It adds the blobs of actions
// that have expired but that DynamoDB has not deleted yet too.
func scanTable(ctx context.Context, cfg Config, ddb *dynamodb.Client, refs *blobFilter, st *Stats) error {
	var mu sync.Mutex // for refs and st
	g, ctx := errgroup.WithContext(ctx)
	for seg := range int32(scanSegments) {
		g.Go(func() error {
			var actions, blobActions int64
			defer func() {
				mu.Lock()
				defer mu.Unlock()
				st.Actions += actions
				st.BlobActions += blobActions
			}()
			p := dynamodb.NewScanPaginator(ddb, &dynamodb.ScanInput{
				TableName:                &cfg.Table,
				Segment:                  aws.Int32(seg),
				TotalSegments:            aws.Int32(scanSegments),
				ProjectionExpression:     aws.String("#h"),
				ExpressionAttributeNames: map[string]string{"#h": awscache.AttrSHA256},
				ReturnConsumedCapacity:   ddbtypes.ReturnConsumedCapacityTotal,
			})
			for p.HasMorePages() {
				start := time.Now()
				page, err := p.NextPage(ctx)
				cfg.Metrics.observeOp("dynamodb", "Scan", err, start)
				if err != nil {
					return fmt.Errorf("scanning table %s: %w", cfg.Table, err)
				}
				cfg.Metrics.actions.Add(float64(len(page.Items)))
				if cc := page.ConsumedCapacity; cc != nil {
					cfg.Metrics.readUnits.Add(aws.ToFloat64(cc.CapacityUnits))
				}
				actions += int64(len(page.Items))
				for _, it := range page.Items {
					// Actions of inline objects have no blob.
					v, _ := it[awscache.AttrSHA256].(*ddbtypes.AttributeValueMemberS)
					if v == nil {
						continue
					}
					sha, ok := parseSHA256(v.Value)
					if !ok {
						continue
					}
					blobActions++
					mu.Lock()
					refs.add(sha)
					mu.Unlock()
				}
			}
			return nil
		})
	}
	return g.Wait()
}

// inventoryRow is the part of a row of an S3 Inventory report that a run
// uses for a blob.
type inventoryRow struct {
	Key          string
	SHA256       blobSHA // parsed from Key
	Size         int64
	LastModified time.Time
}

// reportCols are the indexes of the columns that a run uses in the CSV files
// of a report, and the number of columns.
type reportCols struct {
	key, size, lastModified int
	n                       int
}

// parseFileSchema parses the fileSchema of the manifest of a CSV report,
// such as "Bucket, Key, Size, LastModifiedDate". It is the list of the
// columns of the CSV files, which have no header row.
func parseFileSchema(s string) (reportCols, error) {
	cols := reportCols{
		key:          -1,
		size:         -1,
		lastModified: -1,
	}
	names := strings.Split(s, ",")
	for i, name := range names {
		switch strings.TrimSpace(name) {
		case "Key":
			cols.key = i
		case "Size":
			cols.size = i
		case "LastModifiedDate":
			cols.lastModified = i
		}
	}
	cols.n = len(names)
	if cols.key < 0 || cols.size < 0 || cols.lastModified < 0 {
		return cols, fmt.Errorf("fileSchema %q does not have Key, Size, and LastModifiedDate", s)
	}
	return cols, nil
}

// deleteUnreferencedBlobs reads the blobs in the S3 inventory report m, and
// deletes the blobs that are not in refs and that are older than cfg.MinAge at
// the time of the report, if cfg.Delete is true. It adds the counts of the
// blobs to st.
func deleteUnreferencedBlobs(ctx context.Context, cfg Config, s3c *s3.Client, m *manifest, refs *blobFilter, st *Stats) error {
	cutoff := m.created.Add(-cfg.MinAge)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(deleteWorkers)

	var (
		mu                    sync.Mutex
		deleted, deletedBytes int64
		batch                 []s3types.ObjectIdentifier
		batchBytes            int64
	)
	flush := func() {
		del, delBytes := batch, batchBytes
		batch, batchBytes = nil, 0
		if !cfg.Delete || len(del) == 0 {
			return
		}
		g.Go(func() error {
			if err := deleteBlobs(ctx, cfg, s3c, del); err != nil {
				return err
			}
			cfg.Metrics.deletedBlobs.Add(float64(len(del)))
			cfg.Metrics.deletedBytes.Add(float64(delBytes))
			mu.Lock()
			defer mu.Unlock()
			deleted += int64(len(del))
			deletedBytes += delBytes
			return nil
		})
	}
	visit := func(r inventoryRow) {
		st.Blobs.Count++
		st.Blobs.Bytes += r.Size
		if refs.has(r.SHA256) || !r.LastModified.Before(cutoff) {
			return
		}
		st.Unreferenced.Count++
		st.Unreferenced.Bytes += r.Size
		batch = append(batch, s3types.ObjectIdentifier{Key: aws.String(r.Key)})
		batchBytes += r.Size
		if len(batch) == deleteBatch {
			flush()
		}
	}

	var err error
	for _, f := range m.Files {
		if err = readReportFile(ctx, cfg, s3c, m.cols, f.Key, visit); err != nil {
			break
		}
	}
	if err == nil {
		flush()
	}
	if werr := g.Wait(); err == nil {
		err = werr
	}
	st.Deleted.Count, st.Deleted.Bytes = deleted, deletedBytes
	return err
}

// readReportFile calls fn for each blob in the gzipped CSV file of an
// inventory report at key.
func readReportFile(ctx context.Context, cfg Config, s3c *s3.Client, cols reportCols, key string, fn func(inventoryRow)) error {
	start := time.Now()
	out, err := s3c.GetObject(ctx, &s3.GetObjectInput{
		Bucket:       &cfg.Bucket,
		Key:          &key,
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	cfg.Metrics.observeOp("s3", "GetObject", err, start)
	if err != nil {
		return fmt.Errorf("getting s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	defer out.Body.Close()
	zr, err := gzip.NewReader(out.Body)
	if err != nil {
		return fmt.Errorf("reading s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	cr := csv.NewReader(zr)
	cr.FieldsPerRecord = cols.n
	cr.ReuseRecord = true
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading s3://%s/%s: %w", cfg.Bucket, key, err)
		}
		row, ok, err := parseRow(rec, cols, cfg.BlobPrefix)
		if err != nil {
			line, _ := cr.FieldPos(0)
			return fmt.Errorf("s3://%s/%s:%d: %w", cfg.Bucket, key, line, err)
		}
		if ok {
			fn(row)
		}
	}
	// Read to the end of the body, so that the SDK validates the checksum.
	if _, err := io.Copy(io.Discard, out.Body); err != nil {
		return fmt.Errorf("reading s3://%s/%s: %w", cfg.Bucket, key, err)
	}
	return nil
}

// parseRow parses the CSV record rec of an inventory report. It returns
// false, without an error, if the row isn't a blob under blobPrefix. The
// report lists every object in the bucket, so it doesn't check the other
// columns of such rows, and they can't make a run fail.
func parseRow(rec []string, cols reportCols, blobPrefix string) (_ inventoryRow, ok bool, _ error) {
	var row inventoryRow
	// Keys are URL-encoded in CSV reports. A blob key has only characters
	// that decode to themselves, so a key that doesn't decode isn't a blob.
	key, err := url.QueryUnescape(rec[cols.key])
	if err != nil {
		return row, false, nil
	}
	hexSHA, ok := awscache.ParseBlobKey(blobPrefix, key)
	if !ok {
		return row, false, nil
	}
	if row.SHA256, ok = parseSHA256(hexSHA); !ok {
		return row, false, nil
	}
	row.Key = key
	if row.Size, err = strconv.ParseInt(rec[cols.size], 10, 64); err != nil {
		return row, false, fmt.Errorf("blob %s: bad size %q", key, rec[cols.size])
	}
	// Such as "2026-12-15T01:23:45.000Z".
	if row.LastModified, err = time.Parse(time.RFC3339, rec[cols.lastModified]); err != nil {
		return row, false, fmt.Errorf("blob %s: bad last modified date %q", key, rec[cols.lastModified])
	}
	return row, true, nil
}

// deleteBlobs deletes the blobs del, at most [deleteBatch] of them.
func deleteBlobs(ctx context.Context, cfg Config, c *s3.Client, del []s3types.ObjectIdentifier) error {
	start := time.Now()
	out, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: &cfg.Bucket,
		Delete: &s3types.Delete{
			Objects: del,
			Quiet:   aws.Bool(true),
		},
	})
	cfg.Metrics.observeOp("s3", "DeleteObjects", err, start)
	if err != nil {
		return fmt.Errorf("deleting blobs in s3://%s: %w", cfg.Bucket, err)
	}
	if len(out.Errors) > 0 {
		e := out.Errors[0]
		return fmt.Errorf("deleting %d of %d blobs in s3://%s failed; first: %s: %s %s",
			len(out.Errors), len(del), cfg.Bucket,
			aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message))
	}
	return nil
}

// parseSHA256 parses the lowercase SHA-256 hex s.
func parseSHA256(s string) (sha blobSHA, ok bool) {
	if len(s) != 64 || strings.ToLower(s) != s {
		return sha, false
	}
	if _, err := hex.Decode(sha[:], []byte(s)); err != nil {
		return sha, false
	}
	return sha, true
}
