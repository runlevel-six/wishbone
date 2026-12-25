package barcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// defaultEndpoint is the free, keyless service. The host is fixed here on
	// purpose: this client has no address guard, because no user input ever
	// chooses where it connects.
	defaultEndpoint = "https://api.upcitemdb.com/prod/trial/lookup"

	userAgent = "Wishbone"

	requestTimeout = 5 * time.Second
	// maxResponse is generous: an answer carries every shop's offer.
	maxResponse = 1 << 20

	// The whole instance shares 100 requests a day, so answers are kept a good
	// while. "Not found" is kept for less: the database does gain products.
	matchTTL    = 24 * time.Hour
	notFoundTTL = 6 * time.Hour
	cacheSize   = 300

	// A 429 that does not say when to come back, and the longest one believed.
	// The quota is daily, so nothing legitimate asks for more than a day.
	defaultPause = 15 * time.Minute
	maxPause     = 24 * time.Hour

	// Bounds on what one answer can occupy in the cache.
	maxProducts  = 20
	maxFieldLen  = 300
	maxDescrLen  = 4000
	maxImageURL  = 2000
	maxSmallBody = 4 << 10
)

var (
	// ErrNotFound means the service answered, and has no such product.
	ErrNotFound = errors.New("no product with that barcode")
	// ErrUnavailable is a temporary failure: it says nothing about the product.
	ErrUnavailable = errors.New("barcode service unavailable")

	// errAsk never leaves this package: only the service can answer this one.
	errAsk = errors.New("not answerable locally")
)

// PausedError means the shared quota or burst limit is spent, and no request
// will be sent until then.
type PausedError struct{ Until time.Time }

func (e *PausedError) Error() string {
	return "barcode service limit reached until " + e.Until.UTC().Format(time.RFC3339)
}

// Product is one match, reduced to what the item form can use. Provider prices
// and offer links are left behind: the first are historical and the second may
// be affiliate redirects.
type Product struct {
	Title       string
	Brand       string
	Model       string
	Color       string
	Size        string
	Description string
	// ImageURL is the first https picture. It is handed to the guarded image
	// fetch on save, never to a browser.
	ImageURL string
}

// Key identifies a product among several sharing a barcode, so a choice still
// names the same one if the answer had to be fetched again.
func (p Product) Key() string {
	sum := sha256.Sum256([]byte(p.identity()))
	return hex.EncodeToString(sum[:8])
}

func (p Product) identity() string {
	fields := []string{p.Title, p.Brand, p.Model, p.Color, p.Size}
	return strings.ToLower(strings.Join(fields, "\x00"))
}

// Options configures a Client. The zero value is the real service.
type Options struct {
	// Endpoint, Timeout and Now exist for tests.
	Endpoint string
	Timeout  time.Duration
	Now      func() time.Time
}

type cached struct {
	products []Product // nil for a not-found answer
	expires  time.Time
}

// Client looks numbers up. It is safe for concurrent use.
type Client struct {
	endpoint string
	http     *http.Client
	timeout  time.Duration
	now      func() time.Time

	// upstream is held for the length of a request, so there is only ever one:
	// the service limits bursts, and two people scanning the same thing at once
	// should cost one of the day's requests rather than two.
	upstream chan struct{}

	mu          sync.Mutex
	cache       map[string]cached
	pausedUntil time.Time
}

func New(opts Options) *Client {
	c := &Client{
		endpoint: opts.Endpoint,
		timeout:  opts.Timeout,
		now:      opts.Now,
		upstream: make(chan struct{}, 1),
		cache:    map[string]cached{},
	}
	if c.endpoint == "" {
		c.endpoint = defaultEndpoint
	}
	if c.timeout == 0 {
		c.timeout = requestTimeout
	}
	if c.now == nil {
		c.now = time.Now
	}
	c.http = &http.Client{
		Timeout: c.timeout,
		Transport: &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           1,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		// The answer comes from the one host the owner agreed to, or not at all.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c
}

// Cached reports whether Lookup would answer from memory, and so cost nothing.
func (c *Client) Cached(code Code) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.lookupCache(code)
	return ok
}

// Lookup returns the distinct products carrying this number: usually one, never
// none. The error is ErrNotFound, a *PausedError, or wraps ErrUnavailable.
// Nothing is ever retried.
func (c *Client) Lookup(ctx context.Context, code Code) ([]Product, error) {
	if products, err := c.local(code); !errors.Is(err, errAsk) {
		return products, err
	}

	wait, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	select {
	case c.upstream <- struct{}{}:
		defer func() { <-c.upstream }()
	case <-wait.Done():
		return nil, fmt.Errorf("%w: waiting for another lookup: %w", ErrUnavailable, wait.Err())
	}
	// Whoever held the slot may have answered this, or run into the limit.
	if products, err := c.local(code); !errors.Is(err, errAsk) {
		return products, err
	}

	products, err := c.request(ctx, code)
	switch {
	case err == nil:
		c.remember(code, products, matchTTL)
	case errors.Is(err, ErrNotFound):
		c.remember(code, nil, notFoundTTL)
	}
	return products, err
}

// local answers without the network when it can: from the cache, or with a
// refusal while paused. errAsk means it cannot.
func (c *Client) local(code Code) ([]Product, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.lookupCache(code); ok {
		if e.products == nil {
			return nil, ErrNotFound
		}
		return e.products, nil
	}
	if c.now().Before(c.pausedUntil) {
		return nil, &PausedError{Until: c.pausedUntil}
	}
	return nil, errAsk
}

// lookupCache needs c.mu.
func (c *Client) lookupCache(code Code) (cached, bool) {
	e, ok := c.cache[code.GTIN()]
	if !ok || !c.now().Before(e.expires) {
		return cached{}, false
	}
	return e, true
}

func (c *Client) remember(code Code, products []Product, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	key := code.GTIN()
	if _, ok := c.cache[key]; !ok && len(c.cache) >= cacheSize {
		oldest := ""
		for k, e := range c.cache {
			if !now.Before(e.expires) {
				delete(c.cache, k)
			} else if oldest == "" || e.expires.Before(c.cache[oldest].expires) {
				oldest = k
			}
		}
		if len(c.cache) >= cacheSize {
			delete(c.cache, oldest)
		}
	}
	c.cache[key] = cached{products: products, expires: now.Add(ttl)}
}

// pause stops upstream calls for as long as a 429 asked.
func (c *Client) pause(h http.Header) *PausedError {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.pausedUntil = now.Add(pauseFor(h, now))
	return &PausedError{Until: c.pausedUntil}
}

func pauseFor(h http.Header, now time.Time) time.Duration {
	d := time.Duration(0)
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			d = seconds(n)
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	}
	if d <= 0 {
		if n, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			// Documented as an epoch time. A small number can only be a wait.
			if n > 1e9 {
				d = time.Unix(n, 0).Sub(now)
			} else {
				d = seconds(n)
			}
		}
	}
	if d <= 0 {
		return defaultPause
	}
	return min(d, maxPause)
}

// seconds converts without letting a huge number overflow into a negative wait.
func seconds(n int64) time.Duration {
	return time.Duration(min(n, int64(maxPause/time.Second))) * time.Second
}

type response struct {
	Code  string `json:"code"`
	Items []struct {
		EAN         string   `json:"ean"`
		UPC         string   `json:"upc"`
		GTIN        string   `json:"gtin"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Brand       string   `json:"brand"`
		Model       string   `json:"model"`
		Color       string   `json:"color"`
		Size        string   `json:"size"`
		Images      []string `json:"images"`
	} `json:"items"`
}

func (c *Client) request(ctx context.Context, code Code) ([]Product, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.endpoint+"?upc="+url.QueryEscape(code.Digits), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	res, err := c.http.Do(req)
	if err != nil {
		// Without its wrapper, which quotes the URL and so the number: a log is
		// not the place for what somebody is adding to a list.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() {
		// Lets a short unread body's connection be reused.
		_, _ = io.CopyN(io.Discard, res.Body, maxSmallBody)
		_ = res.Body.Close()
	}()

	if res.StatusCode == http.StatusTooManyRequests {
		return nil, c.pause(res.Header)
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
	default:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading answer: %w", ErrUnavailable, err)
	}
	if len(raw) > maxResponse {
		return nil, fmt.Errorf("%w: answer over %d bytes", ErrUnavailable, maxResponse)
	}
	var body response
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("%w: unreadable answer: %w", ErrUnavailable, err)
	}

	switch {
	case body.Code == "EXCEED_LIMIT" || body.Code == "TOO_FAST":
		return nil, c.pause(res.Header)
	// INVALID_UPC on a number that passed its check digit is the service saying
	// it does not know it, and it will say so every time.
	case body.Code == "NOT_FOUND" || body.Code == "INVALID_UPC":
		return nil, ErrNotFound
	case res.StatusCode != http.StatusOK || body.Code != "OK":
		return nil, fmt.Errorf("%w: status %d, code %q", ErrUnavailable,
			res.StatusCode, clean(body.Code, 40))
	}
	products := matches(body, code.GTIN())
	if len(products) == 0 {
		return nil, ErrNotFound
	}
	return products, nil
}

// matches keeps the items that really carry this number, one of each.
func matches(body response, gtin string) []Product {
	var out []Product
	at := map[string]int{}
	for _, it := range body.Items {
		if normalize(it.EAN) != gtin && normalize(it.UPC) != gtin && normalize(it.GTIN) != gtin {
			continue
		}
		p := Product{
			Title:       clean(it.Title, maxFieldLen),
			Brand:       clean(it.Brand, maxFieldLen),
			Model:       clean(it.Model, maxFieldLen),
			Color:       clean(it.Color, maxFieldLen),
			Size:        clean(it.Size, maxFieldLen),
			Description: Clip(it.Description, maxDescrLen),
			ImageURL:    firstImage(it.Images),
		}
		if p.Title == "" {
			p.Title = strings.TrimSpace(p.Brand + " " + p.Model)
		}
		if p.Title == "" {
			continue // nothing anybody could recognize it by
		}
		if i, seen := at[p.identity()]; seen {
			if out[i].ImageURL == "" {
				out[i].ImageURL = p.ImageURL
			}
			if out[i].Description == "" {
				out[i].Description = p.Description
			}
			continue
		}
		if len(out) == maxProducts {
			break
		}
		at[p.identity()] = len(out)
		out = append(out, p)
	}
	return out
}

// firstImage picks the first plain https address.
func firstImage(urls []string) string {
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" || len(raw) > maxImageURL {
			continue
		}
		u, err := url.Parse(raw)
		if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil {
			return raw
		}
	}
	return ""
}

// clean flattens a one-line field and bounds it.
func clean(s string, maxBytes int) string {
	return Clip(strings.Join(strings.Fields(s), " "), maxBytes)
}

// Clip trims s to at most maxBytes bytes without splitting a character. Bytes
// are the strictest of the measures a form limit might be counted in.
func Clip(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	cut := max(maxBytes, 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}
