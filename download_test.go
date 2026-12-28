package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type transport func(*http.Request) *http.Response

func (handle transport) RoundTrip(req *http.Request) (*http.Response, error) {
	response := handle(req)
	response.Request = req
	return response, nil
}
func reply(status int, data any) *http.Response {
	w := httptest.NewRecorder()
	w.WriteHeader(status)
	if data != nil {
		_ = json.NewEncoder(w).Encode(data)
	}
	return w.Result()
}
func testDir(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "weights")
}

const testRevision = "ae207d445b577ec2"
const testTag = `"0123456789abcdef0123456789abcdef"`

func testManifest(files ...entry) manifest {
	m := manifest{Step: chunkSize, Revision: testRevision, Count: len(files), Files: files}
	for _, file := range files {
		m.Bytes += file.Size
	}
	return m
}

func signFixture(t *testing.T, req *http.Request, file entry, index int, id int32) signedRange {
	if req.Method != "POST" || req.URL.Path != "/v1/models/magi-2/sign/"+testRevision || req.Header.Get("Authorization") != "Key synthetic" || req.Header.Get("Content-Type") != "application/json" {
		t.Error("unexpected signing request")
	}
	var body map[string]int
	if req.Body == nil || json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 2 || body["file_index"] != index {
		t.Error("invalid signing payload")
	}
	chunk, present := body["chunk"]
	if !present || chunk < 0 || int64(chunk)*chunkSize >= file.Size {
		t.Error("invalid chunk")
	}
	start := int64(chunk) * chunkSize
	return signedRange{URL: "https://magi.higgs.ai/magi-2/releases/" + testRevision + "/" + file.Path, Size: file.Size, Hash: file.Hash, Headers: map[string]string{
		"Range":    fmt.Sprintf("bytes=%d-%d", start, min(start+chunkSize, file.Size)-1),
		"X-Dl-Key": "test-key", "X-Dl-Account": "acct_test", "X-Dl-Expires": fmt.Sprint(time.Now().Unix() + 900), "X-Dl-Signature": fmt.Sprintf("%086d", id),
	}}
}
func expired() *http.Response {
	response := reply(403, nil)
	response.Body = io.NopCloser(strings.NewReader("expired"))
	return response
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
func sample(name string, size int64) entry {
	hash := sha256.New()
	_, _ = io.CopyN(hash, zeros{}, size)
	return entry{Path: name, Size: size, Hash: fmt.Sprintf("%x", hash.Sum(nil)), ETag: testTag}
}
func ranged(t *testing.T, req *http.Request, size int64) *http.Response {
	if len(req.Header) != 5 || req.Method != "GET" || req.URL.Host != edgeHost || req.Header.Get("X-Dl-Account") != "acct_test" || req.Header.Get("X-Dl-Key") != "test-key" || !signature.MatchString(req.Header.Get("X-Dl-Signature")) || req.Header.Get("X-Dl-Expires") == "" {
		t.Error("incorrect storage headers")
	}
	var start, end int64
	if n, _ := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || start%chunkSize != 0 || end != min(start+chunkSize, size)-1 {
		t.Error("incorrect range")
	}
	r := reply(206, nil)
	r.ContentLength = end - start + 1
	r.Header.Set("ETag", testTag)
	r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	r.Body = io.NopCloser(io.LimitReader(zeros{}, r.ContentLength))
	return r
}
func TestInterruptedDownload(t *testing.T) {
	file := sample("ckpt/base/a.safetensors", chunkSize+1)
	client := newClient("production", "synthetic")
	var signs, trees, first atomic.Int32
	client.api.Transport = transport(func(req *http.Request) *http.Response {
		if req.Header.Get("Authorization") != "Key synthetic" {
			t.Error("missing API key")
		}
		switch req.URL.Path {
		case "/v1/models/magi-2/tree/main", "/v1/models/magi-2/tree/" + testRevision:
			if trees.Add(1) > 2 && !strings.HasSuffix(req.URL.Path, "/"+testRevision) {
				t.Error("lost pin")
			}
			return reply(200, testManifest(sample("ckpt/skip", 1), file))
		case "/v1/models/magi-2/sign/" + testRevision:
			return reply(200, signFixture(t, req, file, 1, signs.Add(1)))
		}
		t.Error("unexpected request")
		return reply(404, nil)
	})
	client.storage.Transport = transport(func(req *http.Request) *http.Response {
		if signs.Load() == 1 {
			return expired()
		}
		if req.Header.Get("Range") == "bytes=0-268435455" {
			first.Add(1)
		} else if signs.Load() == 3 {
			return reply(200, nil)
		}
		return ranged(t, req, file.Size)
	})
	o := options{paths: []string{file.Path}, workers: 1, directory: testDir(t), dry: true, quiet: true}
	if err := client.download(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(o.directory); !os.IsNotExist(err) || signs.Load() != 0 {
		t.Fatal("dry run had side effects")
	}
	o.dry = false
	if err := client.download(t.Context(), o); codeOf(err) != "INTEGRITY_ERROR" {
		t.Fatalf("expected range error, got %v", err)
	}
	target := filepath.Join(o.directory, file.Path)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("incomplete file published")
	}
	for range 2 {
		if err := client.download(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	if first.Load() != 1 || signs.Load() != 4 {
		t.Fatal("unexpected retransmission", first.Load(), signs.Load())
	}
	if err := os.WriteFile(target, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := client.download(t.Context(), o); codeOf(err) != "INTEGRITY_ERROR" {
		t.Fatal("overwritten conflicting file")
	}
}
func TestParallelExpiration(t *testing.T) {
	file := sample("ckpt/data", 3*chunkSize+1)
	client := newClient("production", "synthetic")
	var signs, waiting atomic.Int32
	ready := make(chan struct{})
	client.api.Transport = transport(func(req *http.Request) *http.Response {
		if strings.Contains(req.URL.Path, "/tree/") {
			return reply(200, testManifest(file))
		}
		return reply(200, signFixture(t, req, file, 0, signs.Add(1)))
	})
	client.storage.Transport = transport(func(req *http.Request) *http.Response {
		if waiting.Load() < 4 {
			if waiting.Add(1) == 4 {
				close(ready)
			}
			select {
			case <-ready:
			case <-req.Context().Done():
				t.Error("workers failed to overlap")
			}
			return expired()
		}
		return ranged(t, req, file.Size)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := client.download(ctx, options{workers: 8, directory: testDir(t), quiet: true}); err != nil {
		t.Fatal(err)
	}
	if signs.Load() != 8 {
		t.Fatal("duplicate refresh")
	}
}
func parse(args []string) (options, error) {
	var result options
	command := newCommand(func(_ context.Context, selected options) error {
		result = selected
		return nil
	})
	err := command.Run(context.Background(), append([]string{"higgs"}, args...))
	return result, err
}

func TestSelection(t *testing.T) {
	m := testManifest(sample("ckpt/base/a.safetensors", 1), sample("ckpt/base/sub/b.safetensors", 1), sample("ckpt/vae/c.pth", 1))
	for _, args := range [][]string{{"ckpt/base/"}, {"--include", "ckpt/base/**"}, {"--include", "*.safetensors", "--include", "ckpt/base/*"}, {"--exclude", "ckpt/vae/**"}, {m.Files[0].Path, m.Files[1].Path}} {
		o, err := parse(append([]string{"download", "magi-2"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		files, err := m.selected(o)
		if err != nil || !slices.Equal(files, m.Files[:2]) {
			t.Error(args, err)
		}
	}
	for _, args := range [][]string{{"../bad"}, {"a", "--exclude", "b"}, {"--max-workers", "9"}, {"--quiet", "--dry-run"}, {"--quiet", "--json"}} {
		if _, err := parse(append([]string{"download", "magi-2"}, args...)); err == nil {
			t.Error(args)
		}
	}
}
func TestStorageBoundary(t *testing.T) {
	file := sample("ckpt/model", 4)
	client := newClient("production", "synthetic")
	for _, change := range []func(*signedRange){
		func(ticket *signedRange) { ticket.URL = "https://example.com/file" },
		func(ticket *signedRange) { ticket.URL += "?other=1" },
		func(ticket *signedRange) { ticket.URL += "/other" },
		func(ticket *signedRange) { ticket.Hash = strings.Repeat("0", 64) },
		func(ticket *signedRange) { ticket.Size++ },
		func(ticket *signedRange) { ticket.Headers["Range"] = "bytes=0-2" },
		func(ticket *signedRange) { ticket.Headers["Authorization"] = "unexpected" },
		func(ticket *signedRange) { ticket.Headers["X-Dl-Signature"] = "bad" },
		func(ticket *signedRange) { ticket.Headers["X-Dl-Expires"] = "1000000000" },
	} {
		client.api.Transport = transport(func(req *http.Request) *http.Response {
			if req.Method == "GET" {
				return reply(200, testManifest(file))
			}
			ticket := signFixture(t, req, file, 0, 1)
			change(&ticket)
			return reply(200, ticket)
		})
		client.storage.Transport = transport(func(*http.Request) *http.Response { t.Error("forwarded invalid ticket"); return reply(403, nil) })
		if err := client.download(t.Context(), options{workers: 1, directory: testDir(t), quiet: true}); codeOf(err) != "INTEGRITY_ERROR" {
			t.Fatal(err)
		}
	}
}
func TestDirectoryLock(t *testing.T) {
	var w workspace
	dir := testDir(t)
	if err := w.open(dir, false); err != nil {
		t.Fatal(err)
	}
	defer w.close()
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			var next workspace
			defer next.close()
			if next.open(dir, false) == nil {
				t.Error("lock bypassed")
			}
		})
	}
	workers.Wait()
}
