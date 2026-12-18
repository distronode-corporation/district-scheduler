package stt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTranscribeURL_sendsTheAudioURLAndParsesTheReply(t *testing.T) {
	var gotAuth, gotURL, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.RequestURI()
		var body struct {
			URL string `json:"url"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		gotURL = body.URL
		_, _ = io.WriteString(w, `{"results":{"channels":[{"alternatives":[{"transcript":" hello there "}]}],
			"utterances":[{"start":0.5,"end":1.5,"transcript":"hello there","speaker":1}]}}`)
	}))
	defer srv.Close()

	d := NewDeepgram("dg-key", srv.URL+"/")
	res, err := d.TranscribeURL(context.Background(), "https://bucket.example.com/rec.mp4?sig=x")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Token dg-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotURL != "https://bucket.example.com/rec.mp4?sig=x" {
		t.Errorf("audio url sent = %q", gotURL)
	}
	if gotPath != listenPath {
		t.Errorf("request target = %q, want the listen path and its options %q", gotPath, listenPath)
	}
	if res.Text != "hello there" || len(res.Segments) != 1 || res.Segments[0].Speaker != 1 {
		t.Errorf("result = %+v", res)
	}
}

func TestTranscribeURL_errors(t *testing.T) {
	ctx := context.Background()
	if _, err := NewDeepgram("", "").TranscribeURL(ctx, "https://x"); err == nil || !strings.Contains(err.Error(), "api key not set") {
		t.Errorf("no key: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Token bad-json" {
			_, _ = io.WriteString(w, "not json")
			return
		}
		http.Error(w, "  invalid credentials  ", http.StatusUnauthorized)
	}))
	defer srv.Close()
	if _, err := NewDeepgram("wrong", srv.URL).TranscribeURL(ctx, "https://x"); err == nil ||
		!strings.Contains(err.Error(), "status 401: invalid credentials") {
		t.Errorf("401: %v", err)
	}
	if _, err := NewDeepgram("bad-json", srv.URL).TranscribeURL(ctx, "https://x"); err == nil ||
		!strings.Contains(err.Error(), "decode") {
		t.Errorf("bad body: %v", err)
	}
	if _, err := NewDeepgram("k", "http://127.0.0.1:1").TranscribeURL(ctx, "https://x"); err == nil ||
		!strings.Contains(err.Error(), "deepgram request") {
		t.Errorf("closed port: %v", err)
	}
	if _, err := NewDeepgram("k", "http://bad host").TranscribeURL(ctx, "https://x"); err == nil {
		t.Error("unparseable base URL: no error")
	}
}
