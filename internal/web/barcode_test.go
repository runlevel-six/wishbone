package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wishbone/internal/barcode"
	"wishbone/internal/config"
)

// withBarcode turns the scanner on. The lookup client it builds points at the
// real service, so a test that looks anything up uses barcodeHarness instead.
func withBarcode(c *config.Config) { c.BarcodeEnabled = true }

const testUPC = "036000291452"

func barcodeItem(title, extra string) string {
	return `{"upc":"` + testUPC + `","title":"` + title + `"` + extra + `}`
}

func barcodeAnswer(items ...string) string {
	return `{"code":"OK","items":[` + strings.Join(items, ",") + `]}`
}

// barcodeHarness is a server whose lookups go to a local fake.
func barcodeHarness(t *testing.T, status int, body string) (*harness, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(fake.Close)
	h := newHarnessOpt(t, true, withBarcode)
	h.srv.barcodes = barcode.New(barcode.Options{Endpoint: fake.URL, Timeout: 5 * time.Second})
	return h, &calls
}

func (h *harness) barcodePath() string {
	return "/lists/" + h.list.ID + "/items/preview/barcode"
}

func (h *harness) scan(digits, format string) *httptest.ResponseRecorder {
	return h.post(h.barcodePath(), h.ownerSession, url.Values{"barcode": {digits}, "format": {format}})
}

func (h *harness) itemCount() int {
	h.t.Helper()
	stats, err := h.st.Stats(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return stats.Items
}

// wantUsableForm: whatever happened, the reader has an add form to fill in.
func wantUsableForm(t *testing.T, h *harness, body string) {
	t.Helper()
	for _, want := range []string{
		`<form id="item-form"`, `action="/lists/` + h.list.ID + `/items"`, `name="title"`, "Add to list",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the form is missing %s", want)
		}
	}
}

func TestBarcodeDisabledIsInvisible(t *testing.T) {
	h := newHarnessOpt(t, true)
	rec := h.get("/lists/"+h.list.ID+"/items/new", h.ownerSession)
	if got := rec.Header().Get("Content-Security-Policy"); got != baseCSP {
		t.Errorf("CSP = %q, want %q", got, baseCSP)
	}
	for page, body := range map[string]string{
		"form": rec.Body.String(), "help": h.get("/help", h.ownerSession).Body.String(),
	} {
		if strings.Contains(strings.ToLower(body), "barcode") {
			t.Errorf("the %s page mentions barcodes", page)
		}
	}
	if rec := h.scan(testUPC, ""); rec.Code != http.StatusNotFound {
		t.Errorf("route answered %d, want 404", rec.Code)
	}
	for _, rt := range routesOf(t, h) {
		if strings.Contains(rt.pattern, "barcode") {
			t.Errorf("route %s is registered", rt.pattern)
		}
	}
}

func TestBarcodeEnabledFormAndCSP(t *testing.T) {
	// Independent of fetching: on with it off, too.
	for _, fetch := range []bool{true, false} {
		h := newHarnessOpt(t, fetch, withBarcode, func(c *config.Config) { c.Version = "v9.9.9" })
		rec := h.get("/lists/"+h.list.ID+"/items/new", h.ownerSession)
		want := strings.Replace(baseCSP, "script-src 'self';", "script-src 'self' 'wasm-unsafe-eval';", 1)
		if got := rec.Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("CSP = %q, want %q", got, want)
		}
		body := rec.Body.String()
		for _, want := range []string{
			"Start from a barcode", "Scan a barcode", `name="barcode"`,
			`hx-post="` + h.barcodePath() + `"`,
			`src="/static/barcode.js?v=v9.9.9"`,
			`data-decoder-src="/static/zxing_reader.js?v=v9.9.9"`,
			`data-decoder-wasm="/static/zxing_reader.wasm?v=v9.9.9"`,
			"playsinline", "muted",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("fetch=%v: the new-item form lacks %s", fetch, want)
			}
		}
		if regexp.MustCompile(`<(script|link)[^>]*zxing`).MatchString(body) {
			t.Error("the page loads the decoder before anybody scans")
		}
		if regexp.MustCompile(`\son[a-z]+=|\sstyle=|<style|<script>`).MatchString(body) {
			t.Error("the page has an inline handler, style or script")
		}
		if strings.Contains(h.get("/items/"+h.item.ID+"/edit", h.ownerSession).Body.String(), "barcode") {
			t.Error("the edit form offers a barcode")
		}
	}
}

func TestBarcodeMatchPrefillsAndSavesNothing(t *testing.T) {
	h, calls := barcodeHarness(t, 200, barcodeAnswer(barcodeItem("Tissues & more", `,"brand":"Acme","model":"T-1",
		"color":"White","size":"100 ct","description":"Very soft.","lowest_recorded_price":1.25,
		"offers":[{"price":9.87,"link":"https://shop.example/?aff=1"}],"images":["https://img.example/b.jpg"]`)))
	before := h.itemCount()

	for range 2 {
		rec := h.scan(testUPC, "")
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		wantUsableForm(t, h, body)
		for _, want := range []string{
			"Check that this is the right item, including size and color",
			`name="title" value="Tissues &amp; more"`,
			"Brand: Acme\nModel: T-1\nColor: White\nSize: 100 ct\nVery soft.\nBarcode: " + testUPC + "</textarea>",
			`name="image_url" value="https://img.example/b.jpg"`,
			`name="price" value=""`,
			`name="url_raw" value=""`,
			`&#34;title&#34;:&#34;barcode&#34;`, `&#34;description&#34;:&#34;barcode&#34;`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the form lacks %q", want)
			}
		}
		if strings.Contains(body, `src="https://`) || strings.Contains(body, "shop.example") || strings.Contains(body, "9.87") {
			t.Error("the form shows a remote image, an offer or a price")
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d upstream calls for one number, want 1", calls.Load())
	}
	if got := h.itemCount(); got != before {
		t.Errorf("a lookup changed the number of items from %d to %d", before, got)
	}

	// Submitting is what adds it, with the source kept.
	h.post("/lists/"+h.list.ID+"/items", h.ownerSession, url.Values{
		"title": {"Tissues"}, "field_sources": {`{"title":"barcode"}`},
	})
	if got := h.itemCount(); got != before+1 {
		t.Errorf("items after submitting = %d, want %d", got, before+1)
	}
}

func TestBarcodeFieldsAreClippedToTheForm(t *testing.T) {
	h, _ := barcodeHarness(t, 200, barcodeAnswer(barcodeItem(strings.Repeat("é", 250),
		`,"description":"`+strings.Repeat("é", 5000)+`"`)))
	body := h.scan(testUPC, "").Body.String()
	title := regexp.MustCompile(`name="title" value="([^"]*)"`).FindStringSubmatch(body)
	if title == nil || title[1] != strings.Repeat("é", 100) {
		t.Errorf("title = %v, want 200 bytes, which is what saving accepts", title)
	}
	descr := regexp.MustCompile(`(?s)name="description"[^>]*>(.*?)</textarea>`).FindStringSubmatch(body)
	if descr == nil || len(descr[1]) > maxDescrBytes || !strings.HasSuffix(descr[1], "\nBarcode: "+testUPC) {
		t.Error("the description is too long, or lost the barcode number")
	}
}

func TestBarcodeUPCEShowsBothNumbers(t *testing.T) {
	h, _ := barcodeHarness(t, 200, `{"code":"OK","items":[{"upc":"042100005264","title":"Soup"}]}`)
	for _, format := range []string{"", "upce"} {
		if body := h.scan("04252614", format).Body.String(); !strings.Contains(body, "Barcode: 04252614 (UPC 042100005264)") {
			t.Errorf("format %q: UPC-E was not looked up as its UPC-A", format)
		}
	}
}

func TestBarcodeAsksAboutAmbiguousDigits(t *testing.T) {
	h, calls := barcodeHarness(t, 404, `{"code":"NOT_FOUND"}`)
	body := h.scan("01234565", "").Body.String()
	wantUsableForm(t, h, body)
	for _, want := range []string{"Which kind of barcode is 01234565?", "It is UPC-E", "It is EAN-8",
		`&#34;format&#34;:&#34;upce&#34;`, `&#34;format&#34;:&#34;ean8&#34;`} {
		if !strings.Contains(body, want) {
			t.Errorf("the question lacks %q", want)
		}
	}
	if calls.Load() != 0 {
		t.Error("a guess was looked up before anybody answered")
	}
	// Each answer is its own number.
	h.scan("01234565", "upce")
	h.scan("01234565", "ean8")
	if calls.Load() != 2 {
		t.Errorf("%d upstream calls, want 2", calls.Load())
	}
}

func TestBarcodeSeveralProductsAreAChoice(t *testing.T) {
	h, calls := barcodeHarness(t, 200, barcodeAnswer(
		barcodeItem("Mug", `,"color":"Red"`), barcodeItem("Mug", `,"color":"Blue"`)))
	body := h.scan(testUPC, "upca").Body.String()
	wantUsableForm(t, h, body)
	if !strings.Contains(body, "More than one product uses that barcode") || !strings.Contains(body, `name="title" value=""`) {
		t.Error("one of several products was picked silently")
	}
	picks := regexp.MustCompile(`&#34;pick&#34;:&#34;([0-9a-f]+)&#34;`).FindAllStringSubmatch(body, -1)
	if len(picks) != 2 {
		t.Fatalf("%d choices, want 2", len(picks))
	}
	form := url.Values{"barcode": {testUPC}, "format": {"upca"}, "pick": {picks[1][1]}}
	body = h.post(h.barcodePath(), h.ownerSession, form).Body.String()
	if !strings.Contains(body, "Color: Blue") || !strings.Contains(body, `name="title" value="Mug"`) {
		t.Error("the chosen product was not filled in")
	}
	if calls.Load() != 1 {
		t.Errorf("choosing cost another request: %d calls", calls.Load())
	}
	// A choice that no longer exists is asked again rather than guessed.
	form.Set("pick", "gone")
	if !strings.Contains(h.post(h.barcodePath(), h.ownerSession, form).Body.String(), "More than one product") {
		t.Error("an unknown choice was settled silently")
	}
}

func TestBarcodeFailuresEachSayWhat(t *testing.T) {
	for _, tc := range []struct {
		name, digits string
		status       int
		body, want   string
	}{
		{"invalid", "036000291453", 200, "", "not a complete barcode number"},
		{"not found", testUPC, 404, `{"code":"NOT_FOUND"}`, "No product was found"},
		{"quota", testUPC, 429, "", "Barcode lookups are used up for now"},
		{"provider failure", testUPC, 500, "", "did not answer properly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := barcodeHarness(t, tc.status, tc.body)
			rec := h.scan(tc.digits, "")
			// 200, because htmx does not swap an error response in.
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("status %d without %q", rec.Code, tc.want)
			}
			wantUsableForm(t, h, rec.Body.String())
		})
	}
}

func TestBarcodeIsLimitedPerPerson(t *testing.T) {
	h, calls := barcodeHarness(t, 500, "")
	var last string
	for range 25 {
		last = h.scan(testUPC, "").Body.String()
	}
	if !strings.Contains(last, "a lot of barcodes in a short time") {
		t.Error("no limit was reached")
	}
	wantUsableForm(t, h, last)
	if calls.Load() != 20 {
		t.Errorf("%d upstream calls, want 20", calls.Load())
	}
	// Somebody else is not held to it.
	l := h.mkList(h.stranger.ID, "Theirs")
	h.post("/lists/"+l.ID+"/items/preview/barcode", h.strangerSession, url.Values{"barcode": {testUPC}})
	if calls.Load() != 21 {
		t.Error("one person's limit stopped another")
	}
}

func TestBarcodeRouteIsGuarded(t *testing.T) {
	h, calls := barcodeHarness(t, 200, barcodeAnswer(barcodeItem("X", "")))
	form := url.Values{"barcode": {testUPC}}

	if rec := h.post(h.barcodePath(), h.claimerSession, form); rec.Code != http.StatusNotFound {
		t.Errorf("another person's list: %d, want 404", rec.Code)
	}

	for name, tc := range map[string]struct {
		session, token string
		want           int
	}{
		"no CSRF token": {h.ownerSession, "", http.StatusForbidden},
		"signed out":    {"", "", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, h.barcodePath(), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if tc.session != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tc.session})
		}
		if rec := serve(h, req); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, tc.want)
		}
	}

	// Signed out with a token that is good for a signed-out form.
	login := h.get("/login", "")
	token := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(login.Body.String())
	if token == nil {
		t.Fatal("no CSRF token on the sign-in page")
	}
	req := httptest.NewRequest(http.MethodPost, h.barcodePath(), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(csrfHeader, token[1])
	req.AddCookie(cookieNamed(login, csrfCookie))
	if rec := serve(h, req); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("signed out: %d to %q, want a redirect to sign-in", rec.Code, rec.Header().Get("Location"))
	}
	if calls.Load() != 0 {
		t.Error("a refused request still reached the provider")
	}
}

// The vendored decoder is what NOTICE says it is, is served from here, and
// waits to be asked for.
func TestBarcodeDecoderIsVendored(t *testing.T) {
	notice, err := os.ReadFile("../../NOTICE")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	for path, mime := range map[string]string{
		"/static/zxing_reader.js": "javascript", "/static/zxing_reader.wasm": "application/wasm",
	} {
		rec := h.get(path, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), mime) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		sum := sha256.Sum256(rec.Body.Bytes())
		if !strings.Contains(string(notice), hex.EncodeToString(sum[:])) {
			t.Errorf("%s does not have the checksum in NOTICE", path)
		}
	}
	script := h.get("/static/zxing_reader.js", "").Body.String()
	wasm := sha256.Sum256(h.get("/static/zxing_reader.wasm", "").Body.Bytes())
	if !strings.Contains(script, hex.EncodeToString(wasm[:])) {
		t.Error("the script and the wasm are from different releases")
	}
	if sw := h.get("/sw.js", "").Body.String(); strings.Contains(sw, "zxing") || strings.Contains(sw, "barcode") {
		t.Error("the service worker precaches the scanner")
	}
	if js := h.get("/static/barcode.js", "").Body.String(); strings.Contains(js, "://") {
		t.Error("barcode.js names an outside address")
	}
}

// TestBarcodeScannerScript runs barcode.js against a pretend page and camera,
// and the real vendored decoder. It needs Node, which nothing else here does,
// so it is skipped where there is none.
func TestBarcodeScannerScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	// The flag forbids eval, as the CSP does.
	out, err := exec.Command(node, "--disallow-code-generation-from-strings", "testdata/scanner_test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}
