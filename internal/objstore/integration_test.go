package objstore

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestAgainstRealServer runs against an S3-compatible server when
// OBJSTORE_TEST_ENDPOINT is set, e.g. with RustFS:
//
//	docker run --rm -p 19000:9000 -e RUSTFS_ACCESS_KEY=testkey -e RUSTFS_SECRET_KEY=testsecret0123 rustfs/rustfs
//	OBJSTORE_TEST_ENDPOINT=http://localhost:19000 OBJSTORE_TEST_ACCESS_KEY=testkey \
//	  OBJSTORE_TEST_SECRET_KEY=testsecret0123 go test ./internal/objstore -run Real
//
// It creates the bucket "objstore-test" if needed.
func TestAgainstRealServer(t *testing.T) {
	endpoint := os.Getenv("OBJSTORE_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("OBJSTORE_TEST_ENDPOINT not set")
	}
	c := &Client{
		Endpoint:  endpoint,
		Bucket:    "objstore-test",
		AccessKey: os.Getenv("OBJSTORE_TEST_ACCESS_KEY"),
		SecretKey: os.Getenv("OBJSTORE_TEST_SECRET_KEY"),
		Region:    envOr("OBJSTORE_TEST_REGION", "us-east-1"),
		HTTP:      &http.Client{Timeout: 30 * time.Second},
	}
	ctx := context.Background()

	// Create the bucket (ignoring "already exists").
	u, _ := c.objectURL("")
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), nil)
	c.sign(req, emptySHA256)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeResponse(resp, nil); err != nil {
		if e, ok := err.(*Error); !ok || e.Status != http.StatusConflict {
			t.Fatalf("create bucket: %v", err)
		}
	}

	keys := []string{"main1/css/a b+c.1234abcd.css", "main1/x.00000000.js", "rsc/main1/1.zip"}
	for i, key := range keys {
		body := bytes.Repeat([]byte{byte('a' + i)}, 1000+i)
		if err := c.Put(ctx, key, bytes.NewReader(body), int64(len(body)), PutOptions{
			ContentType: "text/css; charset=utf-8", CacheControl: "public, max-age=31536000, immutable",
		}); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	got, err := c.List(ctx, "main1/")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("list = %v", got)
	}
	for _, k := range keys[:2] {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %s in %v", k, got)
		}
	}

	// Read one back to check the stored headers.
	u, _ = c.objectURL(keys[0])
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	c.sign(req, emptySHA256)
	resp, err = c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || len(b) != 1000 {
		t.Fatalf("get = %d, %d bytes", resp.StatusCode, len(b))
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/css; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}

	// A wrong secret must be rejected, proving signatures are checked.
	bad := *c
	bad.SecretKey = "wrong"
	if _, err := bad.List(ctx, ""); err == nil {
		t.Error("list with a wrong secret succeeded")
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
