package netutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDecodeReply(t *testing.T) {
	for _, c := range []struct {
		name, reply, want string
		err               bool
	}{
		{"fits exactly", `{"a":"12"}`, "12", false},
		{"one byte too many", `{"a":"123"}`, "", true},
		{"not JSON", `<html>`, "", true},
		{"empty", ``, "", true},
		{"a line end after it", "{\"a\":\"1\"}\n", "1", false},
		{"more after its end", `{"a":"1"}x`, "", true},
	} {
		var got struct{ A string }
		err := DecodeReply(strings.NewReader(c.reply), 10, &got)
		if (err != nil) != c.err || (!c.err && got.A != c.want) || (err == ErrReplyTooLarge) != (len(c.reply) > 10) {
			t.Errorf("%s: %q, %v", c.name, got.A, err)
		}
	}
	// What comes after the value counts too, however early the value ends.
	const limit = 64 << 10
	if err := DecodeReply(strings.NewReader(`{"a":"1"}`+strings.Repeat(" ", limit)), limit, new(any)); err != ErrReplyTooLarge {
		t.Errorf("a short value in a long reply: %v; want %v", err, ErrReplyTooLarge)
	}
	endless := &countingReader{}
	if err := DecodeReply(endless, 1000, new(any)); err != ErrReplyTooLarge || endless.n > 1001 {
		t.Errorf("endless reply: %v after %d bytes; want %v after 1001", err, endless.n, ErrReplyTooLarge)
	}
}

type countingReader struct{ n int }

func (r *countingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '['
	}
	r.n += len(p)
	return len(p), nil
}

// TestRepliesHaveALimit reads the source: nothing takes in the body of a reply to its end.
func TestRepliesHaveALimit(t *testing.T) {
	unlimited := regexp.MustCompile(`(NewDecoder|ReadAll|ReadFrom)\((resp|res)\.Body\)`)
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if unlimited.MatchString(line) {
				t.Errorf("%s:%d reads a reply without a limit; use DecodeReply or io.LimitReader: %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
