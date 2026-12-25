package web

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"wishbone/internal/barcode"
	"wishbone/internal/web/templates"
)

// The item form's own limits, in the measure that counts there: parseItemForm
// refuses a title over 200 bytes.
const (
	maxTitleBytes = 200
	maxDescrBytes = 4000
)

// handlePreviewBarcode looks a barcode up and re-renders the form with what it
// found. It saves nothing: a wrong match is a wrong gift, so a person always
// sees it first. Registered only when the scanner is enabled.
func (s *Server) handlePreviewBarcode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	l, err := s.st.ListByID(ctx, chi.URLParam(r, "listID"))
	if err != nil || l.OwnerID != u.ID {
		s.renderNotFound(w, r)
		return
	}
	opts, err := s.categoryOptions(ctx, nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := templates.ItemFormData{
		ListID:         l.ID,
		Quantity:       1,
		Currency:       "USD",
		Categories:     opts,
		CategoryID:     defaultCategoryID(opts),
		FetchEnabled:   s.ex.Enabled(),
		BarcodeEnabled: true,
		Sources:        map[string]string{},
		Errors:         map[string]string{},
	}
	s.lookUpBarcode(r, u.ID, &f)
	s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
}

// lookUpBarcode answers the request into f. Every ending sets f.Barcode.
func (s *Server) lookUpBarcode(r *http.Request, userID string, f *templates.ItemFormData) {
	raw := strings.TrimSpace(r.PostFormValue("barcode"))
	format := strings.TrimSpace(r.PostFormValue("format"))
	out := &templates.BarcodeOutcome{}
	f.Barcode = out

	codes, err := barcode.Parse(raw, barcode.Format(format))
	if err != nil {
		out.Status = templates.BarcodeInvalid
		return
	}
	code := codes[0]
	out.Digits, out.Format = code.Printed, format
	if len(codes) > 1 {
		out.Status = templates.BarcodeAmbiguous
		return
	}

	// An answer already in memory costs nobody anything, so it is not counted.
	if !s.barcodes.Cached(code) && !s.barcodeLimiter.Allow(userID) {
		out.Status = templates.BarcodeTooMany
		return
	}

	products, err := s.barcodes.Lookup(r.Context(), code)
	var paused *barcode.PausedError
	switch {
	case errors.Is(err, barcode.ErrNotFound):
		out.Status = templates.BarcodeNotFound
		return
	case errors.As(err, &paused):
		s.log.Info("barcode lookup paused", slog.Time("until", paused.Until))
		out.Status = templates.BarcodeQuota
		out.Wait = roughWait(time.Until(paused.Until))
		return
	case err != nil:
		s.log.Warn("barcode lookup failed", slog.Any("err", err))
		out.Status = templates.BarcodeFailed
		return
	}

	product, ok := pickProduct(products, r.PostFormValue("pick"))
	if !ok {
		out.Status = templates.BarcodeSeveral
		for _, p := range products {
			out.Choices = append(out.Choices, templates.BarcodeChoice{
				Key: p.Key(), Title: p.Title, Detail: productDetail(p),
			})
		}
		return
	}

	out.Status = templates.BarcodeFound
	f.Title = barcode.Clip(product.Title, maxTitleBytes)
	f.Descr = barcodeDescription(product, code)
	f.ImageURL = product.ImageURL
	f.Sources["title"] = barcode.Source
	f.Sources["description"] = barcode.Source
	if f.ImageURL != "" {
		f.Sources["images"] = barcode.Source
	}
}

// pickProduct settles which product is meant: the only one, or the one chosen.
func pickProduct(products []barcode.Product, key string) (barcode.Product, bool) {
	if len(products) == 1 {
		return products[0], true
	}
	for _, p := range products {
		if key != "" && p.Key() == key {
			return p, true
		}
	}
	return barcode.Product{}, false
}

// productDetail is what tells two products with the same number apart.
func productDetail(p barcode.Product) string {
	var parts []string
	for _, v := range []string{p.Brand, p.Model, p.Color, p.Size} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " · ")
}

// barcodeDescription writes out what is known, for the owner to edit. The number
// goes last and is never what gets cut: it is the one part that identifies the
// thing exactly.
func barcodeDescription(p barcode.Product, code barcode.Code) string {
	number := "Barcode: " + code.Printed
	if code.Digits != code.Printed {
		number += " (UPC " + code.Digits + ")"
	}
	var b strings.Builder
	for _, f := range []struct{ label, value string }{
		{"Brand", p.Brand}, {"Model", p.Model}, {"Color", p.Color}, {"Size", p.Size},
	} {
		if f.value != "" {
			b.WriteString(f.label + ": " + f.value + "\n")
		}
	}
	b.WriteString(p.Description)
	text := barcode.Clip(b.String(), maxDescrBytes-len(number)-1)
	if text == "" {
		return number
	}
	return text + "\n" + number
}

// roughWait phrases a wait the way a person would.
func roughWait(d time.Duration) string {
	if d < time.Hour {
		n := max(int(math.Ceil(d.Minutes())), 1)
		if n == 1 {
			return "about a minute"
		}
		return "about " + strconv.Itoa(n) + " minutes"
	}
	n := int(math.Round(d.Hours()))
	if n == 1 {
		return "about an hour"
	}
	return "about " + strconv.Itoa(n) + " hours"
}
