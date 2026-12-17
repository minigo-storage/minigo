// Copyright (c) 2026 Minigo contributors.
// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/console/api/operations/object"
	"github.com/minio/console/models"
	mc "github.com/minio/mc/cmd"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/tags"
)

type detailListClient struct {
	MinioClient
	calls int
}

func (c *detailListClient) listObjects(ctx context.Context, bucket string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	ch := make(chan minio.ObjectInfo, 1000)
	ch <- minio.ObjectInfo{Key: "file", VersionID: "v1", IsLatest: true}
	for i := 1; i < 1000; i++ {
		ch <- minio.ObjectInfo{Key: fmt.Sprintf("file-%04d", i), VersionID: "v2"}
	}
	close(ch)
	return ch
}

func (c *detailListClient) getObjectRetention(context.Context, string, string, string) (*minio.RetentionMode, *time.Time, error) {
	c.calls++
	return nil, nil, nil
}

func (c *detailListClient) getObjectLegalHold(context.Context, string, string, minio.GetObjectLegalHoldOptions) (*minio.LegalHoldStatus, error) {
	c.calls++
	return nil, nil
}

func (c *detailListClient) getObjectTagging(context.Context, string, string, minio.GetObjectTaggingOptions) (*tags.Tags, error) {
	c.calls++
	return tags.MapToObjectTags(map[string]string{})
}

func TestMinigoEnrichOnlyExactKey(t *testing.T) {
	c := &detailListClient{}
	limit := int32(1000)
	res, err := listBucketObjects(ListObjectsOpts{client: c, ctx: t.Context(), bucketName: "test-bucket", prefix: "file", withVersions: true, limit: &limit})
	if len(res) != 1000 || c.calls != 3 || err != nil {
		t.Fatalf("rows=%d extraCalls=%d err=%v", len(res), c.calls, err)
	}
}

func TestMinigoZipCompleteness(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, "<LocationConstraint>us-east-1</LocationConstraint>")
			return
		}
		if r.URL.Path == "/test-bucket/large" {
			w.Header().Set("ETag", "\"900150983cd24fb0d6963f7d28e17f72\"")
			w.Header().Set("Content-Length", "262144")
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			if r.Method == "GET" {
				data := make([]byte, 262144)
				rand.New(rand.NewSource(1)).Read(data)
				w.Write(data)
			}
			return
		}
		if r.URL.Path == "/test-bucket/present" {
			w.Header().Set("ETag", "\"900150983cd24fb0d6963f7d28e17f72\"")
			w.Header().Set("Content-Length", "3")
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			if r.Method == "GET" {
				fmt.Fprint(w, "abc")
			}
			return
		}
		w.WriteHeader(404)
	}))
	defer server.Close()
	t.Setenv(ConsoleMinIOServer, server.URL)
	req := httptest.NewRequest("POST", "http://console.test/", nil)
	p := &models.Principal{STSAccessKeyID: "test-access", STSSecretAccessKey: "test-secret"}
	res, err := getMultipleFilesDownloadResponse(p, object.DownloadMultipleObjectsParams{HTTPRequest: req, BucketName: "test-bucket", ObjectList: []string{"missing", "present"}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	res.WriteResponse(w, nil)

	if w.Code < 400 || w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("missing input returned %d with attachment", w.Code)
	}
	res, err = getMultipleFilesDownloadResponse(p, object.DownloadMultipleObjectsParams{HTTPRequest: req, BucketName: "test-bucket", ObjectList: []string{"present"}})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	res.WriteResponse(w, nil)
	z, e := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if e != nil || len(z.File) != 1 || z.File[0].Name != "present" || z.File[0].UncompressedSize64 != 3 {
		t.Fatalf("wrong archive %v", e)
	}
	t.Run("failure after streaming begins", func(t *testing.T) {
		resp, apiErr := getMultipleFilesDownloadResponse(p, object.DownloadMultipleObjectsParams{HTTPRequest: req, BucketName: "test-bucket", ObjectList: []string{"large", "missing"}})
		if apiErr != nil {
			t.Fatal(apiErr)
		}
		w := httptest.NewRecorder()
		defer func() {
			if v := recover(); v != http.ErrAbortHandler || w.Body.Len() == 0 {
				t.Fatalf("expected aborted stream, got %v after %d bytes", v, w.Body.Len())
			}
			if _, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len())); err == nil {
				t.Fatal("received completed ZIP after read failure")
			}
		}()
		resp.WriteResponse(w, nil)
	})
}

type blockingList struct {
	MinioClient
	done chan struct{}
}

func (c blockingList) listObjects(ctx context.Context, bucket string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	stream := make(chan minio.ObjectInfo)
	go func() {
		defer close(stream)
		defer close(c.done)
		stream <- minio.ObjectInfo{Key: "first"}
		<-ctx.Done()
		// A send already in progress in the SDK must be unblocked.
		stream <- minio.ObjectInfo{Key: "remaining"}
	}()
	return stream
}

func TestMinigoLimitedListDrainsSDK(t *testing.T) {
	c := blockingList{done: make(chan struct{})}
	limit := int32(1)
	rows, err := listBucketObjects(ListObjectsOpts{ctx: t.Context(), client: c, bucketName: "test-bucket", limit: &limit})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	select {
	case <-c.done:
	case <-time.After(time.Second):
		t.Fatal("listing still blocked")
	}
}

type scopeDeleteClient struct {
	MCClient
	fail bool
	seen []string
}

func (c *scopeDeleteClient) list(ctx context.Context, opts mc.ListOptions) <-chan *mc.ClientContent {
	ch := make(chan *mc.ClientContent, 2)
	if c.fail {
		ch <- &mc.ClientContent{Err: probe.NewError(errors.New("listing stopped"))}
	} else {
		for _, key := range []string{"bucket/path/a", "bucket/path/b"} {
			ch <- &mc.ClientContent{URL: *newClientURL(key)}
		}
	}
	close(ch)
	return ch
}

func (c *scopeDeleteClient) remove(ctx context.Context, a, b, d, e bool, in <-chan *mc.ClientContent) <-chan mc.RemoveResult {
	result := make(chan mc.RemoveResult)
	for entry := range in {
		c.seen = append(c.seen, entry.URL.Path+" version="+entry.VersionID)
	}
	close(result)
	return result
}

func TestMinigoDeleteScope(t *testing.T) {
	for _, tc := range []struct {
		version                     string
		recursive, all, older, fail bool
		want                        int
		wantErr                     bool
	}{
		{"v1", true, false, false, false, 0, true}, {"v1", false, true, false, false, 0, true}, {"v1", false, false, true, false, 0, true},
		{"", true, false, false, true, 0, true}, {"", true, false, true, true, 0, true}, {"", true, false, false, false, 2, false}, {"v2", false, false, false, false, 1, false},
	} {
		c := &scopeDeleteClient{fail: tc.fail}
		err := deleteObjects(t.Context(), c, "bucket", "path/", tc.version, tc.recursive, tc.all, tc.older, false)
		if (err != nil) != tc.wantErr || len(c.seen) != tc.want {
			t.Errorf("case %+v removed %v error %v", tc, c.seen, err)
		}
		if tc.want == 1 && !strings.HasSuffix(c.seen[0], "version=v2") {
			t.Fatal(c.seen)
		}
	}
}

func TestMinigoPageCursors(t *testing.T) {
	prefix := "file +"
	for _, versions := range []bool{false, true} {
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("prefix") != prefix || q.Get("max-keys") != "500" {
				t.Errorf("unexpected query: %v", q)
			}
			calls++
			if versions {
				if calls == 1 {
					fmt.Fprint(w, "<ListVersionsResult><EncodingType>url</EncodingType><IsTruncated>true</IsTruncated><NextKeyMarker>file%20%2B</NextKeyMarker><NextVersionIdMarker>id+/</NextVersionIdMarker><DeleteMarker><Key>file%20%2B</Key><VersionId>id+/</VersionId></DeleteMarker></ListVersionsResult>")
				} else {
					if q.Get("key-marker") != prefix || q.Get("version-id-marker") != "id+/" {
						t.Errorf("markers: %v", q)
					}
					fmt.Fprint(w, "<ListVersionsResult><EncodingType>url</EncodingType><Version><Key>file%20%2B</Key><VersionId>null</VersionId></Version><Version><Key>file%20%2B1</Key></Version></ListVersionsResult>")
				}
			} else if calls == 1 {
				fmt.Fprint(w, "<ListBucketResult><EncodingType>url</EncodingType><IsTruncated>true</IsTruncated><NextContinuationToken>abc+/</NextContinuationToken><Contents><Key>file%20%2B</Key></Contents></ListBucketResult>")
			} else {
				if q.Get("continuation-token") != "abc+/" {
					t.Errorf("token: %v", q)
				}
				fmt.Fprint(w, "<ListBucketResult><CommonPrefixes><Prefix>file +/</Prefix></CommonPrefixes></ListBucketResult>")
			}
		}))
		t.Setenv(ConsoleMinIOServer, server.URL)
		p := object.ListObjectsParams{HTTPRequest: httptest.NewRequest("GET", fmt.Sprintf("/?exact=%t", versions), nil), BucketName: "test-bucket", WithVersions: &versions, Prefix: &prefix}
		first, err := fetchObjectPage(p, nil)
		if err != nil || first.Total != 1 || first.Objects[0].Name != prefix || first.Objects[0].IsDeleteMarker != versions || first.Next == "" {
			t.Fatalf("page one %+v %v", first, err)
		}
		p.HTTPRequest.URL.RawQuery += "&cursor=" + first.Next
		second, err := fetchObjectPage(p, nil)
		server.Close()
		if err != nil || second.Total != 1 || second.Next != "" || calls != 2 {
			t.Fatalf("page two %+v %v", second, err)
		}
		if versions && second.Objects[0].VersionID != "null" || !versions && second.Objects[0].Name != "file +/" {
			t.Fatal(second.Objects[0])
		}
	}
}

func TestMinigoTenThousandObjects(t *testing.T) {
	const total = 10000
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.Atoi(q.Get("continuation-token"))
		if start != calls*500 || q.Get("max-keys") != "500" {
			t.Errorf("unexpected page %d: %v", calls, q)
		}
		calls++
		fmt.Fprint(w, "<ListBucketResult>")
		for i := start; i < start+500; i++ {
			fmt.Fprintf(w, "<Contents><Key>k%05d</Key></Contents>", i)
		}
		if start+500 < total {
			fmt.Fprintf(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", start+500)
		}
		fmt.Fprint(w, "</ListBucketResult>")
	}))
	defer server.Close()
	t.Setenv(ConsoleMinIOServer, server.URL)
	cursor := ""
	count := 0
	for {
		page, err := fetchObjectPage(object.ListObjectsParams{HTTPRequest: httptest.NewRequest("GET", "/?cursor="+cursor, nil), BucketName: "test-bucket"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range page.Objects {
			if obj.Name != fmt.Sprintf("k%05d", count) {
				t.Fatalf("unexpected object %d: %s", count, obj.Name)
			}
			count++
		}
		cursor = page.Next
		if cursor == "" {
			break
		}
		if count >= total {
			t.Fatal("unexpected extra page")
		}
	}
	if calls != 20 || count != total {
		t.Fatalf("%d pages, %d objects", calls, count)
	}
}

func TestMinigoZipFormOrigin(t *testing.T) {
	next := zipFormMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Fatal("expected normalized content type")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, origin := range []string{"", "https://example.test", "https://console.test"} {
		r := httptest.NewRequest("POST", "https://console.test/api/v1/buckets/bucket/objects/download-multiple", strings.NewReader("objects=%5B%22a%22%5D"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		next.ServeHTTP(w, r)
		want := http.StatusForbidden
		if origin == "https://console.test" {
			want = http.StatusNoContent
		}
		if w.Code != want {
			t.Errorf("origin %q returned %d, want %d", origin, w.Code, want)
		}
	}
}
