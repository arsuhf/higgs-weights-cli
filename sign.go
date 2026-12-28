package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

const edgeHost = "magi.higgs.ai"

type rangeRequest struct {
	FileIndex int `json:"file_index"`
	Chunk     int `json:"chunk"`
}

type signedRange struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Size    int64             `json:"size"`
	Hash    string            `json:"sha256"`
}

var keyName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var signature = regexp.MustCompile(`^[a-zA-Z0-9_-]{86}$`)
var expiration = regexp.MustCompile(`^[0-9]{10}$`)

func (ticket signedRange) validate(revision string, file entry, first, last int64) error {
	expected := url.URL{Scheme: "https", Host: edgeHost, Path: "/magi-2/releases/" + revision + "/" + file.Path}
	if ticket.URL != expected.String() || ticket.Size != file.Size || ticket.Hash != file.Hash {
		return integrity("Signed range does not match the pinned file.")
	}
	headers := ticket.Headers
	if len(headers) != 5 || headers["Range"] != fmt.Sprintf("bytes=%d-%d", first, last) ||
		!keyName.MatchString(headers["X-Dl-Key"]) || !keyName.MatchString(headers["X-Dl-Account"]) ||
		!expiration.MatchString(headers["X-Dl-Expires"]) || !signature.MatchString(headers["X-Dl-Signature"]) {
		return integrity("Unexpected Cloudflare range headers.")
	}
	expires, err := strconv.ParseInt(headers["X-Dl-Expires"], 10, 64)
	if err != nil || expires <= time.Now().Unix() || expires > time.Now().Add(16*time.Minute).Unix() {
		return integrity("Invalid range expiration. Check the system clock.")
	}
	return nil
}

func (t *transfer) sign(ctx context.Context, index int) (*signedRange, error) {
	file := t.file.state.File
	revision := t.result.Revision
	body, err := json.Marshal(rangeRequest{FileIndex: file.Index, Chunk: index})
	if err != nil {
		return nil, invalid("Cannot prepare range request.")
	}
	var ticket signedRange
	if _, err = t.client.request(ctx, http.MethodPost, "/sign/"+url.PathEscape(revision), body, http.StatusOK, &ticket); err != nil {
		return nil, err
	}
	first, last := t.file.span(index)
	if err = ticket.validate(revision, file, first, last); err != nil {
		return nil, err
	}
	return &ticket, nil
}
