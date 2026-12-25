package barcode

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	upc      = "036000291452"
	otherUPC = "042100005264"
	match    = `{"code":"OK","total":1,"items":[{"ean":"0036000291452","upc":"036000291452","title":"Tissues",
		"brand":"Acme","model":null,"color":"White","size":"100 ct","description":"Soft.",
		"lowest_recorded_price":1.5,"offers":[{"price":2,"link":"https://shop.example/?aff=1"}],
		"images":["http://plain.example/a.jpg","","https://img.example/b.jpg","https://img.example/c.jpg"]}]}`
)

// provider is a local stand-in for UPCitemdb.
type provider struct {
	*httptest.Server
	calls atomic.Int32
	now   time.Time
	c     *Client
}

func newProvider(t *testing.T, h http.HandlerFunc) *provider {
	t.Helper()
	p := &provider{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		h(w, r)
	}))
	t.Cleanup(p.Close)
	p.c = New(Options{Endpoint: p.URL, Timeout: 5 * time.Second, Now: func() time.Time { return p.now }})
	return p
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func mustParse(t *testing.T, raw string, f Format) Code {
	t.Helper()
	codes, err := Parse(raw, f)
	if err != nil || len(codes) != 1 {
		t.Fatalf("Parse(%s) = %v, %v", raw, codes, err)
	}
	return codes[0]
}

func (p *provider) wantCalls(t *testing.T, want int32) {
	t.Helper()
	if got := p.calls.Load(); got != want {
		t.Errorf("provider was called %d times, want %d", got, want)
	}
}

func TestTheRealEndpointIsTheDefault(t *testing.T) {
	c := New(Options{})
	if c.endpoint != "https://api.upcitemdb.com/prod/trial/lookup" {
		t.Errorf("endpoint = %s", c.endpoint)
	}
	if c.http.Timeout <= 0 || c.http.Timeout > 10*time.Second {
		t.Errorf("timeout = %s", c.http.Timeout)
	}
}

func TestLookupMatchIsRememberedUntilItExpires(t *testing.T) {
	p := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "upc="+upc {
			t.Errorf("request = %s ?%s", r.Method, r.URL.RawQuery)
		}
		if ua := r.UserAgent(); ua != "Wishbone" {
			t.Errorf("User-Agent = %q", ua)
		}
		io.WriteString(w, match)
	})
	want := Product{Title: "Tissues", Brand: "Acme", Color: "White", Size: "100 ct",
		Description: "Soft.", ImageURL: "https://img.example/b.jpg"}

	// The EAN-13 spelling is the same number, so it is the same entry.
	for _, code := range []Code{mustParse(t, upc, ""), mustParse(t, "0"+upc, EAN13)} {
		got, err := p.c.Lookup(t.Context(), code)
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("Lookup = %+v, %v", got, err)
		}
	}
	p.wantCalls(t, 1)
	if !p.c.Cached(mustParse(t, upc, "")) {
		t.Error("Cached = false after a match")
	}

	p.now = p.now.Add(matchTTL)
	if _, err := p.c.Lookup(t.Context(), mustParse(t, upc, "")); err != nil {
		t.Fatal(err)
	}
	p.wantCalls(t, 2)
}

func TestNotFoundIsRememberedUntilItExpires(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"404":                 answer(404, `{"code":"NOT_FOUND","message":"no match"}`),
		"empty answer":        answer(200, `{"code":"OK","total":0,"items":[]}`),
		"refused as invalid":  answer(400, `{"code":"INVALID_UPC"}`),
		"a different product": answer(200, strings.ReplaceAll(match, upc, otherUPC)),
		"no number at all":    answer(200, `{"code":"OK","items":[{"title":"Mystery"}]}`),
		"nothing to call it":  answer(200, `{"code":"OK","items":[{"upc":"036000291452"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, h)
			code := mustParse(t, upc, "")
			for range 2 {
				if got, err := p.c.Lookup(t.Context(), code); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Lookup = %v, %v; want ErrNotFound", got, err)
				}
			}
			p.wantCalls(t, 1)
			p.now = p.now.Add(notFoundTTL)
			_, _ = p.c.Lookup(t.Context(), code)
			p.wantCalls(t, 2)
		})
	}
}

func TestLookupMatchesOnAnyOfTheThreeNumbers(t *testing.T) {
	for _, field := range []string{"ean", "upc", "gtin"} {
		p := newProvider(t, answer(200, `{"code":"OK","items":[{"`+field+`":"00036000291452","title":"X"}]}`))
		if got, err := p.c.Lookup(t.Context(), mustParse(t, upc, "")); err != nil || len(got) != 1 {
			t.Errorf("%s: %v, %v", field, got, err)
		}
	}
}

func TestSeveralProducts(t *testing.T) {
	item := func(title, color, image string) string {
		return fmt.Sprintf(`{"upc":"%s","title":"%s","color":"%s","images":["%s"]}`, upc, title, color, image)
	}
	p := newProvider(t, answer(200, `{"code":"OK","items":[`+strings.Join([]string{
		item("Mug", "Red", ""), item("MUG", "red", "https://img.example/red.jpg"), item("Mug", "Blue", ""),
	}, ",")+`]}`))
	got, err := p.c.Lookup(t.Context(), mustParse(t, upc, ""))
	if err != nil || len(got) != 2 {
		t.Fatalf("Lookup = %+v, %v; want the red and the blue one", got, err)
	}
	if got[0].ImageURL != "https://img.example/red.jpg" || got[0].Key() == got[1].Key() {
		t.Errorf("products = %+v", got)
	}
}

func TestTemporaryErrorsAreNotRememberedOrRetried(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"server error":       answer(500, `{"code":"SERVER_ERR"}`),
		"malformed JSON":     answer(200, `{"code":"OK","items":[`),
		"404 from elsewhere": answer(404, `<html>nope</html>`),
		"unexpected code":    answer(200, `{"code":"AUTH_ERR"}`),
		"oversized":          answer(200, `{"code":"OK","message":"`+strings.Repeat("x", maxResponse)+`"}`),
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, h)
			code := mustParse(t, upc, "")
			for i := range int32(2) {
				if _, err := p.c.Lookup(t.Context(), code); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
				p.wantCalls(t, i+1)
			}
			if p.c.Cached(code) {
				t.Error("a temporary error was remembered")
			}
		})
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	p := newProvider(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	p.c = New(Options{Endpoint: p.URL, Timeout: 50 * time.Millisecond})
	_, err := p.c.Lookup(t.Context(), mustParse(t, upc, ""))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), upc) {
		t.Errorf("the error quotes the barcode: %v", err)
	}
}

func TestPausesAfter429(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header map[string]string
		status int
		want   time.Duration
	}{
		{"Retry-After seconds", map[string]string{"Retry-After": "90"}, 429, 90 * time.Second},
		{"Retry-After date", map[string]string{"Retry-After": base.Add(time.Hour).Format(http.TimeFormat)}, 429, time.Hour},
		{"reset time", map[string]string{"X-RateLimit-Reset": strconv.FormatInt(base.Add(2*time.Hour).Unix(), 10)}, 429, 2 * time.Hour},
		{"neither", nil, 429, defaultPause},
		{"already past", map[string]string{"X-RateLimit-Reset": strconv.FormatInt(base.Add(-time.Hour).Unix(), 10)}, 429, defaultPause},
		{"absurd", map[string]string{"Retry-After": "9223372036854775807"}, 429, maxPause},
		{"said in the body", nil, 200, defaultPause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limited := true
			p := newProvider(t, func(w http.ResponseWriter, _ *http.Request) {
				if !limited {
					io.WriteString(w, match)
					return
				}
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"code":"EXCEED_LIMIT"}`)
			})

			// Something already known stays available through the pause.
			known := mustParse(t, otherUPC, "")
			p.c.remember(known, []Product{{Title: "Known"}}, matchTTL+maxPause)

			var paused *PausedError
			_, err := p.c.Lookup(t.Context(), mustParse(t, upc, ""))
			if !errors.As(err, &paused) || !paused.Until.Equal(base.Add(tc.want)) {
				t.Fatalf("err = %v, want a pause of %s", err, tc.want)
			}
			limited = false

			p.now = base.Add(tc.want - time.Second)
			for _, raw := range []string{upc, "4006381333931"} {
				if _, err := p.c.Lookup(t.Context(), mustParse(t, raw, "")); !errors.As(err, &paused) {
					t.Errorf("err = %v while paused", err)
				}
			}
			if got, err := p.c.Lookup(t.Context(), known); err != nil || got[0].Title != "Known" {
				t.Errorf("a remembered answer is gone during the pause: %v, %v", got, err)
			}
			p.wantCalls(t, 1)

			p.now = base.Add(tc.want)
			if _, err := p.c.Lookup(t.Context(), mustParse(t, upc, "")); err != nil {
				t.Errorf("after the pause: %v", err)
			}
			p.wantCalls(t, 2)
		})
	}
}

func TestTheSameScanTwiceAtOnceCostsOneRequest(t *testing.T) {
	p := newProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		io.WriteString(w, match)
	})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := p.c.Lookup(t.Context(), mustParse(t, upc, "")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	p.wantCalls(t, 1)
}

func TestCacheIsBounded(t *testing.T) {
	now := time.Now()
	c := New(Options{Now: func() time.Time { return now }})
	for i := range cacheSize + 50 {
		now = now.Add(time.Second)
		c.remember(Code{Digits: fmt.Sprintf("%012d", i)}, nil, notFoundTTL)
	}
	if len(c.cache) != cacheSize {
		t.Errorf("cache holds %d entries, want %d", len(c.cache), cacheSize)
	}
	if c.Cached(Code{Digits: fmt.Sprintf("%012d", 0)}) || !c.Cached(Code{Digits: fmt.Sprintf("%012d", cacheSize+49)}) {
		t.Error("the oldest entries were not the ones dropped")
	}
}
