package web

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct{ r io.Reader }

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}
func (failingBody) Close() error { return nil }

func TestSnapshotFetcherDiscardsPartialBodyAndETag(t *testing.T) {
	calls := 0
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v1"`}},
				Body: failingBody{strings.NewReader(`{"partial":`)},
			}, nil
		}
		if got := r.Header.Get("If-None-Match"); got != "" {
			t.Errorf("If-None-Match = %q after a failed read, want none", got)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v2"`}},
			Body: io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	f := &snapshotFetcher{client: &http.Client{Transport: rt}, minAge: time.Nanosecond}

	if body, tag, err := f.get(true); err == nil || len(body) != 0 || tag != "" {
		t.Fatalf("first get = body %q tag %q err %v, want error and empty body/tag", body, tag, err)
	}
	body, tag, err := f.get(true)
	if err != nil || string(body) != `{"ok":true}` || tag != `"v2"` {
		t.Fatalf("second get = %q %q %v", body, tag, err)
	}
}

func TestSnapshotFetcherDropsPriorCacheAfterPartialReadFailure(t *testing.T) {
	calls := 0
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v1"`}},
				Body: io.NopCloser(strings.NewReader(`{"ok":1}`)),
			}, nil
		case 2:
			if got := r.Header.Get("If-None-Match"); got != `"v1"` {
				t.Errorf("call 2 If-None-Match = %q, want %q", got, `"v1"`)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v2"`}},
				Body: failingBody{strings.NewReader(`{"partial":`)},
			}, nil
		default:
			if got := r.Header.Get("If-None-Match"); got != "" {
				t.Errorf("call 3 If-None-Match = %q after partial read failure, want empty", got)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v3"`}},
				Body: io.NopCloser(strings.NewReader(`{"ok":3}`)),
			}, nil
		}
	})
	f := &snapshotFetcher{client: &http.Client{Transport: rt}, minAge: time.Nanosecond}

	body, tag, err := f.get(true)
	if err != nil || string(body) != `{"ok":1}` || tag != `"v1"` {
		t.Fatalf("first get = %q %q %v", body, tag, err)
	}
	if body, tag, err := f.get(true); err == nil || len(body) != 0 || tag != "" {
		t.Fatalf("second get = %q %q %v, want error and empty body/tag", body, tag, err)
	}
	body, tag, err = f.get(true)
	if err != nil || string(body) != `{"ok":3}` || tag != `"v3"` {
		t.Fatalf("third get = %q %q %v", body, tag, err)
	}
}
