package objstore

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Examples from the AWS Signature Version 4 documentation for S3
// ("Examples: Signature Calculations in AWS Signature Version 4").
func TestSignMatchesAWSExamples(t *testing.T) {
	c := &Client{
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Region:    "us-east-1",
		Now:       func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	cases := []struct {
		name, url, sig, signed string
		header                 map[string]string
	}{
		{
			name:   "GET object",
			url:    "https://examplebucket.s3.amazonaws.com/test.txt",
			header: map[string]string{"Range": "bytes=0-9"},
			signed: "host;range;x-amz-content-sha256;x-amz-date",
			sig:    "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41",
		},
		{
			name:   "list objects",
			url:    "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J",
			signed: "host;x-amz-content-sha256;x-amz-date",
			sig:    "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			c.sign(req, emptySHA256)
			auth := req.Header.Get("Authorization")
			if !strings.Contains(auth, "SignedHeaders="+tc.signed+",") {
				t.Errorf("signed headers: %s", auth)
			}
			if !strings.HasSuffix(auth, "Signature="+tc.sig) {
				t.Errorf("signature: %s", auth)
			}
		})
	}
}

func TestUriEncode(t *testing.T) {
	if got := uriEncodePath("/b/css/a b+c.1234abcd.css"); got != "/b/css/a%20b%2Bc.1234abcd.css" {
		t.Errorf("path: %s", got)
	}
	if got := uriEncode("a/b=c", true); got != "a%2Fb%3Dc" {
		t.Errorf("query: %s", got)
	}
}

func TestListPaginatesAndPutSendsHeaders(t *testing.T) {
	var puts []*http.Request
	var putBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
			t.Errorf("unsigned request: %v", r.Header)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/cdn":
			if r.URL.Query().Get("prefix") != "main1/" {
				t.Errorf("prefix: %s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("continuation-token") == "" {
				io.WriteString(w, `<ListBucketResult><Contents><Key>main1/a.css</Key></Contents><IsTruncated>true</IsTruncated><NextContinuationToken>t1</NextContinuationToken></ListBucketResult>`)
			} else {
				io.WriteString(w, `<ListBucketResult><Contents><Key>main1/b.js</Key></Contents><IsTruncated>false</IsTruncated></ListBucketResult>`)
			}
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			puts = append(puts, r)
			putBodies = append(putBodies, string(b))
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>nope</Message></Error>`)
		}
	}))
	defer srv.Close()

	c := &Client{Endpoint: srv.URL, Bucket: "cdn", AccessKey: "key", SecretKey: "secret"}
	keys, err := c.List(context.Background(), "main1/")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["main1/a.css"]; !ok || len(keys) != 2 {
		t.Fatalf("keys: %v", keys)
	}

	body := []byte("hello")
	err = c.Put(context.Background(), "main1/x y.css", bytes.NewReader(body), int64(len(body)),
		PutOptions{ContentType: "text/css", CacheControl: "public, max-age=1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(puts) != 1 || putBodies[0] != "hello" {
		t.Fatalf("puts: %v %v", puts, putBodies)
	}
	r := puts[0]
	if r.URL.EscapedPath() != "/cdn/main1/x%20y.css" {
		t.Errorf("path: %s", r.URL.EscapedPath())
	}
	if r.Header.Get("Content-Type") != "text/css" || r.Header.Get("Cache-Control") != "public, max-age=1" {
		t.Errorf("headers: %v", r.Header)
	}
	if !strings.Contains(r.Header.Get("Authorization"), "SignedHeaders=cache-control;content-type;host;x-amz-content-sha256;x-amz-date") {
		t.Errorf("auth: %s", r.Header.Get("Authorization"))
	}

	err = c.Put(context.Background(), "missing", bytes.NewReader(body), 99, PutOptions{})
	if err == nil || !strings.Contains(err.Error(), "expected 99") {
		t.Errorf("size mismatch: %v", err)
	}
}

func TestErrorsIncludeS3Code(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, Bucket: "cdn"}
	_, err := c.List(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "403 AccessDenied") {
		t.Fatalf("err: %v", err)
	}
}

func TestDeleteObject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.Header.Get("X-Amz-Content-Sha256") != emptySHA256 || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
			t.Errorf("unexpected DELETE request: %s %v", r.Method, r.Header)
		}
		switch r.URL.EscapedPath() {
		case "/cdn/rsc-shared/main1/v1/rsc.zip":
			w.WriteHeader(http.StatusNoContent)
		case "/cdn/denied":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
		default:
			t.Errorf("unexpected path %s", r.URL)
		}
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, Bucket: "cdn", AccessKey: "key", SecretKey: "secret"}
	if err := c.Delete(t.Context(), ""); err == nil {
		t.Fatal("accepted empty key")
	}
	if err := c.Delete(t.Context(), "rsc-shared/main1/v1/rsc.zip"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), "denied"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("unexpected error %v", err)
	}
}
