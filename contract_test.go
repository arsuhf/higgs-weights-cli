package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReadOnlyGate(t *testing.T) {
	client := newClient("production", "synthetic")
	client.api.Transport = transport(func(req *http.Request) *http.Response {
		switch req.Method + " " + req.URL.Path {
		case "GET /v1/models/magi-2":
			return reply(200, card{"magi-2", testRevision, 1, 123, true})
		case "GET /v1/models/magi-2/tree/main":
			return reply(403, map[string]string{"code": "TOS_REQUIRED"})
		}
		t.Error("unexpected API call", req.Method, req.URL.Path)
		return reply(401, nil)
	})
	if err := client.execute(t.Context(), options{command: "info"}); err != nil {
		t.Fatal(err)
	}
	for _, o := range []options{{dry: true}, {}, {machine: true}, {quiet: true}} {
		o.command = "download"
		o.directory = testDir(t)
		if err := client.execute(t.Context(), o); codeOf(err) != "TOS_REQUIRED" {
			t.Fatal(err)
		}
		if _, err := os.Stat(o.directory); !os.IsNotExist(err) {
			t.Fatal("created destination before access was granted")
		}
	}
}
func TestRangeIntegrity(t *testing.T) {
	client := newClient("production", "synthetic")
	file := sample("ckpt/base/weights", 4)
	var diagnostics atomic.Int32
	client.api.Transport = transport(func(req *http.Request) *http.Response {
		if req.Method == "HEAD" {
			diagnostics.Add(1)
			r := reply(200, nil)
			r.Header.Set("Content-Length", "4")
			r.Header.Set("ETag", file.ETag)
			r.Header.Set("X-Revision", testRevision)
			return r
		}
		if strings.Contains(req.URL.Path, "/tree/") {
			return reply(200, testManifest(file))
		}
		return reply(200, signFixture(t, req, file, 0, 1))
	})
	o := options{workers: 1, directory: testDir(t), quiet: true}
	for _, status := range []int{412, 416, 206, 302} {
		client.storage.Transport = transport(func(req *http.Request) *http.Response {
			if status != 206 {
				return reply(status, nil)
			}
			r := ranged(t, req, file.Size)
			r.Body = io.NopCloser(strings.NewReader("oops"))
			return r
		})
		if err := client.download(t.Context(), o); codeOf(err) != "INTEGRITY_ERROR" {
			t.Fatal(status, err)
		}
		if _, err := os.Stat(filepath.Join(o.directory, file.Path)); !os.IsNotExist(err) {
			t.Error("published bad data")
		}
	}
	if diagnostics.Load() != 2 {
		t.Fatal("missing HEAD diagnostics")
	}
	var attempts atomic.Int32
	client.storage.Transport = transport(func(req *http.Request) *http.Response {
		if attempts.Add(1) == 1 {
			r := reply(429, nil)
			r.Header.Set("Retry-After", "0")
			return r
		}
		return ranged(t, req, file.Size)
	})
	if err := client.download(t.Context(), o); err != nil || attempts.Load() != 2 {
		t.Fatal(err)
	}
}
func TestCancellationAndShortRead(t *testing.T) {
	file := sample("file", 10)
	output, err := os.CreateTemp(t.TempDir(), "file")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	transfer := transfer{file: &partial{state: checkpoint{File: file}, output: output}}
	response := reply(206, nil)
	response.ContentLength = 10
	response.Header.Set("Content-Range", "bytes 0-9/10")
	response.Body = io.NopCloser(strings.NewReader("missing"))
	if err := transfer.receive(t.Context(), response, 0, 9); codeOf(err) != "TRANSFER_FAILED" {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := transfer.receive(ctx, response, 0, 9); err != context.Canceled {
		t.Fatal(err)
	}
}
