package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"wishbone/internal/categories"
	"wishbone/internal/extract"
	"wishbone/internal/imgstore"
	"wishbone/internal/model"
	"wishbone/internal/store"
	"wishbone/internal/view"
	"wishbone/internal/web/templates"
)

// imageWorkTimeout bounds the outbound image fetch during a save.
const imageWorkTimeout = 15 * time.Second

func (s *Server) handleNewItemForm(w http.ResponseWriter, r *http.Request) {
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
		Categories:     opts,
		CategoryID:     defaultCategoryID(opts),
		Currency:       "USD",
		FetchEnabled:   s.ex.Enabled(),
		BarcodeEnabled: s.barcodes != nil,
		Errors:         map[string]string{},
	}

	// Arriving from a phone share sheet: prefill the link and run the lookup
	// without waiting to be asked. The point of sharing is not to then tap a
	// button.
	if shared := strings.TrimSpace(r.URL.Query().Get("url")); shared != "" {
		f.URLRaw = shared
		f.AutoLookup = s.ex.Enabled()
	}
	s.render(w, r, http.StatusOK, templates.ItemForm(s.page(w, r, "Add an item"), f))
}

func (s *Server) handleEditItemForm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	it, l, ok := s.ownedItem(w, r)
	if !ok {
		return
	}

	opts, err := s.categoryOptions(ctx, it)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := templates.ItemFormData{
		ListID:         l.ID,
		ItemID:         it.ID,
		Title:          it.Title,
		URLRaw:         model.Deref(it.URLRaw),
		URL:            model.Deref(it.URL),
		Notes:          model.Deref(it.Notes),
		Descr:          model.Deref(it.Description),
		Price:          priceInput(it.PriceCents),
		Currency:       model.Deref(it.Currency),
		Quantity:       it.Quantity,
		CategoryID:     model.Deref(it.CategoryID),
		Categories:     opts,
		FetchEnabled:   s.ex.Enabled(),
		BarcodeEnabled: s.barcodes != nil,
		Sources:        categories.Unmarshal(it.FieldSources),
		LinkStatus:     it.LinkStatus,
		Errors:         map[string]string{},
	}
	if f.CategoryID == "" {
		f.CategoryID = defaultCategoryID(opts)
	}
	if imgs, err := s.st.ImagesForItem(ctx, it.ID); err == nil && len(imgs) > 0 {
		f.ImageSHA = imgs[0].SHA256
	}
	s.render(w, r, http.StatusOK, templates.ItemForm(s.page(w, r, "Edit item"), f))
}

// handlePreviewItem runs the extractor chain and re-renders the form.
// A suspect result is shown but never applied (plan §5.4).
func (s *Server) handlePreviewItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	l, err := s.st.ListByID(ctx, chi.URLParam(r, "listID"))
	if err != nil || l.OwnerID != u.ID {
		s.renderNotFound(w, r)
		return
	}

	raw := strings.TrimSpace(r.PostFormValue("url_raw"))
	opts, err := s.categoryOptions(ctx, nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := templates.ItemFormData{
		ListID:         l.ID,
		URLRaw:         raw,
		Quantity:       1,
		Currency:       "USD",
		Categories:     opts,
		CategoryID:     defaultCategoryID(opts),
		FetchEnabled:   s.ex.Enabled(),
		BarcodeEnabled: s.barcodes != nil,
		Sources:        map[string]string{},
		Errors:         map[string]string{},
	}

	if raw == "" {
		s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
		return
	}
	if normalized, err := extract.NormalizeURL(raw); err == nil {
		f.URL = normalized
	}

	preview, err := s.ex.Fetch(ctx, raw)
	if err != nil {
		// A listing is not a failed lookup and must not be reported as one. The
		// address is the thing that is wrong, the person can fix it in one click,
		// and telling them that is the whole point.
		var shape *extract.NotAProductError
		if errors.As(err, &shape) {
			f.NotProduct = string(shape.Shape)
			f.NotProductLabel = shape.Shape.Label()
			s.log.Info("link lookup skipped: not a product page",
				slog.String("url", raw),
				slog.String("shape", string(shape.Shape)))
			s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
			return
		}
		// Logged as well as shown: a lookup that fails for everyone is an
		// operational problem (egress, DNS, a blocked user agent), and the
		// person adding an item is the wrong place to diagnose it from.
		s.log.Info("link lookup failed",
			slog.String("url", raw),
			slog.Any("err", err))
		f.FetchError = friendlyFetchError(err)
		suggestTitleFromAddress(&f)
		s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
		return
	}

	f.URL = preview.URL
	f.Extracted = true
	f.Sources = preview.Result.Sources
	f.LinkStatus = preview.LinkStatus

	switch {
	case preview.Blocked():
		// The shop refused to be read. Said plainly, and not as a warning
		// about the link: the link is fine, and telling someone to go check it
		// wastes their time on the one part of this that was never wrong.
		f.Blocked = true
		f.BlockedStatus = preview.Result.BlockedStatus
		s.log.Info("link lookup refused by the retailer",
			slog.String("url", preview.URL),
			slog.Int("status", preview.Result.BlockedStatus))
	case preview.Suspect():
		// Show what was found, fill in nothing. Showing it is the point: the
		// guard exists to stop Wishbone being confidently wrong, not to
		// withhold what it read. The owner can apply it with one click, and
		// then the confidence is theirs.
		f.Suspect = true
		f.SuspectReason = preview.Result.SuspectReason
		f.Found = foundDetails(preview)
	default:
		res := preview.Result
		f.Title = res.Title
		f.Descr = res.Description
		if res.PriceCents != nil {
			f.Price = priceInput(res.PriceCents)
		}
		if res.Currency != "" {
			f.Currency = res.Currency
		}
		if len(res.ImageURLs) > 0 {
			f.ImageURL = res.ImageURLs[0]
		}
		// Attributes are carried, but the category stays whatever the user
		// picks: page metadata does not reliably carry a category signal
		// (plan §2.2).
		f.Categories = applyAttributeValues(opts, res.Attributes)

		// A page can be fetched and parsed perfectly and still carry nothing
		// worth having — an interstitial, or a site with no structured data.
		// Saying "filled in from the page" over an empty form is a small lie
		// that wastes the person's time looking for what changed.
		if res.Title == "" && res.PriceCents == nil {
			f.NothingFound = true
		}
	}

	suggestTitleFromAddress(&f)

	if dups, err := s.st.DuplicateItems(ctx, f.URL, u.ID, ""); err == nil {
		f.Duplicates = s.duplicateWarnings(ctx, dups)
	}
	s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
}

// suggestTitleFromAddress fills the name in from the address when nothing could
// read the page, and marks it as a guess.
//
// Deliberately not offered in two cases. A suspect result already shows what the
// page said and offers it behind one button, and a second, worse candidate
// beside it would only make that choice harder. A listing has no product name to
// find — its slug is somebody's search terms — and it never reaches here, because
// the classifier refuses those addresses before the fetch.
func suggestTitleFromAddress(f *templates.ItemFormData) {
	if f.Title != "" || f.Suspect {
		return
	}
	guess := extract.TitleFromURL(f.URL)
	if guess == "" {
		return
	}
	f.Title = guess
	f.TitleGuessed = true
	if f.Sources == nil {
		f.Sources = map[string]string{}
	}
	f.Sources["title"] = extract.SourceURLSlug
}

// handleAcceptSuspectPreview applies an extraction the soft-404 guard held
// back, because the owner looked at it and said to.
//
// The values come from the hidden fields the warning carried, not from a
// second fetch: what gets applied has to be what was on screen. They are
// therefore client-supplied, which costs nothing — every one of them is a form
// default the owner is about to review and could have typed by hand. The link
// is re-normalized rather than trusted, as everywhere else.
func (s *Server) handleAcceptSuspectPreview(w http.ResponseWriter, r *http.Request) {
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

	raw := strings.TrimSpace(r.PostFormValue("found_url_raw"))
	f := templates.ItemFormData{
		ListID:         l.ID,
		URLRaw:         raw,
		Title:          clip(r.PostFormValue("found_title"), 200),
		Descr:          clip(r.PostFormValue("found_description"), 4000),
		Price:          clip(strings.TrimSpace(r.PostFormValue("found_price")), 40),
		Currency:       clip(strings.ToUpper(strings.TrimSpace(r.PostFormValue("found_currency"))), 3),
		ImageURL:       clip(strings.TrimSpace(r.PostFormValue("found_image_url")), 2000),
		Quantity:       1,
		Categories:     applyAttributeValues(opts, decodeStringMap(r.PostFormValue("found_attrs"))),
		CategoryID:     defaultCategoryID(opts),
		FetchEnabled:   s.ex.Enabled(),
		BarcodeEnabled: s.barcodes != nil,
		Sources:        decodeStringMap(r.PostFormValue("found_sources")),
		Extracted:      true,
		Accepted:       true,
		// The item keeps the mark. Nothing about the page got better because
		// the owner accepted it, and the list should still say so.
		LinkStatus: acceptedLinkStatus(r.PostFormValue("found_link_status")),
		Errors:     map[string]string{},
	}
	if f.Currency == "" {
		f.Currency = "USD"
	}
	if normalized, err := extract.NormalizeURL(raw); err == nil {
		f.URL = normalized
	}
	if dups, err := s.st.DuplicateItems(ctx, f.URL, u.ID, ""); err == nil {
		f.Duplicates = s.duplicateWarnings(ctx, dups)
	}
	s.render(w, r, http.StatusOK, templates.ItemFormBody(s.page(w, r, ""), f))
}

// foundDetails packages a held-back extraction for display and for the round
// trip back if the owner accepts it. It returns nil when there is nothing to
// show and no alternative address to offer — an empty box under a warning
// helps nobody.
func foundDetails(p *extract.Preview) *templates.FoundDetails {
	res := p.Result
	canonical := extract.CanonicalAlternative(res.Canonical, p.URL)
	if res.Title == "" && res.PriceCents == nil && res.Description == "" &&
		len(res.ImageURLs) == 0 && canonical == "" {
		return nil
	}
	fd := &templates.FoundDetails{
		Title:      res.Title,
		Descr:      res.Description,
		Currency:   res.Currency,
		URL:        p.URL,
		URLRaw:     p.URLRaw,
		LinkStatus: p.LinkStatus,
		Attrs:      encodeStringMap(res.Attributes),
		Sources:    encodeStringMap(res.Sources),
		Canonical:  canonical,
	}
	if res.PriceCents != nil {
		fd.Price = priceInput(res.PriceCents)
	}
	if len(res.ImageURLs) > 0 {
		fd.ImageURL = res.ImageURLs[0]
	}
	return fd
}

// acceptedLinkStatus is what an accepted lookup leaves on the item. A page the
// guard held back is suspect at best — accepting the values says the owner
// judged them worth having, not that the link checked out — and a page that
// answered with an error stays dead.
func acceptedLinkStatus(submitted string) string {
	if strings.TrimSpace(submitted) == model.LinkDead {
		return model.LinkDead
	}
	return model.LinkSuspect
}

// linkStatusValue accepts only what a lookup can conclude, and only for a link
// that is actually present. Anything else — a stale field left behind when the
// link was cleared, a hand-made post — falls back to "unknown", which is what
// an item with no lookup behind it has always been.
func linkStatusValue(submitted, rawURL string) string {
	if strings.TrimSpace(rawURL) == "" {
		return model.LinkUnknown
	}
	switch strings.TrimSpace(submitted) {
	case model.LinkOK:
		return model.LinkOK
	case model.LinkSuspect:
		return model.LinkSuspect
	case model.LinkDead:
		return model.LinkDead
	default:
		return model.LinkUnknown
	}
}

func encodeStringMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeStringMap(s string) map[string]string {
	m := map[string]string{}
	if s == "" {
		return m
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return map[string]string{}
	}
	return m
}

// clip bounds a round-tripped value to what the field accepts, so a value that
// came back oversized prefills a usable form instead of one that fails
// validation on save.
func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max]))
}

func (s *Server) handleCreateItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	l, err := s.st.ListByID(ctx, chi.URLParam(r, "listID"))
	if err != nil || l.OwnerID != u.ID {
		s.renderNotFound(w, r)
		return
	}

	in, ok := s.parseItemForm(w, r, l.ID, "")
	if !ok {
		return
	}

	it := &model.Item{
		ListID:       l.ID,
		Title:        in.Title,
		URL:          in.URL,
		URLRaw:       in.URLRaw,
		Description:  in.Description,
		Notes:        in.Notes,
		PriceCents:   in.PriceCents,
		Currency:     in.Currency,
		Quantity:     in.Quantity,
		CategoryID:   in.CategoryID,
		Attributes:   in.Attributes,
		FieldSources: in.FieldSources,
		LinkStatus:   in.LinkStatus,
	}
	if in.PriceCents != nil {
		it.PriceSeenAt = model.Ptr(model.TimeString(model.Now()))
	}
	if err := s.st.CreateItem(ctx, it); err != nil {
		s.fail(w, r, err)
		return
	}

	problem := s.attachImage(r, it.ID, in)

	dups, err := s.st.DuplicateItems(ctx, model.Deref(in.URL), u.ID, it.ID)
	duplicate := err == nil && len(dups) > 0
	switch {
	case problem != "" && duplicate:
		s.flash(w, templates.FlashWarn, "Added. "+problem+
			" Heads up too: that link is already on another list you can see.")
	case problem != "":
		s.flash(w, templates.FlashWarn, "Added. "+problem)
	case duplicate:
		s.flash(w, templates.FlashInfo, "Added. Heads up: that link is already on another list you can see.")
	default:
		s.flash(w, templates.FlashOK, "Added.")
	}
	s.redirect(w, r, "/lists/"+l.ID)
}

func (s *Server) handleUpdateItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	it, l, ok := s.ownedItem(w, r)
	if !ok {
		return
	}

	in, ok := s.parseItemForm(w, r, l.ID, it.ID)
	if !ok {
		return
	}

	upd := store.ItemUpdate{
		Title:        in.Title,
		URL:          in.URL,
		URLRaw:       in.URLRaw,
		Description:  in.Description,
		Notes:        in.Notes,
		PriceCents:   in.PriceCents,
		Currency:     in.Currency,
		CategoryID:   in.CategoryID,
		Attributes:   in.Attributes,
		FieldSources: in.FieldSources,
		Quantity:     in.Quantity,
	}
	if in.PriceCents != nil && (it.PriceCents == nil || *it.PriceCents != *in.PriceCents) {
		upd.PriceSeenAt = model.Ptr(model.TimeString(model.Now()))
	} else {
		upd.PriceSeenAt = it.PriceSeenAt
	}
	upd.LinkStatus = it.LinkStatus

	err := s.st.UpdateItem(ctx, it.ID, upd)
	if errors.Is(err, model.ErrConflict) {
		// Deliberate one-bit leak, worded to avoid revealing the count
		// (plan §3.4).
		s.flash(w, templates.FlashWarn,
			"This item can't be reduced right now — try removing it instead.")
		s.redirect(w, r, "/items/"+it.ID+"/edit")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}

	if r.PostFormValue("remove_image") == "1" {
		s.removeImages(ctx, it.ID)
	}
	if problem := s.attachImage(r, it.ID, in); problem != "" {
		s.flash(w, templates.FlashWarn, "Saved. "+problem)
	} else {
		s.flash(w, templates.FlashOK, "Saved.")
	}
	s.redirect(w, r, "/lists/"+l.ID)
}

func (s *Server) handleDeleteItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	it, l, ok := s.ownedItem(w, r)
	if !ok {
		return
	}
	// Note the SHAs first: the rows are about to go away, and an orphaned blob
	// is both wasted space and a picture that outlives the item it belonged to.
	shas := s.imageSHAsForItem(ctx, it.ID)

	if err := s.st.DeleteItem(ctx, it.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	// A soft-deleted item keeps its image rows, so the reference count inside
	// pruneBlobs leaves those files alone by itself.
	s.pruneBlobs(ctx, shas)
	// The message is identical whether the row was soft-deleted or removed
	// outright, so it carries no claim information.
	s.flash(w, templates.FlashOK, "Removed from your list.")
	s.redirect(w, r, "/lists/"+l.ID)
}

func (s *Server) handleMoveItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	it, l, ok := s.ownedItem(w, r)
	if !ok {
		return
	}
	up := r.PostFormValue("dir") != "down"
	if err := s.st.MoveItem(ctx, l.ID, it.ID, up); err != nil {
		s.fail(w, r, err)
		return
	}
	s.redirect(w, r, "/lists/"+l.ID)
}

// handleMoveItemToList moves an item to another list the same person owns.
//
// The response does not vary with claim state and neither does the flash: a
// message that only appeared for claimed items would be a claim indicator
// (plan §3.2). It does vary with the destination's visibility, which is the
// owner's own setting and theirs to be told about — moving something onto a
// private list takes it away from everyone, and that is worth saying out loud.
//
// The redirect goes back to the list the item came from: whoever is tidying up
// is usually part way through doing it.
func (s *Server) handleMoveItemToList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	it, src, ok := s.ownedItem(w, r)
	if !ok {
		return
	}
	u := userFrom(ctx)
	sort := model.ParseItemSort(r.PostFormValue("sort"))

	dest, err := s.st.ListByID(ctx, strings.TrimSpace(r.PostFormValue("list_id")))
	if err != nil || dest.OwnerID != u.ID {
		s.renderNotFound(w, r)
		return
	}
	if dest.ID == src.ID {
		s.redirect(w, r, listPath(src.ID, sort))
		return
	}
	if err := s.st.MoveItemToList(ctx, it.ID, dest.ID); err != nil {
		s.fail(w, r, err)
		return
	}

	msg := "Moved to " + dest.Name + "."
	if dest.Visibility == model.VisibilityPrivate {
		msg += " That list is private, so nobody else can see the item now."
	}
	s.flash(w, templates.FlashOK, msg)
	s.redirect(w, r, listPath(src.ID, sort))
}

// handleCategoryFields serves the dynamic field block when the category
// selector changes.
func (s *Server) handleCategoryFields(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	catID := r.URL.Query().Get("category_id")
	opts, err := s.categoryOptions(ctx, nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	chosen := templates.CategoryOption{}
	for _, c := range opts {
		if c.ID == catID {
			chosen = c
			break
		}
	}
	// Preserve anything already typed into matching field names.
	_ = r.ParseForm()
	for i, f := range chosen.Fields {
		if v := r.Form.Get("attr_" + f.Key); v != "" {
			chosen.Fields[i].Value = v
		}
	}
	s.render(w, r, http.StatusOK, templates.CategoryFields(chosen))
}

// itemInput is the validated form payload.
type itemInput struct {
	Title        string
	URL          *string
	URLRaw       *string
	Description  *string
	Notes        *string
	PriceCents   *int64
	Currency     *string
	Quantity     int
	CategoryID   *string
	Attributes   string
	FieldSources string
	ImageURL     string
	LinkStatus   string
}

// parseItemForm validates a submitted item, re-rendering the form on failure.
// parseItemForm validates a submitted item form. On failure it re-renders the
// form itself, with the messages, and reports false — so there is nothing for a
// caller to hand back, and it does not return the form model it just rendered.
func (s *Server) parseItemForm(w http.ResponseWriter, r *http.Request, listID, itemID string) (itemInput, bool) {
	ctx := r.Context()
	var in itemInput

	title := strings.TrimSpace(r.PostFormValue("title"))
	rawURL := strings.TrimSpace(r.PostFormValue("url_raw"))
	notes := strings.TrimSpace(r.PostFormValue("notes"))
	descr := strings.TrimSpace(r.PostFormValue("description"))
	priceStr := strings.TrimSpace(r.PostFormValue("price"))
	currency := strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency")))
	qtyStr := strings.TrimSpace(r.PostFormValue("quantity"))
	catID := strings.TrimSpace(r.PostFormValue("category_id"))

	errs := map[string]string{}

	if title == "" || len(title) > 200 {
		errs["title"] = "Give the item a name."
	}
	qty := 1
	if qtyStr != "" {
		n, err := strconv.Atoi(qtyStr)
		if err != nil || n < 1 || n > 99 {
			errs["quantity"] = "Pick a number between 1 and 99."
		} else {
			qty = n
		}
	}
	var cents *int64
	if priceStr != "" {
		c, cur := extract.ParsePriceCents(priceStr)
		if c == nil {
			errs["price"] = "That does not look like a price."
		}
		cents = c
		if currency == "" {
			currency = cur
		}
	}
	if currency != "" && len(currency) != 3 {
		currency = ""
	}

	// Attributes are validated against the selected category's schema; unknown
	// keys are rejected rather than silently stored (plan §2.2).
	submitted := map[string]string{}
	_ = r.ParseForm()
	for k, vs := range r.PostForm {
		if strings.HasPrefix(k, "attr_") && len(vs) > 0 {
			submitted[strings.TrimPrefix(k, "attr_")] = vs[0]
		}
	}
	var attrsJSON = "{}"
	var cat *model.Category
	if catID != "" {
		c, err := s.st.CategoryByID(ctx, catID)
		if err != nil {
			errs["category"] = "Unknown category."
		} else {
			cat = c
		}
	}
	if cat != nil {
		schema, err := categories.ParseSchema(cat.FieldSchema)
		if err != nil {
			s.log.Error("category schema", slog.String("slug", cat.Slug), slog.Any("err", err))
		}
		clean, verr := categories.Validate(schema, submitted)
		if verr != nil {
			var ve *categories.ValidationError
			if errors.As(verr, &ve) {
				for k, msg := range ve.Problems {
					errs["attr_"+k] = msg
				}
			} else {
				errs["category"] = verr.Error()
			}
		} else {
			attrsJSON, _ = categories.Marshal(clean)
		}
	}

	if len(errs) > 0 {
		opts, err := s.categoryOptions(ctx, nil)
		if err != nil {
			s.fail(w, r, err)
			return in, false
		}
		f := templates.ItemFormData{
			ListID:         listID,
			ItemID:         itemID,
			Title:          title,
			URLRaw:         rawURL,
			Notes:          notes,
			Descr:          descr,
			Price:          priceStr,
			Currency:       currency,
			Quantity:       qty,
			CategoryID:     catID,
			Categories:     applyAttributeValues(opts, submitted),
			FetchEnabled:   s.ex.Enabled(),
			BarcodeEnabled: s.barcodes != nil,
			Errors:         errs,
		}
		s.render(w, r, http.StatusBadRequest, templates.ItemForm(s.page(w, r, "Item"), f))
		return in, false
	}

	in.Title = title
	in.Quantity = qty
	in.PriceCents = cents
	in.Attributes = attrsJSON
	in.ImageURL = strings.TrimSpace(r.PostFormValue("image_url"))
	in.LinkStatus = linkStatusValue(r.PostFormValue("link_status"), rawURL)

	if rawURL != "" {
		in.URLRaw = &rawURL
		// Always re-normalize server-side rather than trusting the hidden
		// field the form round-tripped.
		if n, err := extract.NormalizeURL(rawURL); err == nil && n != "" {
			in.URL = &n
		}
	}
	if notes != "" {
		in.Notes = &notes
	}
	if descr != "" {
		in.Description = &descr
	}
	if currency != "" {
		in.Currency = &currency
	}
	if cat != nil {
		in.CategoryID = &cat.ID
	}

	sources := categories.Unmarshal(r.PostFormValue("field_sources"))
	// Anything the person typed is theirs; mark it so a future re-scrape does
	// not overwrite a human correction (plan §5.3).
	if sources == nil {
		sources = map[string]string{}
	}
	if _, ok := sources["title"]; !ok {
		sources["title"] = extract.SourceUser
	}
	fs, _ := categories.Marshal(sources)
	in.FieldSources = fs

	return in, true
}

// ownedItem loads an item and verifies the caller owns its list.
func (s *Server) ownedItem(w http.ResponseWriter, r *http.Request) (*model.Item, *model.List, bool) {
	ctx := r.Context()
	u := userFrom(ctx)
	it, err := s.st.ItemByID(ctx, chi.URLParam(r, "itemID"))
	if err != nil || it.DeletedAt != nil {
		s.renderNotFound(w, r)
		return nil, nil, false
	}
	l, err := s.st.ListByID(ctx, it.ListID)
	if err != nil || l.OwnerID != u.ID {
		s.renderNotFound(w, r)
		return nil, nil, false
	}
	return it, l, true
}

// attachImage stores an uploaded file, or fetches the extractor's image.
// Failures never stop the save: an item without a picture is fine. A picture
// the owner chose themselves and lost is not, though, so an upload that could
// not be used returns a sentence saying why, for the flash, and the page's
// picture is tried in its place. That one failing is only logged; nobody
// picked it by hand.
func (s *Server) attachImage(r *http.Request, itemID string, in itemInput) (problem string) {
	ctx := r.Context()
	if file := uploadedImage(r); file != nil {
		raw, err := readUpload(file)
		if err == nil {
			var stored *imgstore.Stored
			if stored, err = s.img.Store(raw); err == nil {
				s.saveImageRow(ctx, itemID, stored)
				return ""
			}
		}
		s.log.Warn("uploaded image not used", slog.Int64("bytes", file.Size), slog.Any("err", err))
		problem = uploadProblem(err)
	}
	if in.ImageURL == "" || !s.ex.Enabled() {
		return problem
	}
	// Detach from the request so a slow retailer does not block the redirect
	// past the handler's own deadline.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imageWorkTimeout)
	defer cancel()
	stored, err := s.img.FetchAndStore(fetchCtx, in.ImageURL)
	if err != nil {
		s.log.Info("image fetch failed", slog.String("url", in.ImageURL), slog.Any("err", err))
		return problem
	}
	s.saveImageRow(fetchCtx, itemID, stored)
	return problem
}

// errUploadTooLarge is an upload over imgstore.MaxImageBytes.
var errUploadTooLarge = errors.New("upload exceeds the image size limit")

// uploadedImage returns the first non-empty file sent as "image". The form has
// two inputs by that name — one that opens the camera, one that opens the
// files — and whichever was left alone arrives as an empty part, possibly
// first.
func uploadedImage(r *http.Request) *multipart.FileHeader {
	if r.MultipartForm == nil {
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			return nil
		}
	}
	for _, fh := range r.MultipartForm.File["image"] {
		if fh.Size > 0 {
			return fh
		}
	}
	return nil
}

// readUpload reads one byte past the limit, so an oversized file is reported
// as too large instead of being cut short and then failing to decode as
// something that sounds like corruption.
func readUpload(fh *multipart.FileHeader) ([]byte, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, imgstore.MaxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > imgstore.MaxImageBytes {
		return nil, errUploadTooLarge
	}
	return raw, nil
}

// uploadProblem words a failed upload for the person who chose it. Every
// sentence ends by saying what to do next.
func uploadProblem(err error) string {
	switch {
	case errors.Is(err, errUploadTooLarge):
		return fmt.Sprintf("Your picture was too big to save (the limit is %d MB). "+
			"A screenshot of it, or a smaller copy, will fit.", imgstore.MaxImageBytes>>20)
	case errors.Is(err, imgstore.ErrTooManyPixels):
		return "Your picture was too big to save. A screenshot of it, or a smaller copy, will fit."
	case errors.Is(err, imgstore.ErrUnsupportedImage):
		return "Your picture could not be read, so it was not saved. JPEG, PNG, WebP and GIF all work."
	default:
		return "Your picture could not be saved. Try choosing it again."
	}
}

func (s *Server) saveImageRow(ctx context.Context, itemID string, stored *imgstore.Stored) {
	img := &model.ItemImage{
		ItemID:    itemID,
		SHA256:    stored.SHA256,
		Mime:      stored.Mime,
		Width:     &stored.Width,
		Height:    &stored.Height,
		IsPrimary: true,
	}
	if err := s.st.AddItemImage(ctx, img); err != nil {
		s.log.Warn("record image", slog.Any("err", err))
	}
}

func (s *Server) removeImages(ctx context.Context, itemID string) {
	imgs, err := s.st.ImagesForItem(ctx, itemID)
	if err != nil {
		return
	}
	var shas []string
	for _, im := range imgs {
		if err := s.st.DeleteItemImage(ctx, im.ID, itemID); err != nil {
			continue
		}
		shas = append(shas, im.SHA256)
	}
	s.pruneBlobs(ctx, shas)
}

func (s *Server) imageSHAsForItem(ctx context.Context, itemID string) []string {
	imgs, err := s.st.ImagesForItem(ctx, itemID)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(imgs))
	for _, im := range imgs {
		out = append(out, im.SHA256)
	}
	return out
}

// pruneBlobs deletes image files no database row points at any more. Blobs are
// content-addressed and shared between items, so the reference count is what
// decides — never the fact that one item let go of it.
func (s *Server) pruneBlobs(ctx context.Context, shas []string) {
	for _, sha := range shas {
		n, err := s.st.ImageRefCount(ctx, sha)
		if err != nil || n > 0 {
			continue
		}
		if err := s.img.Remove(sha); err != nil {
			s.log.Warn("remove image blob", slog.Any("err", err))
		}
	}
}

func (s *Server) categoryOptions(ctx context.Context, it *model.Item) ([]templates.CategoryOption, error) {
	cats, err := s.st.Categories(ctx)
	if err != nil {
		return nil, err
	}
	var values map[string]string
	if it != nil {
		values = categories.Unmarshal(it.Attributes)
	}
	var out []templates.CategoryOption
	for _, c := range cats {
		schema, err := categories.ParseSchema(c.FieldSchema)
		if err != nil {
			return nil, err
		}
		opt := templates.CategoryOption{ID: c.ID, Slug: c.Slug, Label: c.Label}
		for _, f := range schema {
			opt.Fields = append(opt.Fields, templates.FieldOption{
				Key: f.Key, Label: f.Label, Type: f.Type, Required: f.Required,
				Options: f.Options, Value: values[f.Key],
			})
		}
		out = append(out, opt)
	}
	return out, nil
}

func (s *Server) duplicateWarnings(ctx context.Context, items []*model.Item) []templates.DuplicateWarning {
	var out []templates.DuplicateWarning
	for _, it := range items {
		l, err := s.st.ListByID(ctx, it.ListID)
		if err != nil {
			continue
		}
		out = append(out, templates.DuplicateWarning{ItemTitle: it.Title, ListName: l.Name})
	}
	return out
}

// applyAttributeValues pre-fills category fields from extracted attributes.
func applyAttributeValues(opts []templates.CategoryOption, values map[string]string) []templates.CategoryOption {
	if len(values) == 0 {
		return opts
	}
	for i := range opts {
		for j := range opts[i].Fields {
			if v := values[opts[i].Fields[j].Key]; v != "" {
				opts[i].Fields[j].Value = v
			}
		}
	}
	return opts
}

func defaultCategoryID(opts []templates.CategoryOption) string {
	for _, c := range opts {
		if c.Slug == "general" {
			return c.ID
		}
	}
	if len(opts) > 0 {
		return opts[0].ID
	}
	return ""
}

func priceInput(cents *int64) string {
	if cents == nil {
		return ""
	}
	return view.FormatPriceBare(*cents)
}

func friendlyFetchError(err error) string {
	switch {
	case errors.Is(err, extract.ErrDisabled):
		return "link lookup is switched off"
	default:
		msg := err.Error()
		if i := strings.LastIndex(msg, ": "); i > 0 && len(msg) > 80 {
			msg = msg[i+2:]
		}
		return msg
	}
}
